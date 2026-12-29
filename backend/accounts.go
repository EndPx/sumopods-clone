package main

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

type user struct {
	ID                string `json:"-"`
	Email             string `json:"email"`
	Balance           int64  `json:"balance"`
	BalanceSubcredits int64  `json:"balanceSubcredits"`
}

var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("dockbench-login-timing"), bcrypt.DefaultCost)

func (a *app) identity(r *http.Request) (string, error) {
	cookie, err := r.Cookie(cookieName)
	if errors.Is(err, http.ErrNoCookie) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(cookie.Value) != 48 {
		return "", nil
	}
	key, err := a.redis.Get(r.Context(), "dockbench:session:"+cookie.Value).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return key, err
}

func (a *app) authorize(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uid, err := a.identity(r)
		if err != nil {
			internal(w, err)
			return
		}
		if uid == "" {
			problem(w, 401, "Sign in required.")
			return
		}
		next(w, r, uid)
	}
}

func (a *app) sessionResponse(w http.ResponseWriter, r *http.Request, status int, u *user) {
	mode := a.provider.mode()
	if a.groqKey != "" || a.workersAIKey != "" {
		mode = "live"
	}
	body := map[string]any{"user": u, "aiMode": mode, "models": a.models(), "runtimeEnabled": a.runtime != nil, "imageRuntimeEnabled": u != nil && a.pilotAllowed(r, u.ID) && a.imageAllowed(u.ID), "imagePublic": a.publicImages}
	if a.cloneAccess != nil {
		body["pilotAccess"] = u != nil && a.pilotAllowed(r, u.ID)
		body["publicAccess"] = body["pilotAccess"] == false
	}
	if u != nil && a.pilotAllowed(r, u.ID) && a.hermesAllowed(u.ID) {
		body["hermesEnabled"] = true
	}
	if u != nil && a.pilotAllowed(r, u.ID) && a.imageAllowed(u.ID) && a.workloads != nil {
		if !a.publicImages {
			body["imagePinned"] = a.workloads.pinnedImage
		}
		ttl := a.workloadTTL
		if ttl <= 0 {
			ttl = workloadTTL
		}
		body["imageMaxBytes"] = a.registry.maxBytes
		body["imageTtlSeconds"] = int(ttl / time.Second)
	}
	if a.supabase != nil {
		body["supabaseGoogle"] = true
	}
	if a.emailCodeEnabled {
		body["emailCodeAvailable"] = true
	}
	if a.turnstile != nil {
		body["turnstileSiteKey"] = a.turnstile.siteKey
		body["loginTurnstileSiteKey"] = a.turnstile.siteKey
	}
	respond(w, status, body)
}

func (a *app) session(w http.ResponseWriter, r *http.Request) {
	uid, err := a.identity(r)
	if err != nil {
		internal(w, err)
		return
	}
	if uid == "" {
		a.sessionResponse(w, r, 200, nil)
		return
	}
	var u user
	err = a.db.QueryRow(r.Context(), "SELECT id,email,balance,balance_subcredits FROM users WHERE id=$1", uid).Scan(&u.ID, &u.Email, &u.Balance, &u.BalanceSubcredits)
	if errors.Is(err, pgx.ErrNoRows) {
		a.sessionResponse(w, r, 200, nil)
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	a.sessionResponse(w, r, 200, &u)
}

type credentials struct{ Email, Password string }

func validateCredentials(w http.ResponseWriter, input *credentials) bool {
	email, valid := normalizedEmail(input.Email)
	if !valid || len(input.Password) < 8 || len(input.Password) > 72 {
		problem(w, 400, "Use a valid email and a password of 8 to 72 bytes.")
		return false
	}
	input.Email = email
	return true
}

func normalizedEmail(value string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(value))
	address, err := mail.ParseAddress(email)
	return email, err == nil && address.Address == email && len(email) <= 254
}

