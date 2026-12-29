package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHermesDashboardTicketIsSingleUse(t *testing.T) {
	const origin = "https://hermes-review.example"
	ticket := strings.Repeat("a", 48)
	w := &hermesWorker{
		origin:   origin,
		tickets:  map[string]hermesGrant{ticket: {deployment: strings.Repeat("b", 48), expires: time.Now().Add(time.Minute)}},
		sessions: make(map[string]hermesGrant),
	}
	redeem := func(from string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, origin+"/connect", strings.NewReader(ticket))
		request.Header.Set("Origin", from)
		response := httptest.NewRecorder()
		w.dashboard(response, request)
		return response
	}
	if response := redeem("https://other.example"); response.Code != http.StatusForbidden {
		t.Fatalf("cross-origin redemption returned %d", response.Code)
	}
	response := redeem(origin)
	if response.Code != http.StatusOK {
		t.Fatalf("same-origin redemption returned %d", response.Code)
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Value == ticket {
		t.Fatal("redemption must issue a distinct, host-only dashboard session")
	}
	if response := redeem(origin); response.Code != http.StatusUnauthorized {
		t.Fatalf("ticket replay returned %d", response.Code)
	}
}

func TestHermesDashboardDeniesDirectAccessAndMutations(t *testing.T) {
	w := &hermesWorker{}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/", http.StatusUnauthorized},
		{http.MethodGet, "/assets/index-bundle.js", http.StatusUnauthorized},
		{http.MethodGet, "/api/unknown", http.StatusNotFound},
		{http.MethodPost, "/api/status", http.StatusNotFound},
		{http.MethodGet, "/assets/%2e%2e", http.StatusNotFound},
	} {
		request := httptest.NewRequest(tc.method, "https://hermes-review.example"+tc.path, nil)
		response := httptest.NewRecorder()
		w.dashboard(response, request)
		if response.Code != tc.status {
			t.Errorf("%s %s got %d, want %d", tc.method, tc.path, response.Code, tc.status)
		}
	}
}

func TestHermesAccessDeniesNonOwner(t *testing.T) {
	a := &app{hermes: &hermesClient{owner: "owner"}}
	request := httptest.NewRequest(http.MethodGet, "https://dashboard.example/access", nil)
	response := httptest.NewRecorder()
	a.accessHermes(response, request, "other-account", deployment{Status: "running"})
	if response.Code != http.StatusForbidden {
		t.Fatalf("nonowner access returned %d, want 403", response.Code)
	}
}

func TestHermesChatAllowsOnlyPlainText(t *testing.T) {
	for _, tc := range []struct {
		request string
		allowed bool
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"prompt.submit","params":{"session_id":"qa","text":"Say hello","attachments":[]}}`, true},
		{`{"jsonrpc":"2.0","id":1,"method":"shell.exec","params":{"command":"hostname"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.create","params":{"source":"acp"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.create","params":{"toolsets":["terminal"]}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profile":"default","source":"desktop","cols":96,"defer_history":true,"omit_messages":true}}`, true},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","defer_history":false,"omit_messages":false}}`, true},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaa","omit_messages":true}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","profile":"other"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","editor":{}}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","cols":97}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"session.resume","params":{"session_id":"local-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","omit_messages":"true"}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"prompt.submit","params":{"text":" /terminal","attachments":[]}}`, false},
		{`{"jsonrpc":"2.0","id":1,"method":"prompt.submit","params":{"text":"Describe the attached file","attachments":["file"]}}`, false},
	} {
		var request hermesChatRPC
		if err := json.Unmarshal([]byte(tc.request), &request); err != nil {
			t.Fatal(err)
		}
		if allowed := allowHermesRPC(request); allowed != tc.allowed {
			t.Errorf("allowHermesRPC(%s) = %t, want %t", request.Method, allowed, tc.allowed)
		}
	}
}
