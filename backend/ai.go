package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const chatCost = 1
const providerTimeout = 15 * time.Second

type aiProvider struct{ endpoint, key, model string }

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

const groqEndpoint = "https://api.groq.com/openai/v1/chat/completions"
const workersAIPath = "/__dockbench/ai/chat/completions"

type aiModel struct {
	ID       string        `json:"id"`
	Provider string        `json:"provider"`
	Model    string        `json:"model"`
	Pricing  *tokenPricing `json:"pricing,omitempty"`
}

func (a *app) models() []aiModel {
	if a.workersAIKey != "" {
		models := []aiModel{
			{"workers-granite", "Workers AI", "@cf/ibm-granite/granite-4.0-h-micro", nil},
			{"workers-mistral", "Workers AI", "@cf/mistralai/mistral-small-3.1-24b-instruct", nil},
		}
		if a.tokenBilling {
			models[0].Pricing = newTokenPricing(17, 112)
			models[1].Pricing = newTokenPricing(351, 555)
		}
		return models
	}
	if a.groqKey != "" {
		return []aiModel{{"groq-oss-20b", "Groq", "openai/gpt-oss-20b", nil}, {"groq-oss-120b", "Groq", "openai/gpt-oss-120b", nil}}
	}
	if a.provider.mode() == "live" {
		return []aiModel{{"default", "Configured model", a.provider.model, nil}}
	}
	return []aiModel{{"default", "SumoPod fixture", "Demo response", nil}}
}

var errAIQuota = errors.New("AI free-tier request limit")

func reserveProviderQuota(ctx context.Context, tx pgx.Tx) error {
	for _, limit := range []struct {
		period string
		max    int
	}{{"minute", 2}, {"day", 80}} {
		result, err := tx.Exec(ctx, `INSERT INTO ai_provider_quota (starts_at,period,requests)
			VALUES (date_trunc($1, now(), 'UTC'),$1,1)
			ON CONFLICT (starts_at,period) DO UPDATE SET requests=ai_provider_quota.requests+1
			WHERE ai_provider_quota.requests < $2`, limit.period, limit.max)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return errAIQuota
		}
	}
	return nil
}

func configuredProvider() (aiProvider, error) {
	base, key, model := os.Getenv("AI_API_BASE_URL"), os.Getenv("AI_API_KEY"), os.Getenv("AI_MODEL")
	if base == "" && key == "" && model == "" {
		return aiProvider{}, nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || key == "" || strings.TrimSpace(model) == "" ||
		(u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"))) {
		return aiProvider{}, errors.New("AI configuration requires a valid base URL, API key and model")
	}
	return aiProvider{strings.TrimRight(u.String(), "/") + "/chat/completions", key, model}, nil
}

func (p aiProvider) mode() string {
	if p.endpoint == "" {
		return "demo"
	}
	return "live"
}

func (p aiProvider) reply(ctx context.Context, prompt string, metered ...*tokenUsage) (string, error) {
	if p.mode() == "demo" {
		excerpt := []rune(prompt)
		if len(excerpt) > 160 {
			excerpt = excerpt[:160]
		}
		return "SumoPod demo fixture. Live mode would send this prompt to the configured model: " + string(excerpt), nil
	}
	return p.complete(ctx, []chatMessage{{Role: "user", Content: prompt}}, nil, metered...)
}

func (p aiProvider) complete(ctx context.Context, messages []chatMessage, finishReason *string, metered ...*tokenUsage) (string, error) {
	input := map[string]any{
		"model":    p.model,
		"messages": messages,
	}
	if p.endpoint == groqEndpoint {
		input["max_completion_tokens"] = 384
	}
	body, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+p.key)
	request.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: providerTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", errors.New("provider rejected request")
	}
	const maxResponse = 256 << 10
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return "", errors.New("invalid provider response size")
	}
	var result struct {
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
		Usage *tokenUsage
	}
	if json.Unmarshal(data, &result) != nil || len(result.Choices) == 0 || strings.TrimSpace(result.Choices[0].Message.Content) == "" {
		return "", errors.New("invalid provider response")
	}
	if len(metered) > 0 {
		if result.Usage == nil || !result.Usage.valid() {
			return "", errors.New("provider response missing trustworthy usage")
		}
		*metered[0] = *result.Usage
		if finishReason != nil {
			*finishReason = "stop"
			if result.Choices[0].FinishReason == "length" || result.Usage.Output == maxOutputTokens {
				*finishReason = "length"
			}
		}
	}
	return result.Choices[0].Message.Content, nil
}

