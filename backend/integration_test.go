package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type apiResult struct {
	status int
	body   map[string]any
	err    error
}

func apiRequest(client *http.Client, base, method, path, body, origin string) apiResult {
	r, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		return apiResult{err: err}
	}
	r.Host = "127.0.0.1:8094"
	r.Header.Set("Content-Type", "application/json")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	response, err := client.Do(r)
	if err != nil {
		return apiResult{err: err}
	}
	defer response.Body.Close()
	result := apiResult{status: response.StatusCode}
	if result.status != 204 {
		result.err = json.NewDecoder(response.Body).Decode(&result.body)
	}
	return result
}

func TestNativeIntegration(t *testing.T) {
	if os.Getenv("DOCKBENCH_INTEGRATION") != "1" {
		t.Skip("set DOCKBENCH_INTEGRATION=1 with dedicated PostgreSQL and Redis running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, env("DATABASE_URL", "postgres://sumopod:sumopod@127.0.0.1:55435/sumopod?sslmode=disable"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	options, err := redis.ParseURL(env("REDIS_URL", "redis://127.0.0.1:56380/0"))
	if err != nil {
		t.Fatal(err)
	}
	cache := redis.NewClient(options)
	defer cache.Close()
	if err := cache.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	t.Run("Google account identity", func(t *testing.T) {
		a := &app{db: db}
		subject := id()
		email := subject + "@example.test"
		first, err := a.googleAccount(ctx, subject, email)
		if err != nil || first == "" {
			t.Fatalf("first sign-in account: %v", err)
		}
		returning, err := a.googleAccount(ctx, subject, "changed-"+email)
		if err != nil || returning != first {
			t.Fatalf("returning sign-in did not reuse the account: %v", err)
		}
		if _, err = a.googleAccount(ctx, id(), email); err == nil {
			t.Fatal("a different subject claimed an existing email")
		}
	})
	t.Run("Google sign-in preserves a migrated account", func(t *testing.T) {
		a := &app{db: db}
		uid, legacyUID, subject := id(), id(), id()
		email := uid + "@example.test"
		if _, err := db.Exec(ctx, "INSERT INTO users(id,email,firebase_uid,balance) VALUES ($1,$2,$3,17)", uid, email, legacyUID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.googleAccount(ctx, subject, email); err == nil {
			t.Fatal("Google linked a legacy account without a verified subject mapping")
		}
		if _, err := db.Exec(ctx, "UPDATE users SET google_subject=$1 WHERE firebase_uid=$2", subject, legacyUID); err != nil {
			t.Fatal(err)
		}
		returning, err := a.googleAccount(ctx, subject, email)
		if err != nil || returning != uid {
			t.Fatalf("Google sign-in did not reuse the migrated account: %v", err)
		}
		var balance int64
		if err := db.QueryRow(ctx, "SELECT balance FROM users WHERE id=$1", returning).Scan(&balance); err != nil || balance != 17 {
			t.Fatalf("migrated credit balance was not preserved: %v", err)
		}
	})
	t.Run("Groq catalog and free quota", func(t *testing.T) {
		a := &app{db: db, groqKey: "fixture"}
		models := a.models()
		if len(models) != 2 || models[0].Provider != "Groq" || models[0].Model == models[1].Model {
			t.Fatalf("unexpected model catalog: %v", models)
		}
		tx, err := db.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		for range 2 {
			if err := reserveProviderQuota(ctx, tx); err != nil {
				t.Fatal(err)
			}
		}
		if err := reserveProviderQuota(ctx, tx); !errors.Is(err, errAIQuota) {
			t.Fatalf("third request bypassed the minute limit: %v", err)
		}
	})

	t.Run("Workers AI metered billing", func(t *testing.T) {
		testTokenBilling(t, ctx, &app{db: db, workersAIKey: "fixture", tokenBilling: true})
	})
	t.Run("Metered migration retains historical credits", func(t *testing.T) {
		testTokenMigration(t, ctx, &app{db: db})
	})
	providerEntered := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" || r.URL.Path != "/v1/chat/completions" {
			t.Error("provider request did not match its configured contract")
			w.WriteHeader(400)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		switch {
		case bytes.Contains(data, []byte("cancel request")):
			close(providerEntered)
			select {
			case <-r.Context().Done():
			case <-time.After(providerTimeout):
			}
		case bytes.Contains(data, []byte("failure")):
			w.WriteHeader(500)
		case bytes.Contains(data, []byte("malformed")):
			fmt.Fprint(w, `{"choices":[`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"fixture reply"}}]}`)
		}
	}))
	defer provider.Close()
	demo := app{db: db, redis: cache}
	live := app{db: db, redis: cache, provider: aiProvider{provider.URL + "/v1/chat/completions", "fixture", "fixture-model"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Live") == "1" {
			live.routes().ServeHTTP(w, r)
			return
		}
		demo.routes().ServeHTTP(w, r)
	}))
	defer server.Close()
	newClient := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar, Timeout: 12 * time.Second}
	}
	alice, bob := newClient(), newClient()
	clientLive := *alice
	clientLive.Transport = liveTransport{}
	origin := "http://127.0.0.1:4174"
	check := func(result apiResult, status int) map[string]any {
		t.Helper()
		if result.err != nil || result.status != status {
			t.Fatalf("expected %d, got %+v", status, result)
		}
		return result.body
	}
	call := func(client *http.Client, method, path, body string, status int) map[string]any {
		t.Helper()
		return check(apiRequest(client, server.URL, method, path, body, origin), status)
	}
	balance := func(client *http.Client) float64 {
		t.Helper()
		return call(client, "GET", "/api/session", "", 200)["user"].(map[string]any)["balance"].(float64)
	}

	check(apiRequest(alice, server.URL, "GET", "/api/health", "", ""), 200)
	anon := check(apiRequest(alice, server.URL, "GET", "/api/session", "", ""), 200)
	if anon["user"] != nil || anon["aiMode"] != "demo" || anon["runtimeEnabled"] != false {
		t.Fatalf("anonymous session %+v", anon)
	}
	aliceEmail, bobEmail := id()+"@example.test", id()+"@example.test"
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		for _, client := range []*http.Client{alice, bob} {
			apiRequest(client, server.URL, "POST", "/api/logout", "", origin)
		}
		for _, table := range []string{"deployments", "ledger", "ai_requests", "topups", "users"} {
			query := "DELETE FROM " + table + " WHERE user_id IN (SELECT id FROM users WHERE email IN ($1,$2))"
			if table == "users" {
				query = "DELETE FROM users WHERE email IN ($1,$2)"
			}
			if _, err := db.Exec(cleanup, query, aliceEmail, bobEmail); err != nil {
				t.Error(err)
			}
		}
	}()
	credentials := func(email string) string { return fmt.Sprintf(`{"email":%q,"password":"fixture-secret"}`, email) }
	for client, email := range map[*http.Client]string{alice: aliceEmail, bob: bobEmail} {
		call(client, "POST", "/api/register", credentials(email), 201)
	}
	call(alice, "POST", "/api/register", credentials(aliceEmail), 409)
	call(alice, "POST", "/api/topups", `{"amount":10,"amount":25}`, 400)
	call(alice, "POST", "/api/topups", `{"Amount":10}`, 400)
	call(alice, "POST", "/api/topups", `{"amount":10} {}`, 400)
	check(apiRequest(alice, server.URL, "POST", "/api/topups", `{"amount":10}`, ""), 403)
	check(apiRequest(alice, server.URL, "POST", "/api/topups", `{"amount":10}`, "https://example.test"), 403)
	top := call(alice, "POST", "/api/topups", `{"amount":10}`, 201)
	path := "/api/topups/" + top["id"].(string) + "/confirm"
	call(bob, "POST", path, "", 404)
	parallel := func(count int, client *http.Client, path, body string) []apiResult {
		t.Helper()
		results := make([]apiResult, count)
		var wg sync.WaitGroup
		for index := range results {
			wg.Go(func() { results[index] = apiRequest(client, server.URL, "POST", path, body, origin) })
		}
		wg.Wait()
		return results
	}
	for _, result := range parallel(18, alice, path, "") {
		if check(result, 200)["balance"] != float64(10) {
			t.Fatal(result)
		}
	}

	if code := call(alice, "POST", "/api/deployments", `{"template":"field-notes"}`, 503)["code"]; code != "RUNTIME_UNAVAILABLE" {
		t.Fatal(code)
	}
	if got := call(alice, "GET", "/api/deployments", "", 200)["deployments"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	deploymentID := id()
	if _, err := db.Exec(ctx, "INSERT INTO deployments(id,user_id,name,status) SELECT $1,id,'Field Notes','stopped' FROM users WHERE email=$2", deploymentID, aliceEmail); err != nil {
		t.Fatal(err)
	}
	deploymentPath := "/api/deployments/" + deploymentID
	call(bob, "POST", deploymentPath+"/stop", "", 404)
	call(bob, "GET", deploymentPath+"/preview", "", 404)
	call(alice, "POST", deploymentPath+"/stop", "", 200)
	call(alice, "GET", deploymentPath+"/preview", "", 503)
	check(apiRequest(alice, server.URL, "GET", deploymentPath+"/preview", "", "https://example.test"), 403)
	check(apiRequest(newClient(), server.URL, "GET", deploymentPath+"/preview", "", ""), 401)

	for _, prompt := range []string{"provider failure", "provider malformed"} {
		reply := call(&clientLive, "POST", "/api/ai/chat", fmt.Sprintf(`{"prompt":%q}`, prompt), 502)
		if reply["code"] != "PROVIDER_FAILED" || balance(alice) != 10 {
			t.Fatal(reply)
		}
	}

	var aliceID string
	if err := db.QueryRow(ctx, "SELECT id FROM users WHERE email=$1", aliceEmail).Scan(&aliceID); err != nil {
		t.Fatal(err)
	}
	chatContext, cancelChat := context.WithCancel(ctx)
	defer cancelChat()
	cancelledResponse := httptest.NewRecorder()
	cancelledRequest := httptest.NewRequest("POST", "/api/ai/chat", strings.NewReader(`{"prompt":"cancel request"}`)).WithContext(chatContext)
	cancelledRequest.Header.Set("Content-Type", "application/json")
	chatDone := make(chan struct{})
	go func() {
		live.chat(cancelledResponse, cancelledRequest, aliceID)
		close(chatDone)
	}()
	select {
	case <-providerEntered:
		cancelChat()
	case <-time.After(5 * time.Second):
		t.Fatal("request failed to reach the provider")
	}
	select {
	case <-chatDone:
	case <-time.After(10 * time.Second):
		t.Fatal("refund did not finish after cancellation")
	}
	if cancelledResponse.Code != 502 || balance(alice) != 10 {
		t.Fatalf("cancelled request returned %d with body %s", cancelledResponse.Code, cancelledResponse.Body.String())
	}
	reply := call(&clientLive, "POST", "/api/ai/chat", `{"prompt":"provider ok"}`, 200)
	if reply["mode"] != "live" || reply["reply"] != "fixture reply" || reply["balance"] != float64(9) {
		t.Fatal(reply)
	}
	successes, denials := 0, 0
	for _, result := range parallel(16, alice, "/api/ai/chat", `{"prompt":"fixture"}`) {
		switch result.status {
		case 200:
			if check(result, 200)["mode"] != "demo" {
				t.Fatal(result)
			}
			successes++
		case 409:
			if check(result, 409)["code"] != "INSUFFICIENT_CREDITS" {
				t.Fatal(result)
			}
			denials++
		default:
			t.Fatal(result)
		}
	}
	if successes != 9 || denials != 7 || balance(alice) != 0 || balance(bob) != 0 {
		t.Fatalf("successes=%d denials=%d", successes, denials)
	}

	items := call(alice, "GET", "/api/transactions", "", 200)["transactions"].([]any)
	counts := map[string]int{}
	total := 0.0
	for _, item := range items {
		entry := item.(map[string]any)
		counts[entry["kind"].(string)]++
		total += entry["delta"].(float64)
		if _, ok := entry["createdAt"].(string); !ok {
			t.Fatal(entry)
		}
	}
	if total != 0 || counts["topup"] != 1 || counts["ai_charge"] != 10 || counts["ai_refund"] != 0 {
		t.Fatalf("ledger %v total %v", counts, total)
	}

	parsed := server.URL
	var token string
	request, _ := http.NewRequest("GET", parsed+"/api/session", nil)
	for _, cookie := range alice.Jar.Cookies(request.URL) {
		if cookie.Name == cookieName {
			token = cookie.Value
		}
	}
	if ttl := cache.TTL(ctx, "dockbench:session:"+token).Val(); ttl <= 0 || ttl > sessionTTL {
		t.Fatalf("Redis session TTL %v", ttl)
	}
	var refundID string
	if err := db.QueryRow(ctx, "SELECT id FROM ai_requests WHERE status='refunded' AND user_id=$1 LIMIT 1", aliceID).Scan(&refundID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := demo.refund(ctx, aliceID, refundID); err != nil || balance(alice) != 0 {
			t.Fatalf("refund replay %v", err)
		}
	}
	call(alice, "POST", "/api/logout", "", 204)
	if cache.Exists(ctx, "dockbench:session:"+token).Val() != 0 {
		t.Fatal("session survived logout")
	}
	if got := call(alice, "GET", "/api/session", "", 200)["user"]; got != nil {
		t.Fatal(got)
	}
	call(alice, "POST", "/api/login", credentials(aliceEmail), 200)
}

type liveTransport struct{}

func (liveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Clone(r.Context())
	request.Header.Set("X-Test-Live", "1")
	return http.DefaultTransport.RoundTrip(request)
}
