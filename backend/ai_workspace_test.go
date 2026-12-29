package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestAIWorkspaceIntegration(t *testing.T) {
	if os.Getenv("DOCKBENCH_INTEGRATION") != "1" {
		t.Skip("requires disposable PostgreSQL and Redis")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	options, err := redis.ParseURL(os.Getenv("REDIS_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cache := redis.NewClient(options)
	defer cache.Close()
	resetMinute := func() {
		t.Helper()
		if _, err := db.Exec(ctx, "UPDATE ai_provider_quota SET requests=0 WHERE period='minute'"); err != nil {
			t.Fatal(err)
		}
	}
	resetMinute()
	defer resetMinute()

	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input completionInput
		if r.URL.Path != workersAIPath || r.Header.Get("Authorization") != "Bearer provider-fixture" ||
			json.NewDecoder(r.Body).Decode(&input) != nil || !validMessages(input.Messages) {
			t.Error("unexpected gateway request")
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		last := input.Messages[len(input.Messages)-1].Content
		if last == "fail" {
			w.WriteHeader(502)
			return
		}
		if last == "hold" {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		if last == "follow up" && (len(input.Messages) != 3 || input.Messages[1].Content != "fixture answer") {
			t.Error("Playground did not forward conversation history")
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"fixture answer"},"finish_reason":"length"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`)
	}))
	defer gateway.Close()
	original := http.DefaultTransport
	http.DefaultTransport = gateway.Client().Transport
	defer func() { http.DefaultTransport = original }()
	a := &app{db: db, redis: cache, origin: gateway.URL, workersAIKey: "provider-fixture", tokenBilling: true}
	apiServer := httptest.NewServer(a.routes())
	defer apiServer.Close()
	site, _ := url.Parse(a.origin)
	client := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar}
	}
	owner, other := client(), client()
	call := func(client *http.Client, method, path, body, bearer, idem string, status int) map[string]any {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, apiServer.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = site.Host
		req.Header.Set("Content-Type", "application/json")
		if !strings.HasPrefix(path, "/v1/") {
			req.Header.Set("Origin", a.origin)
		}
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		if client.Jar != nil {
			for _, cookie := range client.Jar.Cookies(site) {
				req.AddCookie(cookie)
			}
		}
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if client.Jar != nil && len(response.Cookies()) > 0 {
			client.Jar.SetCookies(site, response.Cookies())
		}
		var result map[string]any
		if response.StatusCode != 204 && json.NewDecoder(response.Body).Decode(&result) != nil {
			t.Fatalf("%s: non-JSON response (%d)", path, response.StatusCode)
		}
		if response.StatusCode != status {
			t.Fatalf("%s: got %d, want %d", path, response.StatusCode, status)
		}
		return result
	}
	for _, account := range []*http.Client{owner, other} {
		call(account, "POST", "/api/register", fmt.Sprintf(`{"email":%q,"password":"fixture-password-84"}`, id()+"@example.test"), "", "", 201)
	}
	topup := call(owner, "POST", "/api/topups", `{"amount":10}`, "", "", 201)
	call(owner, "POST", "/api/topups/"+topup["id"].(string)+"/confirm", "", "", "", 200)
	created := call(owner, "POST", "/api/ai/keys", `{"name":"SDK fixture"}`, "", "", 201)
	key := created["secret"].(string)
	keyID := created["key"].(map[string]any)["id"].(string)
	if listed := call(owner, "GET", "/api/ai/keys", "", "", "", 200); strings.Contains(fmt.Sprint(listed), key) {
		t.Fatal("key list exposed plaintext")
	}
	if listed := call(other, "GET", "/api/ai/keys", "", "", "", 200); len(listed["keys"].([]any)) != 0 {
		t.Fatal("another account received the key record")
	}
	call(other, "POST", "/api/ai/keys/"+keyID+"/revoke", "", "", "", 404)
	call(owner, "GET", "/v1/models", "", "", "", 401)
	call(owner, "GET", "/v1/models", "", "provider-fixture", "", 401)
	models := call(owner, "GET", "/v1/models", "", key, "", 200)
	if len(models["data"].([]any)) != 2 {
		t.Fatal("unexpected v1 model catalog")
	}
	const granite = `{"model":"workers-granite","messages":[{"role":"user","content":"hello"}]}`
	idem := id()
	first := call(owner, "POST", "/v1/chat/completions", granite, key, idem, 200)
	replay := call(owner, "POST", "/v1/chat/completions", granite, key, idem, 200)
	if first["id"] != replay["id"] || first["created"] != replay["created"] ||
		first["choices"].([]any)[0].(map[string]any)["finish_reason"] != "length" || calls.Load() != 1 {
		t.Fatal("replay changed response identity, finish reason, or provider call count")
	}
	call(owner, "POST", "/v1/chat/completions", strings.Replace(granite, "hello", "changed", 1), key, idem, 409)
	const mistral = `{"model":"workers-mistral","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"fixture answer"},{"role":"user","content":"follow up"}]}`
	second := call(owner, "POST", "/api/ai/playground", mistral, "", id(), 200)
	if second["costSubcredits"] != float64(40650) {
		t.Fatalf("unexpected Playground cost: %v", second["costSubcredits"])
	}
	call(owner, "POST", "/api/ai/chat", `{"prompt":"legacy"}`, "", "", 429)
	resetMinute()
	call(owner, "POST", "/v1/chat/completions", strings.Replace(granite, "hello", "fail", 1), key, id(), 502)
	call(owner, "POST", "/api/ai/keys/"+keyID+"/revoke", "", "", "", 204)
	call(owner, "GET", "/v1/models", "", key, "", 401)
	call(owner, "POST", "/v1/chat/completions", granite, key, idem, 401)
	usage := call(owner, "GET", "/api/ai/usage", "", "", "", 200)["items"].([]any)
	ledger := call(owner, "GET", "/api/transactions", "", "", "", 200)["transactions"].([]any)
	var debit, usageTotal float64
	for _, raw := range usage {
		entry := raw.(map[string]any)
		if entry["inputTokens"] != float64(100) || entry["outputTokens"] != float64(10) {
			t.Fatal("usage tokens do not match provider usage")
		}
		usageTotal += entry["costSubcredits"].(float64)
	}
	for _, raw := range ledger {
		entry := raw.(map[string]any)
		if entry["kind"] == "ai_charge" {
			debit -= entry["deltaSubcredits"].(float64)
		}
	}
	if len(usage) != 2 || debit != usageTotal || debit != 43470 || calls.Load() != 3 {
		t.Fatal("usage, provider attempts, and ledger disagree")
	}
	for source := range map[string]struct{}{"playground": {}, "api": {}} {
		if filtered := call(owner, "GET", "/api/ai/usage?source="+source, "", "", "", 200)["items"].([]any); len(filtered) != 1 {
			t.Fatalf("unexpected usage for %s", source)
		}
	}
	if isolated := call(other, "GET", "/api/ai/usage", "", "", "", 200)["items"].([]any); len(isolated) != 0 {
		t.Fatal("usage crossed account boundaries")
	}

	resetMinute()
	call(owner, "POST", "/api/ai/keys", `{"name":"bad model","allowedModels":["unknown"]}`, "", "", 400)
	call(owner, "POST", "/api/ai/keys", `{"name":"bad budget","budgetSubcredits":0}`, "", "", 400)
	budget := newTokenPricing(17, 112).Reserve
	limited := call(owner, "POST", "/api/ai/keys",
		fmt.Sprintf(`{"name":"One reservation","budgetSubcredits":%d,"allowedModels":["workers-granite"]}`, budget), "", "", 201)
	limitedKey := limited["secret"].(string)
	listed := call(owner, "GET", "/api/ai/keys", "", "", "", 200)["keys"].([]any)[0].(map[string]any)
	if listed["budgetSubcredits"] != float64(budget) || listed["allowedModels"].([]any)[0] != "workers-granite" {
		t.Fatal("key controls were not persisted")
	}
	models = call(owner, "GET", "/v1/models", "", limitedKey, "", 200)
	filtered := models["data"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["id"] != "workers-granite" {
		t.Fatal("restricted key received the unfiltered catalog")
	}
	call(owner, "POST", "/v1/chat/completions", mistral, limitedKey, "", 404)
	call(owner, "POST", "/v1/chat/completions", strings.Replace(granite, "hello", "fail", 1), limitedKey, "", 502)
	resetMinute()
	stagedBody := strings.Replace(granite, "hello", "hold", 1)
	stagedID := id()
	result := make(chan map[string]any, 1)
	defer close(release)
	go func() {
		defer close(result)
		result <- call(owner, "POST", "/v1/chat/completions", stagedBody, limitedKey, stagedID, 200)
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("allowed request did not reserve budget and reach the provider")
	}
	assertBudget := func() {
		t.Helper()
		denied := call(owner, "POST", "/v1/chat/completions", granite, limitedKey, "", 429)
		if denied["error"].(map[string]any)["code"] != "api_key_budget_exceeded" {
			t.Fatal("expected the key budget limit")
		}
	}
	assertBudget()
	release <- struct{}{}
	completed := <-result
	if completed == nil {
		t.Fatal("reserved request did not complete")
	}
	assertBudget()
	if replay := call(owner, "POST", "/v1/chat/completions", stagedBody, limitedKey, stagedID, 200); replay["id"] != completed["id"] || calls.Load() != 5 {
		t.Fatal("limited key replay consumed another provider call")
	}
}
