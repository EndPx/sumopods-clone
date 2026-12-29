package main

import (
	"bytes"
	"crypto/subtle"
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

const (
	sumopodSandboxHost         = "api-pay-sandbox.sumopod.com"
	sumopodCheckoutSandboxHost = "pay-sandbox.sumopod.com"
	sumopodWebhookPath         = "/api/webhooks/sumopod-sandbox"
	sumopodProvider            = "sumopod"
	sumopodAmountIDR           = 50000
	sumopodCreditCents         = 300
)

type sumopodSandbox struct {
	apiKey, webhookToken, project string
	client                        *http.Client
}

func configuredSumopodSandbox() *sumopodSandbox {
	return &sumopodSandbox{
		apiKey:       os.Getenv("SUMOPOD_SANDBOX_API_KEY"),
		webhookToken: os.Getenv("SUMOPOD_SANDBOX_WEBHOOK_TOKEN"),
		project:      strings.TrimSpace(os.Getenv("SUMOPOD_SANDBOX_PROJECT")),
		client: &http.Client{Timeout: 7 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (s *sumopodSandbox) webhookReady() bool {
	return s != nil && s.project != "" && strings.HasPrefix(s.webhookToken, "whtok_") && len(s.webhookToken) > len("whtok_")
}

func (s *sumopodSandbox) checkoutReady() bool {
	return s.webhookReady() && s.apiKey != ""
}

func validSumopodCheckout(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" ||
		(u.Host != "pay.sumopod.com" && u.Host != sumopodCheckoutSandboxHost && u.Host != sumopodSandboxHost) {
		return false
	}
	linkID, ok := strings.CutPrefix(u.EscapedPath(), "/pay/")
	return ok && linkID != "" && !strings.ContainsFunc(linkID, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_')
	})
}

type sumopodPaymentData struct {
	PaymentID string `json:"payment_id"`
	OrderID   string `json:"order_id"`
	Amount    int64  `json:"amount"`
	Currency  string `json:"currency"`
	Status    string `json:"status"`
	Link      string `json:"payment_link_url"`
}

func (a *app) sumopodPaymentOffer(w http.ResponseWriter, _ *http.Request, _ string) {
	respond(w, http.StatusOK, map[string]any{
		"available": a.sumopodPayment.checkoutReady() && a.origin != "",
		"amount":    sumopodAmountIDR, "currency": "IDR", "creditCents": sumopodCreditCents,
	})
}

func (a *app) startSumopodPayment(w http.ResponseWriter, r *http.Request, uid string) {
	s := a.sumopodPayment
	if !s.checkoutReady() || a.origin == "" {
		problem(w, http.StatusServiceUnavailable, "SumoPod Sandbox checkout is unavailable.")
		return
	}
	ctx := r.Context()
	quote := aiPaymentQuote{Provider: sumopodProvider, Merchant: s.project, Environment: "sandbox",
		AmountMinor: sumopodAmountIDR, Currency: "IDR"}
	order, err := a.createAIPaymentOrder(ctx, uid, quote, sumopodCreditCents)
	if err != nil {
		internal(w, err)
		return
	}
	returnURL := a.origin + "/dashboard?aiPayment=" + url.QueryEscape(order.ID)
	body, _ := json.Marshal(map[string]any{
		"order_id": order.ID, "amount": quote.AmountMinor, "currency": quote.Currency,
		"expires_in_hours": 1, "payment_method_type_code": "QRIS",
		"success_return_url": returnURL, "cancel_return_url": returnURL,
	})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://"+sumopodSandboxHost+"/api/v1/payments", bytes.NewReader(body))
	if err != nil {
		internal(w, err)
		return
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", s.apiKey)
	response, err := s.client.Do(request)
	var payment sumopodPaymentData
	upstreamStatus := 0
	rejection := ""
	if err != nil {
		rejection = "transport"
	} else {
		defer response.Body.Close()
		upstreamStatus = response.StatusCode
		switch {
		case response.StatusCode != http.StatusOK:
			rejection = "http_status"
		case json.NewDecoder(io.LimitReader(response.Body, 16<<10)).Decode(&payment) != nil:
			rejection = "response_json"
		case payment.PaymentID == "":
			rejection = "payment_id_missing"
		case payment.OrderID != order.ID:
			rejection = "order_id_mismatch"
		case payment.Amount != quote.AmountMinor:
			rejection = "amount_mismatch"
		case payment.Currency != "" && payment.Currency != quote.Currency:
			rejection = "currency_mismatch"
		case payment.Status != "pending":
			rejection = "payment_status_mismatch"
		case !validSumopodCheckout(payment.Link):
			rejection = "checkout_url_rejected"
		}
	}
	if rejection != "" {
		log.Printf("sumopod sandbox checkout rejected order_suffix=%s reason=%s upstream_status=%d",
			order.ID[len(order.ID)-8:], rejection, upstreamStatus)
		if err := a.settleAIPayment(ctx, verifiedAIPayment{OrderID: order.ID, Status: "failed", aiPaymentQuote: quote}); err != nil {
			internal(w, err)
			return
		}
		problem(w, http.StatusBadGateway, "SumoPod Sandbox could not create a verified checkout.")
		return
	}
	if _, err := a.db.Exec(ctx, "UPDATE ai_payment_orders SET provider_payment_id=$2 WHERE id=$1",
		order.ID, payment.PaymentID); err != nil {
		internal(w, err)
		return
	}
	respond(w, http.StatusCreated, map[string]string{"id": order.ID, "checkoutURL": payment.Link})
}

func (a *app) sumopodPaymentStatus(w http.ResponseWriter, r *http.Request, uid string) {
	order, err := a.readAIPaymentOrder(r.Context(), uid, r.PathValue("id"))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (order.Provider != sumopodProvider || order.Environment != "sandbox")) {
		problem(w, http.StatusNotFound, "Sandbox checkout not found.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"status": order.Status, "amount": order.AmountMinor, "currency": order.Currency,
		"creditCents": order.CreditCents, "receipt": order.Receipt,
	})
}

func (a *app) sumopodPaymentWebhook(w http.ResponseWriter, r *http.Request) {
	s := a.sumopodPayment
	if !s.webhookReady() {
		problem(w, http.StatusServiceUnavailable, "SumoPod Sandbox webhook is unavailable.")
		return
	}
	tokens := r.Header.Values("X-Webhook-Token")
	if len(tokens) != 1 || subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(s.webhookToken)) != 1 {
		problem(w, http.StatusUnauthorized, "Invalid webhook authentication.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	var event struct {
		Type string             `json:"event_type"`
		Data sumopodPaymentData `json:"data"`
	}
	if err != nil || json.Unmarshal(body, &event) != nil {
		problem(w, http.StatusBadRequest, "Invalid webhook body.")
		return
	}
	payment := event.Data
	status := ""
	switch event.Type {
	case "payment.test":
		w.WriteHeader(http.StatusNoContent)
		return
	case "payment.completed":
		if payment.Status == "completed" {
			status = "paid"
		}
	case "payment.failed", "payment.expired":
		if event.Type == "payment."+payment.Status {
			status = "failed"
		}
	}
	if status == "" || payment.OrderID == "" || payment.PaymentID == "" || payment.Amount <= 0 {
		problem(w, http.StatusUnprocessableEntity, "Invalid payment event.")
		return
	}
	currency := payment.Currency
	if currency == "" {
		// The webhook schema omits currency. The bound checkout was created only in IDR.
		currency = "IDR"
	}
	err = a.settleAIPayment(r.Context(), verifiedAIPayment{
		OrderID: payment.OrderID, Status: status, Receipt: payment.PaymentID, ProviderPaymentID: payment.PaymentID,
		aiPaymentQuote: aiPaymentQuote{Provider: sumopodProvider, Merchant: s.project, Environment: "sandbox",
			AmountMinor: payment.Amount, Currency: currency},
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errAIPaymentMismatch) {
		problem(w, http.StatusUnprocessableEntity, "Payment does not match a sandbox order.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
