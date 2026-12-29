package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

const subcreditsPerCredit = 10_000_000
const maxInputTokens = 4096
const maxOutputTokens = 384

type tokenPricing struct {
	InputRate  int64 `json:"inputMilliUSDPerMillion"`
	OutputRate int64 `json:"outputMilliUSDPerMillion"`
	Reserve    int64 `json:"reserveSubcredits"`
}

func newTokenPricing(in, out int64) *tokenPricing {
	return &tokenPricing{in, out, in*maxInputTokens + out*maxOutputTokens}
}

type tokenUsage struct {
	Input  int64 `json:"prompt_tokens"`
	Output int64 `json:"completion_tokens"`
}

func (u tokenUsage) valid() bool {
	return u.Input > 0 && u.Input <= maxInputTokens && u.Output > 0 && u.Output <= maxOutputTokens
}

func (p tokenPricing) cost(u tokenUsage) int64 {
	return u.Input*p.InputRate + u.Output*p.OutputRate
}

type creditBalance struct {
	Whole    int64 `json:"balance"`
	Fraction int64 `json:"balanceSubcredits"`
}

func (b creditBalance) covers(amount int64) bool {
	whole, fraction := amount/subcreditsPerCredit, amount%subcreditsPerCredit
	return b.Whole > whole || b.Whole == whole && b.Fraction >= fraction
}

func (b creditBalance) debit(amount int64) creditBalance {
	b.Whole -= amount / subcreditsPerCredit
	b.Fraction -= amount % subcreditsPerCredit
	if b.Fraction < 0 {
		b.Whole--
		b.Fraction += subcreditsPerCredit
	}
	return b
}

type tokenReply struct {
	creditBalance
	ID           string     `json:"id"`
	Created      time.Time  `json:"createdAt"`
	FinishReason string     `json:"finishReason"`
	Reply        string     `json:"reply"`
	Mode         string     `json:"mode"`
	Model        aiModel    `json:"model"`
	Usage        tokenUsage `json:"usage"`
	Cost         int64      `json:"costSubcredits"`
}

var requestKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,64}$`)
var errDuplicateAIRequest = errors.New("AI request key conflict")
var errAIKeyRevoked = errors.New("AI API key revoked")
var errAIKeyBudget = errors.New("AI API key budget exhausted")

func (a *app) tokenChat(w http.ResponseWriter, r *http.Request, uid, prompt, key string, model aiModel, provider aiProvider) {
	a.meteredChat(w, r, uid, key, "legacy", []chatMessage{{Role: "user", Content: prompt}}, model, provider)
}

func (a *app) meteredChat(w http.ResponseWriter, r *http.Request, uid, key, source string, messages []chatMessage, model aiModel, provider aiProvider) {
	fail := func(status int, code, message string) {
		if source == "api" {
			openAIError(w, status, code, message)
			return
		}
		problem(w, status, message, code)
	}
	success := func(reply tokenReply) {
		if source == "api" {
			respond(w, 200, completionResponse(reply))
			return
		}
		respond(w, 200, reply)
	}
	if key == "" {
		key = id()
	}
	if (source == "legacy" && !requestKeyPattern.MatchString(key)) ||
		(source != "legacy" && !validIdempotencyHeader(key)) {
		fail(400, "INVALID_REQUEST_KEY", "Invalid request key.")
		return
	}
	payload, _ := json.Marshal(messages)
	fingerprintInput := "\x00workspace\x00" + model.Model + "\x00" + string(payload)
	if len(messages) == 1 && messages[0].Role == "user" {
		// Preserve the fingerprint stored by the original single-prompt route.
		fingerprintInput = model.Model + "\x00" + messages[0].Content
	}
	hash := sha256.Sum256([]byte(fingerprintInput))
	fingerprint := hex.EncodeToString(hash[:])
	rid := id()
	detached := context.WithoutCancel(r.Context())
	ctx, cancel := context.WithTimeout(detached, 8*time.Second)
	reply := tokenReply{ID: rid, Mode: "live", Model: model}
	access, hasAPIKey := r.Context().Value(apiKeyContextKey{}).(apiKeyAccess)
	var apiKeyID *string
	if hasAPIKey {
		apiKeyID = &access.ID
	}
	var previous string
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT balance,balance_subcredits FROM users WHERE id=$1 FOR UPDATE", uid).
			Scan(&reply.Whole, &reply.Fraction); err != nil {
			return err
		}
		var keyBudget *int64
		if hasAPIKey {
			err := tx.QueryRow(ctx, `SELECT budget_subcredits FROM ai_api_keys
				WHERE id=$1 AND user_id=$2 AND revoked_at IS NULL FOR SHARE`, access.ID, uid).Scan(&keyBudget)
			if errors.Is(err, pgx.ErrNoRows) {
				return errAIKeyRevoked
			}
			if err != nil {
				return err
			}
		}
		var savedHash string
		var inputRate, outputRate int64
		err := tx.QueryRow(ctx, `SELECT id,created_at,status,request_fingerprint,COALESCE(response_text,''),COALESCE(input_tokens,0),
			COALESCE(output_tokens,0),input_rate,output_rate,finish_reason FROM ai_requests WHERE user_id=$1 AND request_key=$2`, uid, key).
			Scan(&reply.ID, &reply.Created, &previous, &savedHash, &reply.Reply, &reply.Usage.Input, &reply.Usage.Output, &inputRate, &outputRate, &reply.FinishReason)
		if err == nil {
			if savedHash != fingerprint {
				return errDuplicateAIRequest
			}
			reply.Model.Pricing = newTokenPricing(inputRate, outputRate)
			reply.Cost = reply.Model.Pricing.cost(reply.Usage)
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var pending int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(sum(COALESCE(reserved_subcredits,$2)),0)::bigint
			FROM ai_requests WHERE user_id=$1 AND status='reserved' AND NOT prepaid`, uid, int64(subcreditsPerCredit)).Scan(&pending); err != nil {
			return err
		}
		if !reply.covers(pending + model.Pricing.Reserve) {
			return pgx.ErrNoRows
		}
		if keyBudget != nil {
			var covered bool
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(CASE WHEN request.status='reserved'
				THEN request.reserved_subcredits ELSE -charge.delta_subcredits END),0) <= $2::bigint
				FROM ai_requests request LEFT JOIN ledger charge ON charge.reference_id=request.id
				AND charge.user_id=request.user_id AND charge.kind='ai_charge'
				WHERE request.api_key_id=$1 AND request.status IN ('reserved','completed')`, access.ID,
				*keyBudget-model.Pricing.Reserve).Scan(&covered); err != nil {
				return err
			}
			if !covered {
				return errAIKeyBudget
			}
		}
		if err := reserveProviderQuota(ctx, tx); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO ai_requests(id,user_id,status,reserved_subcredits,request_key,request_fingerprint,model,input_rate,output_rate,source,api_key_id)
			VALUES ($1,$2,'reserved',$3,$4,$5,$6,$7,$8,$9,$10) RETURNING created_at`, rid, uid, model.Pricing.Reserve, key, fingerprint,
			model.Model, model.Pricing.InputRate, model.Pricing.OutputRate, source, apiKeyID).Scan(&reply.Created)
	})
	cancel()
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		fail(409, "INSUFFICIENT_CREDITS", "Insufficient credits for the model reservation.")
	case errors.Is(err, errAIQuota):
		fail(429, "AI_QUOTA", "The free AI request limit has been reached.")
	case errors.Is(err, errAIKeyRevoked):
		fail(401, "INVALID_API_KEY", "A valid SumoPod API key is required.")
	case errors.Is(err, errAIKeyBudget):
		fail(429, "API_KEY_BUDGET_EXCEEDED", "The API key budget cannot cover another request.")
	case errors.Is(err, errDuplicateAIRequest):
		fail(409, "AI_KEY_CONFLICT", "Request key already used for different messages or model.")
	case err != nil:
		fail(500, "INTERNAL_ERROR", "Could not reserve the AI request.")
	case previous == "completed":
		success(reply)
	case previous == "reserved":
		fail(409, "AI_IN_PROGRESS", "This request is still running.")
	case previous == "refunded":
		fail(502, "PROVIDER_FAILED", "AI request failed.")
	default:
		reply.Reply, err = provider.complete(r.Context(), messages, &reply.FinishReason, &reply.Usage)
		if err != nil {
			ctx, cancel = context.WithTimeout(detached, 8*time.Second)
			defer cancel()
			if err := a.refund(ctx, uid, rid); err != nil {
				fail(500, "INTERNAL_ERROR", "Could not release the AI reservation.")
				return
			}
			fail(502, "PROVIDER_FAILED", "AI request failed.")
			return
		}
		reply.Cost = model.Pricing.cost(reply.Usage)
		ctx, cancel = context.WithTimeout(detached, 8*time.Second)
		defer cancel()
		if err := a.settleTokens(ctx, uid, rid, &reply); err != nil {
			// Keep the retry key usable if the commit succeeded but its result was lost.
			// Recovery releases the reservation if it did not commit.
			fail(500, "INTERNAL_ERROR", "Could not settle the AI request.")
			return
		}
		success(reply)
	}
}

func (a *app) settleTokens(ctx context.Context, uid, rid string, reply *tokenReply) error {
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var before creditBalance
		if err := tx.QueryRow(ctx, "SELECT balance,balance_subcredits FROM users WHERE id=$1 FOR UPDATE", uid).
			Scan(&before.Whole, &before.Fraction); err != nil {
			return err
		}
		if !before.covers(reply.Cost) {
			return pgx.ErrNoRows
		}
		result, err := tx.Exec(ctx, `UPDATE ai_requests SET status='completed',input_tokens=$3,output_tokens=$4,response_text=$5,finish_reason=$7
			WHERE id=$1 AND user_id=$2 AND status='reserved' AND reserved_subcredits >= $6`,
			rid, uid, reply.Usage.Input, reply.Usage.Output, reply.Reply, reply.Cost, reply.FinishReason)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return pgx.ErrNoRows
		}
		reply.creditBalance = before.debit(reply.Cost)
		if _, err := tx.Exec(ctx, "UPDATE users SET balance=$2,balance_subcredits=$3 WHERE id=$1", uid, reply.Whole, reply.Fraction); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO ledger(id,user_id,kind,reference_id,delta,delta_subcredits) VALUES ($1,$2,'ai_charge',$3,$4,$5)",
			id(), uid, rid, reply.Whole-before.Whole, -reply.Cost)
		return err
	})
}
