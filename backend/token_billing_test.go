package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTokenPricesAndUsage(t *testing.T) {
	for _, test := range []struct{ in, out, want int64 }{{17, 112, 2820}, {351, 555, 40650}} {
		price := newTokenPricing(test.in, test.out)
		cost := price.cost(tokenUsage{100, 10})
		if cost != test.want {
			t.Fatal(cost)
		}
	}
	if (tokenUsage{1, 385}).valid() || (tokenUsage{0, 1}).valid() {
		t.Fatal("accepted invalid usage")
	}
	if got := (creditBalance{1, 0}).debit(17); got != (creditBalance{0, 9999983}) {
		t.Fatal(got)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"hello"}}]}`)
	}))
	defer server.Close()
	if _, err := (aiProvider{endpoint: server.URL}).reply(context.Background(), "hello", &tokenUsage{}); err == nil {
		t.Fatal("accepted a reply with no usage")
	}
}

func testTokenMigration(t *testing.T, ctx context.Context, a *app) {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	exec := func(query string) {
		t.Helper()
		if _, err := tx.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA migration_005_fixture")
	exec("SET LOCAL search_path = migration_005_fixture")
	for _, version := range []string{"001", "002", "003", "004", "legacy rows", "005"} {
		if version == "legacy rows" {
			exec("INSERT INTO users(id,email,password_hash,balance) VALUES ('old','old@example.test','fixture',9)")
			exec("INSERT INTO ledger(id,user_id,kind,reference_id,delta) VALUES ('a','old','topup','topup',10), ('b','old','ai_charge','chat',-1)")
			continue
		}
		sql, err := migrations.ReadFile("migrations/" + version + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql))
	}
	var balance creditBalance
	var historicDelta int64
	if err := tx.QueryRow(ctx, "SELECT balance,balance_subcredits FROM users WHERE id='old'").Scan(&balance.Whole, &balance.Fraction); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, "SELECT sum(delta) FROM ledger WHERE delta_subcredits IS NULL").Scan(&historicDelta); err != nil {
		t.Fatal(err)
	}
	if balance != (creditBalance{9, 0}) || historicDelta != 9 {
		t.Fatalf("migration changed balance %+v or ledger total %d", balance, historicDelta)
	}
}

func testTokenBilling(t *testing.T, ctx context.Context, a *app) {
	uid := id()
	if _, err := a.db.Exec(ctx, "INSERT INTO users(id,email,password_hash,balance) VALUES ($1,$2,$3,10)", uid, uid+"@example.test", []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	empty := id()
	if _, err := a.db.Exec(ctx, "INSERT INTO users(id,email,password_hash) VALUES ($1,$2,$3)", empty, empty+"@example.test", []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	entered := make(chan struct{})
	continueFirst := make(chan struct{})
	limitedEntered := make(chan struct{})
	continueLimited := make(chan struct{})
	var release sync.Once
	var releaseLimited sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != workersAIPath || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("unexpected Workers AI gateway route or authentication")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if hits.Add(1) == 1 {
			close(entered)
			<-continueFirst
		}
		var input struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Messages) != 1 {
			t.Error("unexpected provider request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch input.Messages[0].Content {
		case "limited hold":
			close(limitedEntered)
			<-continueLimited
		case "provider failure":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case "missing usage":
			fmt.Fprint(w, `{"choices":[{"message":{"content":"fixture reply"}}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"fixture reply"}}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`)
	}))
	defer func() {
		release.Do(func() { close(continueFirst) })
		releaseLimited.Do(func() { close(continueLimited) })
		server.Close()
	}()
	a.origin = server.URL
	call := func(user, key, prompt string, model aiModel) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		body := fmt.Sprintf(`{"prompt":%q,"model":%q,"requestKey":%q}`, prompt, model.ID, key)
		r := httptest.NewRequest("POST", "/api/ai/chat", strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Content-Type", "application/json")
		a.chat(w, r, user)
		return w
	}
	models := a.models()
	if _, err := a.db.Exec(ctx, "INSERT INTO ledger(id,user_id,kind,reference_id,delta) VALUES ($1,$2,'topup',$3,10)", id(), uid, id()); err != nil {
		t.Fatal(err)
	}
	if w := call(empty, id(), "short", models[0]); w.Code != 409 || hits.Load() != 0 {
		t.Fatalf("insufficient balance reached inference: %d", w.Code)
	}
	key := id()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- call(uid, key, "short", models[0]) }()
	select {
	case <-entered:
	case w := <-first:
		t.Fatalf("reservation failed: %d %s", w.Code, w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("reservation did not reach the provider")
	}
	if w := call(uid, key, "short", models[0]); w.Code != 409 {
		t.Fatalf("concurrent duplicate status %d", w.Code)
	}
	release.Do(func() { close(continueFirst) })
	check := func(w *httptest.ResponseRecorder, expected int64) {
		t.Helper()
		var data tokenReply
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Cost != expected || data.Usage.Input != 100 {
			t.Fatalf("unexpected token charge: %d %s", w.Code, w.Body.String())
		}
	}
	check(<-first, 2820)
	check(call(uid, key, "short", models[0]), 2820)
	if w := call(uid, key, "different", models[0]); w.Code != 409 {
		t.Fatal("same retry key accepted different input")
	}
	check(call(uid, id(), "short", models[1]), 40650)
	// Reset the disposable database's minute bucket so failure cases can run immediately.
	if _, err := a.db.Exec(ctx, "UPDATE ai_provider_quota SET requests=0 WHERE period='minute' AND starts_at=date_trunc('minute',now(),'UTC')"); err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"provider failure", "missing usage"} {
		failedKey := id()
		for range 2 {
			if w := call(uid, failedKey, prompt, models[0]); w.Code != 502 || !strings.Contains(w.Body.String(), "PROVIDER_FAILED") {
				t.Fatalf("%s unexpectedly succeeded or returned the wrong error: %d %s", prompt, w.Code, w.Body.String())
			}
		}
	}
	var rowCount, total, whole, fraction int64
	if err := a.db.QueryRow(ctx, "SELECT count(*),sum(delta_subcredits) FROM ledger WHERE user_id=$1 AND kind='ai_charge'", uid).Scan(&rowCount, &total); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(ctx, "SELECT balance,balance_subcredits FROM users WHERE id=$1", uid).Scan(&whole, &fraction); err != nil {
		t.Fatal(err)
	}
	if rowCount != 2 || total != -43470 || whole != 9 || fraction != 9956530 || hits.Load() != 4 {
		t.Fatalf("ledger count=%d delta=%d balance=%d.%07d calls=%d", rowCount, total, whole, fraction, hits.Load())
	}
	var historical, refunded int
	if err := a.db.QueryRow(ctx, "SELECT delta FROM ledger WHERE user_id=$1 AND kind='topup' AND delta_subcredits IS NULL", uid).Scan(&historical); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM ai_requests WHERE user_id=$1 AND status='refunded' AND input_tokens IS NULL AND output_tokens IS NULL", uid).Scan(&refunded); err != nil {
		t.Fatal(err)
	}
	if historical != 10 || refunded != 2 {
		t.Fatalf("historical top-up=%d refunded=%d", historical, refunded)
	}

	if _, err := a.db.Exec(ctx, "UPDATE ai_provider_quota SET requests=0 WHERE period='minute' AND starts_at=date_trunc('minute',now(),'UTC')"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, "UPDATE users SET balance_subcredits=$2 WHERE id=$1", empty, models[0].Pricing.Reserve); err != nil {
		t.Fatal(err)
	}
	limited := make(chan *httptest.ResponseRecorder, 1)
	go func() { limited <- call(empty, id(), "limited hold", models[0]) }()
	select {
	case <-limitedEntered:
	case w := <-limited:
		t.Fatalf("fractional reservation failed: %d %s", w.Code, w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("fractional reservation did not reach the provider")
	}
	if w := call(empty, id(), "parallel request", models[0]); w.Code != 409 || !strings.Contains(w.Body.String(), "INSUFFICIENT_CREDITS") || hits.Load() != 5 {
		t.Fatalf("distinct request did not honor reserved funds: %d %s, hits=%d", w.Code, w.Body.String(), hits.Load())
	}
	releaseLimited.Do(func() { close(continueLimited) })
	check(<-limited, 2820)
}
