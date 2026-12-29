package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const workspaceInputBytes = 3000
const apiKeyPrefix = "dbk_"
const maxKeyBudgetSubcredits = 1<<53 - 1

func openAIError(w http.ResponseWriter, status int, code, message string) {
	kind := "invalid_request_error"
	switch {
	case status == 401:
		kind = "authentication_error"
		w.Header().Set("WWW-Authenticate", "Bearer")
	case status == 429:
		kind = "rate_limit_error"
	case status >= 500:
		kind = "server_error"
	}
	respond(w, status, map[string]any{"error": map[string]any{
		"message": message, "type": kind, "param": nil, "code": strings.ToLower(code),
	}})
}

type apiKeyRecord struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Masked           string     `json:"masked"`
	CreatedAt        time.Time  `json:"createdAt"`
	RevokedAt        *time.Time `json:"revokedAt"`
	BudgetSubcredits *int64     `json:"budgetSubcredits"`
	AllowedModels    []string   `json:"allowedModels"`
}

type apiKeyContextKey struct{}

type apiKeyAccess struct {
	ID            string
	AllowedModels []string
}

func (access apiKeyAccess) allows(model string) bool {
	return len(access.AllowedModels) == 0 || slices.Contains(access.AllowedModels, model)
}

func (a *app) listAPIKeys(w http.ResponseWriter, r *http.Request, uid string) {
	rows, err := a.db.Query(r.Context(), `SELECT id,name,'dbk_…'||suffix,created_at,revoked_at,budget_subcredits,allowed_models
		FROM ai_api_keys WHERE user_id=$1 ORDER BY revoked_at IS NOT NULL, created_at DESC, id DESC LIMIT 100`, uid)
	if err != nil {
		internal(w, err)
		return
	}
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[apiKeyRecord])
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 200, map[string]any{"keys": keys})
}

func (a *app) createAPIKey(w http.ResponseWriter, r *http.Request, uid string) {
	if !a.tokenBilling || a.workersAIKey == "" {
		problem(w, 503, "Key creation requires metered AI.")
		return
	}
	var input struct {
		Name             string   `json:"name"`
		BudgetSubcredits *int64   `json:"budgetSubcredits"`
		AllowedModels    []string `json:"allowedModels"`
	}
	if !readJSON(w, r, &input, "name", "budgetSubcredits?", "allowedModels?") {
		return
	}
	name := strings.TrimSpace(input.Name)
	if len(name) == 0 || len(name) > 80 {
		problem(w, 400, "Enter a key name of up to 80 bytes.")
		return
	}
	if input.BudgetSubcredits != nil && (*input.BudgetSubcredits <= 0 || *input.BudgetSubcredits > maxKeyBudgetSubcredits) {
		problem(w, 400, "Enter a positive API key budget within the supported credit range.")
		return
	}
	var meteredModels []string
	for _, model := range a.models() {
		if model.Pricing != nil {
			meteredModels = append(meteredModels, model.ID)
		}
	}
	allowedModels := make([]string, 0, len(meteredModels))
	for _, model := range input.AllowedModels {
		if !slices.Contains(meteredModels, model) || slices.Contains(allowedModels, model) {
			problem(w, 400, "Choose distinct models from the AI API catalog.")
			return
		}
		allowedModels = append(allowedModels, model)
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		internal(w, err)
		return
	}
	value := apiKeyPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	digest := sha256.Sum256([]byte(value))
	suffix := value[len(value)-6:]
	key := apiKeyRecord{
		ID: id(), Name: name, Masked: apiKeyPrefix + "…" + suffix,
		BudgetSubcredits: input.BudgetSubcredits, AllowedModels: allowedModels,
	}
	err := pgx.BeginFunc(r.Context(), a.db, func(tx pgx.Tx) error {
		var owner string
		if err := tx.QueryRow(r.Context(), "SELECT id FROM users WHERE id=$1 FOR UPDATE", uid).Scan(&owner); err != nil {
			return err
		}
		return tx.QueryRow(r.Context(), `INSERT INTO ai_api_keys(id,user_id,name,digest,suffix,budget_subcredits,allowed_models)
			SELECT $1,$2,$3,$4,$5,$6,$7 WHERE (SELECT count(*) FROM ai_api_keys WHERE user_id=$2 AND revoked_at IS NULL)<20
			RETURNING created_at`, key.ID, uid, key.Name, digest[:], suffix, key.BudgetSubcredits, key.AllowedModels).Scan(&key.CreatedAt)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, 409, "Revoke an active key before creating another.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 201, map[string]any{"key": key, "secret": value})
}

func (a *app) revokeAPIKey(w http.ResponseWriter, r *http.Request, uid string) {
	result, err := a.db.Exec(r.Context(), `UPDATE ai_api_keys SET revoked_at=COALESCE(revoked_at,now())
		WHERE user_id=$1 AND id=$2`, uid, r.PathValue("id"))
	if err != nil {
		internal(w, err)
		return
	}
	if result.RowsAffected() == 0 {
		problem(w, 404, "API key not found.")
		return
	}
	w.WriteHeader(204)
}

func (a *app) authorizeAPI(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		reject := func() { openAIError(w, 401, "invalid_api_key", "A valid SumoPod API key is required.") }
		if !strings.EqualFold(scheme, "Bearer") || len(value) != len(apiKeyPrefix)+43 || !strings.HasPrefix(value, apiKeyPrefix) {
			reject()
			return
		}
		digest := sha256.Sum256([]byte(value))
		var uid string
		var access apiKeyAccess
		if err := a.db.QueryRow(r.Context(), `SELECT user_id,id,allowed_models FROM ai_api_keys WHERE digest=$1 AND revoked_at IS NULL`, digest[:]).
			Scan(&uid, &access.ID, &access.AllowedModels); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				reject()
				return
			}
			openAIError(w, 503, "service_unavailable", "Key verification is unavailable.")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), apiKeyContextKey{}, access)), uid)
	}
}