func (a *app) chat(w http.ResponseWriter, r *http.Request, uid string) {
	var input struct{ Prompt, Model, RequestKey string }
	if !readJSON(w, r, &input, "prompt", "model?", "requestKey?") {
		return
	}
	models := a.models()
	selected := models[0]
	if input.Model != "" {
		found := false
		for _, model := range models {
			if model.ID == input.Model {
				selected, found = model, true
				break
			}
		}
		if !found {
			problem(w, 400, "Choose a supported AI model.")
			return
		}
	}
	provider := a.provider
	promptLimit := 4000
	if selected.Provider == "Groq" {
		provider = aiProvider{groqEndpoint, a.groqKey, selected.Model}
		promptLimit = 1000
	}
	if selected.Provider == "Workers AI" {
		provider = aiProvider{a.origin + workersAIPath, a.workersAIKey, selected.Model}
		promptLimit = 1000
	}
	input.Prompt = strings.TrimSpace(input.Prompt)
	if input.Prompt == "" || len(input.Prompt) > promptLimit {
		problem(w, 400, "Enter a prompt within the selected model's input limit.")
		return
	}
	if selected.Pricing != nil {
		a.tokenChat(w, r, uid, input.Prompt, input.RequestKey, selected, provider)
		return
	}
	rid := id()
	detached := context.WithoutCancel(r.Context())
	ctx, cancel := context.WithTimeout(detached, 8*time.Second)
	var balance int64
	var fraction int
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT balance FROM users WHERE id=$1 FOR UPDATE", uid).Scan(&balance); err != nil {
			return err
		}
		var pending int64
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM ai_requests WHERE user_id=$1 AND status='reserved' AND NOT prepaid", uid).Scan(&pending); err != nil {
			return err
		}
		if balance-pending*chatCost < chatCost {
			return pgx.ErrNoRows
		}
		if selected.Provider == "Groq" || selected.Provider == "Workers AI" {
			if err := reserveProviderQuota(ctx, tx); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "INSERT INTO ai_requests (id,user_id,status) VALUES ($1,$2,'reserved')", rid, uid)
		return err
	})
	cancel()
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, 409, "Insufficient credits.", "INSUFFICIENT_CREDITS")
		return
	}
	if errors.Is(err, errAIQuota) {
		problem(w, 429, "The free AI request limit has been reached.", "AI_QUOTA")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	reply, err := provider.reply(r.Context(), input.Prompt)
	if err != nil {
		a.providerFailure(w, detached, uid, rid)
		return
	}
	ctx, cancel = context.WithTimeout(detached, 8*time.Second)
	defer cancel()
	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "UPDATE users SET balance=balance-$2 WHERE id=$1 AND balance>=$2 RETURNING balance,balance_subcredits", uid, chatCost).Scan(&balance, &fraction); err != nil {
			return err
		}
		result, err := tx.Exec(ctx, "UPDATE ai_requests SET status='completed' WHERE id=$1 AND user_id=$2 AND status='reserved'", rid, uid)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		return record(ctx, tx, uid, "ai_charge", rid, -chatCost)
	})
	if err != nil {
		a.providerFailure(w, detached, uid, rid)
		return
	}
	respond(w, 200, map[string]any{"reply": reply, "balance": balance, "balanceSubcredits": fraction, "mode": provider.mode(), "model": selected})
}

func (a *app) providerFailure(w http.ResponseWriter, detached context.Context, uid, rid string) {
	ctx, cancel := context.WithTimeout(detached, 8*time.Second)
	defer cancel()
	if err := a.refund(ctx, uid, rid); err != nil {
		internal(w, err)
		return
	}
	problem(w, 502, "AI request failed.", "PROVIDER_FAILED")
}

func (a *app) refund(ctx context.Context, uid, rid string) error {
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var prepaid bool
		err := tx.QueryRow(ctx, "UPDATE ai_requests SET status='refunded' WHERE id=$1 AND user_id=$2 AND status='reserved' RETURNING prepaid", rid, uid).Scan(&prepaid)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || !prepaid {
			return err
		}
		if err := record(ctx, tx, uid, "ai_refund", rid, chatCost); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE users SET balance=balance+$2 WHERE id=$1", uid, chatCost)
		return err
	})
}

func (a *app) recoverAI() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := a.refundExpired(ctx); err != nil {
			// A subsequent tick retries any reservation left in PostgreSQL.
			log.Printf("AI reservation recovery: %v", err)
		}
		cancel()
	}
}

func (a *app) refundExpired(ctx context.Context) error {
	rows, err := a.db.Query(ctx, "SELECT id,user_id FROM ai_requests WHERE status='reserved' AND created_at < now() - interval '2 minutes' LIMIT 100")
	if err != nil {
		return err
	}
	type reservation struct{ ID, UserID string }
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reservation])
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := a.refund(ctx, item.UserID, item.ID); err != nil {
			return err
		}
	}
	return nil
}
