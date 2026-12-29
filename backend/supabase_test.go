package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type supabaseTestTransport func(*http.Request) (*http.Response, error)

func (send supabaseTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return send(request)
}

func TestSupabaseGoogleVerifiesIdentity(t *testing.T) {
	for _, verified := range []bool{true, false} {
		name := "unverified Google email"
		if verified {
			name = "verified Google email"
		}
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: supabaseTestTransport(func(request *http.Request) (*http.Response, error) {
				var body string
				switch request.URL.Host {
				case "dockbench-test.supabase.co":
					var exchange map[string]string
					if request.Method != http.MethodPost || request.URL.Path != "/auth/v1/token" || request.URL.Query().Get("grant_type") != "pkce" ||
						request.Header.Get("apikey") != "sb_publishable_fixture" || json.NewDecoder(request.Body).Decode(&exchange) != nil ||
						exchange["auth_code"] != "test-code" || exchange["code_verifier"] != "test-verifier" {
						t.Fatal("Supabase did not receive the expected server-side PKCE exchange")
					}
					body = `{"provider_token":"fixture-google-token"}`
				case "openidconnect.googleapis.com":
					if request.URL.Path != "/v1/userinfo" || request.Header.Get("Authorization") != "Bearer fixture-google-token" {
						t.Fatal("Google did not receive the Supabase-issued provider token")
					}
					body = `{"sub":"google-user-fixture","email":"review@example.test","email_verified":false}`
					if verified {
						body = strings.Replace(body, "false", "true", 1)
					}
				default:
					t.Fatalf("Unexpected host: %s", request.URL.Host)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			auth := &supabaseAuth{projectURL: "https://dockbench-test.supabase.co", publishableKey: "sb_publishable_fixture", client: client}
			subject, email, err := auth.verifiedGoogle(t.Context(), "test-code", "test-verifier")
			if !verified {
				if err == nil || subject != "" || email != "" {
					t.Fatal("An unverified Google account was accepted")
				}
				return
			}
			if err != nil || subject != "google-user-fixture" || email != "review@example.test" {
				t.Fatal("The verified Google identity was not returned")
			}
		})
	}
}
