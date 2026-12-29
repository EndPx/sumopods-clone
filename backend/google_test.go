package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGoogleCallbackRejectsState(t *testing.T) {
	a := &app{origin: "https://dockbench.example", google: &googleAuth{}}
	for _, state := range []string{"", id(), id() + "&state=" + id()} {
		r := httptest.NewRequest(http.MethodGet, a.origin+googleCallbackPath+"?state="+state, nil)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		r.AddCookie(&http.Cookie{Name: googleCookie, Value: id()})
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/?google=rejected#login" || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("invalid state was not rejected: %d", w.Code)
		}
	}
}
