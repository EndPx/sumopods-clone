package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/mail"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

const googleCallbackPath = "/api/auth/google/callback"
const googleCookie = "__Secure-dockbench_google"
const googleTTL = 5 * time.Minute

type googleAuth struct {
	config   oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func configureGoogle(ctx context.Context, origin string) (*googleAuth, error) {
	clientID, secret := os.Getenv("GOOGLE_CLIENT_ID"), os.Getenv("GOOGLE_CLIENT_SECRET")
	if clientID == "" && secret == "" {
		return nil, nil
	}
	if clientID == "" || secret == "" || origin == "" {
		return nil, errors.New("Google sign-in requires both credentials and the public HTTPS origin")
	}
	provider, err := oidc.NewProvider(ctx, "https://accounts.google.com")
	if err != nil {
		return nil, errors.New("Google OIDC discovery unavailable")
	}
	return &googleAuth{
		config: oauth2.Config{ClientID: clientID, ClientSecret: secret, RedirectURL: origin + googleCallbackPath,
			Endpoint: provider.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "email"}},
		verifier: provider.Verifier(&oidc.Config{ClientID: clientID}),
	}, nil
}

func setGoogleCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: googleCookie, Value: value, Path: googleCallbackPath,
		MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func (a *app) googleStart(w http.ResponseWriter, r *http.Request) {
	state, nonce, verifier := id(), id(), oauth2.GenerateVerifier()
	if err := a.redis.Set(r.Context(), "dockbench:google:"+state, nonce+" "+verifier, googleTTL).Err(); err != nil {
		internal(w, err)
		return
	}
	setGoogleCookie(w, state, int(googleTTL/time.Second))
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, a.google.config.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusSeeOther)
}

func (a *app) googleCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	fail := func(reason string) {
		http.Redirect(w, r, "/?google="+reason+"#login", http.StatusSeeOther)
	}
	query := r.URL.Query()
	state, code := query.Get("state"), query.Get("code")
	cookie, err := r.Cookie(googleCookie)
	if err != nil || len(state) != 48 || len(query["state"]) != 1 || subtle.ConstantTimeCompare([]byte(state), []byte(cookie.Value)) != 1 {
		fail("rejected")
		return
	}
	setGoogleCookie(w, "", -1)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	attempt, err := a.redis.GetDel(ctx, "dockbench:google:"+state).Result()
	nonce, verifier, ok := strings.Cut(attempt, " ")
	if err != nil || !ok || query.Has("error") || len(query["code"]) != 1 || code == "" {
		fail("rejected")
		return
	}
	token, err := a.google.config.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		fail("rejected")
		return
	}
	raw, _ := token.Extra("id_token").(string)
	identity, err := a.google.verifier.Verify(ctx, raw)
	if err != nil || identity.Subject == "" || identity.Nonce != nonce {
		fail("rejected")
		return
	}
	var claims struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
	}
	if identity.Claims(&claims) != nil || !claims.Verified {
		fail("rejected")
		return
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 {
		fail("rejected")
		return
	}
	uid, err := a.googleAccount(ctx, identity.Subject, email)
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
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *app) googleAccount(ctx context.Context, subject, email string) (string, error) {
	var uid string
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "dockbench:google:"+subject); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, "SELECT id FROM users WHERE google_subject=$1", subject).Scan(&uid)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO users(id,email,google_subject) VALUES ($1,$2,$3)
			ON CONFLICT (email) DO NOTHING RETURNING id`, id(), email, subject).Scan(&uid)
	})
	return uid, err
}
