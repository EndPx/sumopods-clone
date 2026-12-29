package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

const (
	supabaseStartPath    = "/api/auth/supabase/start"
	supabaseCallbackPath = "/api/auth/supabase/callback"
	supabaseCookie       = "__Secure-dockbench_supabase"
)

type supabaseAuth struct {
	origin         string
	projectURL     string
	publishableKey string
	client         *http.Client
}

func configureSupabase(origin string) (*supabaseAuth, error) {
	projectURL, key := os.Getenv("DOCKBENCH_SUPABASE_URL"), os.Getenv("DOCKBENCH_SUPABASE_PUBLISHABLE_KEY")
	if projectURL == "" && key == "" {
		return nil, nil
	}
	urlValue, err := url.Parse(projectURL)
	if err != nil || origin == "" || !strings.HasPrefix(key, "sb_publishable_") ||
		urlValue.Scheme != "https" || urlValue.User != nil || projectURL != "https://"+urlValue.Host || !strings.HasSuffix(urlValue.Host, ".supabase.co") {
		return nil, errors.New("Supabase Google sign-in requires the public HTTPS origin, a hosted Supabase URL, and a publishable key")
	}
	return &supabaseAuth{
		origin: origin, projectURL: projectURL, publishableKey: key,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func setSupabaseCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: supabaseCookie, Value: value, Path: supabaseCallbackPath,
		MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func (a *app) supabaseStart(w http.ResponseWriter, r *http.Request) {
	state, verifier := id(), oauth2.GenerateVerifier()
	if err := a.redis.Set(r.Context(), "dockbench:supabase:"+a.origin+":"+state, verifier, googleTTL).Err(); err != nil {
		internal(w, err)
		return
	}
	setSupabaseCookie(w, state, int(googleTTL/time.Second))
	digest := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"provider": {"google"}, "prompt": {"select_account"}, "scopes": {"openid email profile"},
		"redirect_to":    {a.supabase.origin + supabaseCallbackPath},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"s256"},
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, a.supabase.projectURL+"/auth/v1/authorize?"+params.Encode(), http.StatusSeeOther)
}

func (a *app) supabaseCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	fail := func(reason string) { http.Redirect(w, r, "/login?google="+reason, http.StatusSeeOther) }
	cookie, err := r.Cookie(supabaseCookie)
	if err != nil || len(cookie.Value) != 48 {
		fail("rejected")
		return
	}
	setSupabaseCookie(w, "", -1)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	verifier, err := a.redis.GetDel(ctx, "dockbench:supabase:"+a.origin+":"+cookie.Value).Result()
	query := r.URL.Query()
	code := query.Get("code")
	if err != nil || code == "" || len(code) > 4096 || len(query["code"]) != 1 || query.Has("error") {
		fail("rejected")
		return
	}
	subject, email, err := a.supabase.verifiedGoogle(ctx, code, verifier)
	if err != nil {
		fail("rejected")
		return
	}
	uid, err := a.googleAccount(ctx, subject, email)
	if errors.Is(err, pgx.ErrNoRows) {
		fail("email-in-use")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	if err := a.createSession(w, r, uid); err != nil {
		internal(w, err)
		return
	}
	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (auth *supabaseAuth) verifiedGoogle(ctx context.Context, code, verifier string) (string, string, error) {
	payload, err := json.Marshal(map[string]string{"auth_code": code, "code_verifier": verifier})
	if err != nil {
		return "", "", err
	}
	exchange, err := http.NewRequestWithContext(ctx, http.MethodPost, auth.projectURL+"/auth/v1/token?grant_type=pkce", strings.NewReader(string(payload)))
	if err != nil {
		return "", "", err
	}
	exchange.Header.Set("apikey", auth.publishableKey)
	exchange.Header.Set("Content-Type", "application/json")
	response, err := auth.client.Do(exchange)
	if err != nil {
		return "", "", err
	}
	defer response.Body.Close()
	var token struct {
		ProviderToken string `json:"provider_token"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&token) != nil || token.ProviderToken == "" {
		return "", "", errors.New("Supabase Google code exchange rejected")
	}

	identity, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://openidconnect.googleapis.com/v1/userinfo", nil)
	if err != nil {
		return "", "", err
	}
	identity.Header.Set("Authorization", "Bearer "+token.ProviderToken)
	user, err := auth.client.Do(identity)
	if err != nil {
		return "", "", err
	}
	defer user.Body.Close()
	var claims struct {
		Subject  string `json:"sub"`
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}
	if user.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(user.Body, 16<<10)).Decode(&claims) != nil || claims.Subject == "" || !claims.Verified {
		return "", "", errors.New("Google identity was not verified")
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 {
		return "", "", errors.New("Google email was invalid")
	}
	return claims.Subject, email, nil
}