func (a *app) register(w http.ResponseWriter, r *http.Request) {
	var input struct {
		credentials
		FirstName      string `json:"firstName"`
		LastName       string `json:"lastName"`
		CompanyName    string `json:"companyName"`
		TurnstileToken string `json:"turnstileToken"`
	}
	if !readJSON(w, r, &input, "email", "password", "firstName?", "lastName?", "companyName?", "turnstileToken?") || !validateCredentials(w, &input.credentials) {
		return
	}
	input.FirstName = strings.TrimSpace(input.FirstName)
	input.LastName = strings.TrimSpace(input.LastName)
	input.CompanyName = strings.TrimSpace(input.CompanyName)
	if utf8.RuneCountInString(input.FirstName) > 100 || utf8.RuneCountInString(input.LastName) > 100 || utf8.RuneCountInString(input.CompanyName) > 200 {
		problem(w, 400, "Use at most 100 characters for each name and 200 for the company name.")
		return
	}
	if a.turnstile != nil && !a.turnstile.verify(w, r, input.TurnstileToken, "register") {
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		internal(w, err)
		return
	}
	uid := id()
	_, err = a.db.Exec(r.Context(), "INSERT INTO users(id,email,password_hash,first_name,last_name,company_name) VALUES ($1,$2,$3,$4,$5,$6)", uid, input.Email, hash, input.FirstName, input.LastName, input.CompanyName)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		problem(w, 409, "Email already registered.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	a.signIn(w, r, uid, user{Email: input.Email}, 201)
}

func (a *app) login(w http.ResponseWriter, r *http.Request) {
	var input struct {
		credentials
		TurnstileToken string `json:"turnstileToken"`
	}
	if !readJSON(w, r, &input, "email", "password", "turnstileToken?") || !validateCredentials(w, &input.credentials) {
		return
	}
	if a.turnstile != nil && !a.turnstile.verify(w, r, input.TurnstileToken, "login") {
		return
	}
	var uid string
	var u user
	var hash []byte
	err := a.db.QueryRow(r.Context(), "SELECT id,email,balance,balance_subcredits,password_hash FROM users WHERE email=$1", input.Email).Scan(&uid, &u.Email, &u.Balance, &u.BalanceSubcredits, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		hash = dummyHash
	} else if err != nil {
		internal(w, err)
		return
	}
	hasPassword := len(hash) != 0 && uid != ""
	if !hasPassword {
		hash = dummyHash
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(input.Password)) != nil || !hasPassword {
		problem(w, 401, "Invalid email or password.")
		return
	}
	u.ID = uid
	a.signIn(w, r, uid, u, 200)
}

func (a *app) signIn(w http.ResponseWriter, r *http.Request, uid string, u user, status int) {
	u.ID = uid
	if err := a.createSession(w, r, uid); err != nil {
		internal(w, err)
		return
	}
	a.sessionResponse(w, r, status, &u)
}

func (a *app) createSession(w http.ResponseWriter, r *http.Request, uid string) error {
	token := id()
	_, err := a.redis.TxPipelined(r.Context(), func(p redis.Pipeliner) error {
		p.Set(r.Context(), "dockbench:session:"+token, uid, sessionTTL)
		if cookie, err := r.Cookie(cookieName); err == nil && len(cookie.Value) == 48 {
			p.Del(r.Context(), "dockbench:session:"+cookie.Value)
		}
		return nil
	})
	if err != nil {
		return err
	}
	a.setCookie(w, token, int(sessionTTL/time.Second))
	return nil
}

func (a *app) setCookie(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/api", Secure: a.origin != "", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(cookieName); err == nil && len(cookie.Value) == 48 {
		if err := a.redis.Del(r.Context(), "dockbench:session:"+cookie.Value).Err(); err != nil {
			internal(w, err)
			return
		}
	}
	a.setCookie(w, "", -1)
	w.WriteHeader(204)
}

type transaction struct {
	ID              string    `json:"id"`
	Kind            string    `json:"kind"`
	Delta           int       `json:"delta"`
	CreatedAt       time.Time `json:"createdAt"`
	DeltaSubcredits *int64    `json:"deltaSubcredits,omitempty"`
	Model           *string   `json:"model,omitempty"`
	InputTokens     *int64    `json:"inputTokens,omitempty"`
	OutputTokens    *int64    `json:"outputTokens,omitempty"`
	InputRate       *int64    `json:"inputMilliUSDPerMillion,omitempty"`
	OutputRate      *int64    `json:"outputMilliUSDPerMillion,omitempty"`
	Status          *string   `json:"status,omitempty"`
}

