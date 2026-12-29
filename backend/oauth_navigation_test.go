package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSupabaseOAuthRedirectDocuments(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<main>Clone shell</main>"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &app{origin: "https://sumopod-clone.example", staticDir: dir, supabase: &supabaseAuth{}}
	for _, tc := range []struct {
		method, path, mode, destination, origin string
		status                                  int
	}{
		{"GET", "/dashboard", "navigate", "document", "", 200},
		{"GET", "/login?google=rejected", "navigate", "document", "", 200},
		{"GET", "/dashboard", "cors", "empty", "", 403},
		{"GET", "/dashboard", "navigate", "iframe", "", 403},
		{"GET", "/dashboard", "navigate", "document", "https://untrusted.example", 403},
		{"GET", "/api/session", "navigate", "document", "", 403},
		{"POST", "/api/login", "navigate", "document", a.origin, 403},
		{"POST", "/api/deployments", "cors", "empty", a.origin, 403},
		{"GET", "/api/auth/supabase/callback?code=fixture", "navigate", "document", "", 303},
	} {
		t.Run(tc.method+" "+tc.path+" "+tc.mode+" "+tc.destination+" "+tc.origin, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, a.origin+tc.path, nil)
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Sec-Fetch-Mode", tc.mode)
			r.Header.Set("Sec-Fetch-Dest", tc.destination)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			a.routes().ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			if tc.status == 200 && !strings.Contains(w.Body.String(), "Clone shell") {
				t.Fatal("expected the dashboard document")
			}
			if tc.status == 303 && (w.Header().Get("Location") != "/login?google=rejected" || w.Header().Get("Set-Cookie") != "") {
				t.Fatal("callback without state must reject without establishing a session")
			}
		})
	}
}