func (a *app) listV1Models(w http.ResponseWriter, r *http.Request, _ string) {
	access, _ := r.Context().Value(apiKeyContextKey{}).(apiKeyAccess)
	data := make([]map[string]any, 0, 2)
	for _, model := range a.models() {
		if model.Pricing != nil && access.allows(model.ID) {
			data = append(data, map[string]any{"id": model.ID, "object": "model", "created": 0, "owned_by": "dockbench"})
		}
	}
	respond(w, 200, map[string]any{"object": "list", "data": data})
}

type completionInput struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
}

func validIdempotencyHeader(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if character < '!' || character > '~' {
			return false
		}
	}
	return true
}

func validMessages(messages []chatMessage) bool {
	if len(messages) == 0 || len(messages) > 32 || messages[len(messages)-1].Role != "user" {
		return false
	}
	total := 0
	for i, message := range messages {
		total += len(message.Content)
		switch message.Role {
		case "system":
			if i != 0 {
				return false
			}
		case "user", "assistant":
		default:
			return false
		}
		if total > workspaceInputBytes || strings.TrimSpace(message.Content) == "" || strings.ContainsRune(message.Content, 0) {
			return false
		}
	}
	return true
}

func (a *app) workspaceCompletion(source string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, uid string) {
		fail := func(status int, code, message string) {
			if source == "api" {
				openAIError(w, status, code, message)
			} else {
				problem(w, status, message, code)
			}
		}
		var input completionInput
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Stream || !validMessages(input.Messages) {
			fail(400, "invalid_request", fmt.Sprintf("Provide text messages ending with a user message, up to %d UTF-8 bytes in total. Streaming is unavailable.", workspaceInputBytes))
			return
		}
		if !a.tokenBilling || a.workersAIKey == "" {
			fail(503, "service_unavailable", "Metered chat is unavailable.")
			return
		}
		if access, ok := r.Context().Value(apiKeyContextKey{}).(apiKeyAccess); ok && !access.allows(input.Model) {
			fail(404, "model_not_found", "This API key does not have access to the requested model.")
			return
		}
		for _, model := range a.models() {
			if model.ID == input.Model && model.Pricing != nil {
				provider := aiProvider{a.origin + workersAIPath, a.workersAIKey, model.Model}
				a.meteredChat(w, r, uid, r.Header.Get("Idempotency-Key"), source, input.Messages, model, provider)
				return
			}
		}
		fail(404, "model_not_found", "Choose a supported model ID.")
	}
}

func completionResponse(reply tokenReply) map[string]any {
	return map[string]any{
		"id": "chatcmpl-" + reply.ID, "object": "chat.completion", "created": reply.Created.Unix(), "model": reply.Model.ID,
		"choices": []map[string]any{{"index": 0, "finish_reason": reply.FinishReason,
			"message": chatMessage{Role: "assistant", Content: reply.Reply}}},
		"usage": map[string]any{"prompt_tokens": reply.Usage.Input, "completion_tokens": reply.Usage.Output,
			"total_tokens": reply.Usage.Input + reply.Usage.Output},
	}
}

type aiUsageEntry struct {
	ID           string    `json:"id"`
	Time         time.Time `json:"time"`
	Source       string    `json:"source"`
	Model        *string   `json:"model"`
	InputTokens  *int      `json:"inputTokens"`
	OutputTokens *int      `json:"outputTokens"`
	Subcredits   int64     `json:"costSubcredits"`
}

func (a *app) aiUsage(w http.ResponseWriter, r *http.Request, uid string) {
	q := r.URL.Query()
	days := 7
	var err error
	if q.Get("days") != "" {
		days, err = strconv.Atoi(q.Get("days"))
	}
	source, model := q.Get("source"), q.Get("model")
	if err != nil || days < 1 || days > 90 || len(model) > 180 ||
		(source != "" && source != "api" && source != "playground" && source != "legacy") {
		problem(w, 400, "Invalid usage filters.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	rows, err := a.db.Query(ctx, `SELECT request.id, request.created_at, request.source, request.model,
		request.input_tokens, request.output_tokens, -COALESCE(charge.delta_subcredits,charge.delta::bigint*$2)
		FROM ai_requests request JOIN ledger charge ON charge.reference_id=request.id AND charge.user_id=request.user_id AND charge.kind='ai_charge'
		WHERE request.user_id=$1 AND request.status='completed' AND request.created_at >= now()-make_interval(days => $3)
		AND ($4='' OR request.source=$4) AND ($5='' OR request.model=$5)
		ORDER BY request.created_at DESC,request.id DESC LIMIT 101`, uid, int64(subcreditsPerCredit), days, source, model)
	if err != nil {
		internal(w, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[aiUsageEntry])
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 200, map[string]any{"items": items[:min(100, len(items))], "truncated": len(items) > 100})
}
