package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestSupportTicketsIntegration(t *testing.T) {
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

	makeAccount := func() string {
		t.Helper()
		uid, cookie := id(), id()
		if _, err := db.Exec(ctx, "INSERT INTO users(id,email,password_hash) VALUES ($1,$2,'')", uid, uid+"@example.test"); err != nil {
			t.Fatal(err)
		}
		if err := cache.Set(ctx, "dockbench:session:"+cookie, uid, time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		return cookie
	}
	owner, other := makeAccount(), makeAccount()
	handler := (&app{db: db, redis: cache}).routes()
	const path = "/api/support/tickets"
	call := func(method, path, cookie, key, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "http://127.0.0.1:8094"+path, strings.NewReader(body))
		request.Header.Set("Origin", "http://127.0.0.1:8094")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", key)
		if cookie != "" {
			request.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, request)
		return rec
	}
	check := func(rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rec.Code != status {
			t.Fatalf("got HTTP %d, want %d: %s", rec.Code, status, rec.Body)
		}
	}
	ticketFrom := func(rec *httptest.ResponseRecorder) supportTicket {
		t.Helper()
		var result struct{ Ticket supportTicket }
		if err := json.NewDecoder(rec.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result.Ticket
	}

	check(call("GET", path, "", "", ""), 401)
	const body = `{"subject":"   App got stuck at 50%   ","category":"technical","service":"apps","priority":"normal","description":"The private preview did not open."}`
	key := id()
	check(call("POST", path, owner, "", body), 400)
	check(call("POST", path, owner, key, strings.Replace(body, "normal", "unknown", 1)), 400)

	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- call("POST", path, owner, key, body) }()
	}
	first, second := <-results, <-results
	if first.Code == 200 {
		first, second = second, first
	}
	check(first, 201)
	check(second, 200)
	ticket := ticketFrom(first)
	if ticket.ID == "" || ticket.Status != "open" || ticket.Subject != "App got stuck at 50%" || ticketFrom(second).ID != ticket.ID {
		t.Fatalf("unexpected creation or replay: %#v", ticket)
	}
	check(call("POST", path, owner, key, strings.Replace(body, "50%", "60%", 1)), 409)
	check(call("GET", path+"/"+ticket.ID, other, "", ""), 404)
	foreign := call("GET", path, other, "", "")
	check(foreign, 200)
	if !strings.Contains(foreign.Body.String(), `"tickets":[]`) {
		t.Fatal("another account could list the ticket")
	}

	if err := updateSupportTicket(ctx, db, ticket.ID, "in_progress", "Checking the preview runtime."); err != nil {
		t.Fatal(err)
	}
	detail := call("GET", path+"/"+ticket.ID, owner, "", "")
	check(detail, 200)
	updated := ticketFrom(detail)
	if updated.Status != "in_progress" || updated.StatusNote != "Checking the preview runtime." {
		t.Fatal("owner did not receive the persisted status update")
	}
	list := call("GET", path+"?status=in_progress&q=50%25", owner, "", "")
	check(list, 200)
	if !strings.Contains(list.Body.String(), ticket.ID) {
		t.Fatal("status and subject filters did not find the ticket")
	}
	if err := updateSupportTicket(ctx, db, ticket.ID, "resolved", "Preview is available."); err != nil {
		t.Fatal(err)
	}
	if err := updateSupportTicket(ctx, db, ticket.ID, "open", ""); err == nil {
		t.Fatal("resolved ticket was reopened")
	}
}