func (a *app) transactions(w http.ResponseWriter, r *http.Request, uid string) {
	rows, err := a.db.Query(r.Context(), `SELECT l.id,l.kind,l.delta,l.created_at,l.delta_subcredits,a.model,a.input_tokens,a.output_tokens,a.input_rate,a.output_rate,a.status
		FROM ledger l LEFT JOIN ai_requests a ON l.kind='ai_charge' AND l.delta_subcredits IS NOT NULL
		AND a.id=l.reference_id AND a.user_id=l.user_id
		WHERE l.user_id=$1 ORDER BY l.created_at DESC,l.id`, uid)
	if err != nil {
		internal(w, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[transaction])
	if err != nil {
		internal(w, err)
		return
	}
	if items == nil {
		items = []transaction{}
	}
	respond(w, 200, map[string]any{"transactions": items})
}

type topup struct {
	ID     string `json:"id"`
	Amount int    `json:"amount"`
	Status string `json:"status"`
}

func (a *app) topup(w http.ResponseWriter, r *http.Request, uid string) {
	var input struct{ Amount int }
	if !readJSON(w, r, &input, "amount") {
		return
	}
	if input.Amount != 10 && input.Amount != 25 && input.Amount != 50 {
		problem(w, 400, "Select 10, 25 or 50 credits.")
		return
	}
	t := topup{ID: id(), Amount: input.Amount, Status: "pending"}
	_, err := a.db.Exec(r.Context(), "INSERT INTO topups(id,user_id,amount) VALUES ($1,$2,$3)", t.ID, uid, t.Amount)
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 201, t)
}

func record(ctx context.Context, tx pgx.Tx, uid, kind, reference string, delta int) error {
	_, err := tx.Exec(ctx, "INSERT INTO ledger(id,user_id,kind,reference_id,delta) VALUES ($1,$2,$3,$4,$5)", id(), uid, kind, reference, delta)
	return err
}

var errCloneTopupLimit = errors.New("clone owner sandbox allocation exhausted")

func (a *app) confirm(w http.ResponseWriter, r *http.Request, uid string) {
	t := topup{ID: r.PathValue("id")}
	var balance creditBalance
	ctx := r.Context()
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT amount,status FROM topups WHERE id=$1 AND user_id=$2 FOR UPDATE", t.ID, uid).Scan(&t.Amount, &t.Status); err != nil {
			return err
		}
		if t.Status == "confirmed" {
			return tx.QueryRow(ctx, "SELECT balance,balance_subcredits FROM users WHERE id=$1", uid).Scan(&balance.Whole, &balance.Fraction)
		}
		if a.isCloneOwner(uid) {
			var locked string
			if err := tx.QueryRow(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", uid).Scan(&locked); err != nil {
				return err
			}
			var confirmed int
			if err := tx.QueryRow(ctx, "SELECT COALESCE(SUM(amount),0) FROM topups WHERE user_id=$1 AND status='confirmed'", uid).Scan(&confirmed); err != nil {
				return err
			}
			if confirmed+t.Amount > cloneOwnerTopupLimit {
				return errCloneTopupLimit
			}
		}
		if err := record(ctx, tx, uid, "topup", t.ID, t.Amount); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE topups SET status='confirmed' WHERE id=$1 AND user_id=$2", t.ID, uid); err != nil {
			return err
		}
		t.Status = "confirmed"
		return tx.QueryRow(ctx, "UPDATE users SET balance=balance+$2 WHERE id=$1 RETURNING balance,balance_subcredits", uid, t.Amount).Scan(&balance.Whole, &balance.Fraction)
	})
	if errors.Is(err, errCloneTopupLimit) {
		problem(w, 409, "This account has reached its pilot sandbox top-up limit.")
		return
	}
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, 404, "Top-up not found.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 200, struct {
		topup
		creditBalance
	}{t, balance})
}
