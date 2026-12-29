package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

func TestEmailCodeIntegration(t *testing.T) {
	if os.Getenv("DOCKBENCH_INTEGRATION") != "1" {
		t.Skip("requires disposable PostgreSQL and Redis")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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

	uid := id()
	email := uid + "@example.test"
	signupEmail := "signup-" + uid + "@example.test"
	if _, err := db.Exec(ctx, "INSERT INTO users(id,email,password_hash) VALUES ($1,$2,'')", uid, email); err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if r.Header.Get("apikey") != "test-publishable-key" || json.NewDecoder(r.Body).Decode(&payload) != nil || (payload["email"] != email && payload["email"] != signupEmail) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/auth/v1/otp":
			respond(w, http.StatusOK, map[string]bool{})
		case "/auth/v1/verify":
			if payload["type"] != "email" || payload["token"] == "000000" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			verifiedEmail := payload["email"].(string)
			if payload["token"] == "111111" {
				verifiedEmail = "other@example.test"
			}
			respond(w, http.StatusOK, map[string]any{"user": map[string]any{
				"id": "test-supabase-" + verifiedEmail, "email": verifiedEmail, "email_confirmed_at": time.Now().UTC(),
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	a := &app{db: db, redis: cache, emailCodeEnabled: true, supabase: &supabaseAuth{
		projectURL: provider.URL, publishableKey: "test-publishable-key", client: provider.Client(),
	}}
	handler := a.routes()
	var challenge *http.Cookie
	post := func(path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8094"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://127.0.0.1:8094")
		r.Header.Set("Content-Type", "application/json")
		if challenge != nil {
			r.AddCookie(challenge)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s returned %d, want %d: %s", path, w.Code, status, w.Body)
		}
		return w
	}
	a.turnstile = &turnstileConfig{testing: true}
	post(emailCodeStartPath, fmt.Sprintf(`{"email":%q}`, email), http.StatusBadRequest)
	a.turnstile = nil
	started := post(emailCodeStartPath, fmt.Sprintf(`{"email":%q}`, email), http.StatusNoContent)
	challenge = started.Result().Cookies()[0]
	for _, code := range []string{"000000", "111111"} {
		failed := post(emailCodeVerifyPath, fmt.Sprintf(`{"email":%q,"code":%q}`, email, code), http.StatusUnauthorized)
		if len(failed.Result().Cookies()) != 0 {
			t.Fatal("rejected code produced a session")
		}
	}
	success := post(emailCodeVerifyPath, fmt.Sprintf(`{"email":%q,"code":"123456"}`, email), http.StatusOK)
	post(emailCodeVerifyPath, fmt.Sprintf(`{"email":%q,"code":"123456"}`, email), http.StatusUnauthorized)
	foundSession := false
	for _, cookie := range success.Result().Cookies() {
		if cookie.Name == cookieName && cookie.HttpOnly && cache.Get(ctx, "dockbench:session:"+cookie.Value).Val() == uid {
			foundSession = true
		}
	}
	if !foundSession {
		t.Fatal("verified code did not establish the expected session")
	}

	started = post(emailCodeStartPath, fmt.Sprintf(`{"email":%q,"signup":true,"firstName":"QA","lastName":"Clone","companyName":"Demo"}`, signupEmail), http.StatusNoContent)
	challenge = started.Result().Cookies()[0]
	signup := post(emailCodeVerifyPath, fmt.Sprintf(`{"email":%q,"code":"123456"}`, signupEmail), http.StatusCreated)
	var subject, firstName, company string
	if err := db.QueryRow(ctx, "SELECT email_otp_subject,first_name,company_name FROM users WHERE email=$1", signupEmail).Scan(&subject, &firstName, &company); err != nil ||
		subject == "" || firstName != "QA" || company != "Demo" || len(signup.Result().Cookies()) < 2 {
		t.Fatalf("verified signup did not persist profile or establish a session: %v", err)
	}
	post(emailCodeVerifyPath, fmt.Sprintf(`{"email":%q,"code":"123456"}`, signupEmail), http.StatusUnauthorized)
}
