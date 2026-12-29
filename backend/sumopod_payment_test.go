package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type paymentTransport func(*http.Request) (*http.Response, error)

func (f paymentTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSumopodSandboxWithoutCredentials(t *testing.T) {
	a := &app{}
	w := httptest.NewRecorder()
	a.startSumopodPayment(w, httptest.NewRequest("POST", "/api/ai/sandbox-payments", nil), "fixture")
	if w.Code != 503 {
		t.Fatalf("checkout status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	a.sumopodPaymentWebhook(w, httptest.NewRequest("POST", sumopodWebhookPath, nil))
	if w.Code != 503 {
		t.Fatalf("webhook status = %d", w.Code)
	}
	for _, target := range []string{"https://pay.sumopod.com.evil.example/pay/a", "https://pay.sumopod.com/pay/%2e%2e",
		"https://pay.sumopod.com/pay/a/../../live", "https://pay.evil.example/pay/a", "http://pay.sumopod.com/pay/a",
		"https://pay-sandbox.sumopod.com.evil.example/pay/a", "https://pay-sandbox.sumopod.com:8443/pay/a",
		"https://pay-sandbox.sumopod.com@evil.example/pay/a"} {
		if validSumopodCheckout(target) {
			t.Fatalf("accepted unsafe link %q", target)
		}
	}
}

func TestSumopodSandboxPaymentIntegration(t *testing.T) {
	dsn := os.Getenv("CLONE_PAYMENT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set CLONE_PAYMENT_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	uid := id()
	if _, err := db.Exec(ctx, "INSERT INTO users(id,email,google_subject,balance,balance_subcredits) VALUES ($1,$1 || '@example.test',$1,40,123)", uid); err != nil {
		t.Fatal(err)
	}
	const origin = "https://sumopod-clone.endpx.workers.dev"
	const token = "whtok_fixture"
	const apiKey = "fixture"
	s := &sumopodSandbox{apiKey: apiKey, webhookToken: token, project: "clone-fixture"}
	a := &app{db: db, origin: origin, sumopodPayment: s}
	mode := "down"
	paymentID := id()
	s.client = &http.Client{Transport: paymentTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != "https://api-pay-sandbox.sumopod.com/api/v1/payments" ||
			r.Header.Get("X-Api-Key") != apiKey || r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("wrong sandbox endpoint or authentication")
		}
		var body struct {
			OrderID  string `json:"order_id"`
			Amount   int    `json:"amount"`
			Currency string `json:"currency"`
			Success  string `json:"success_return_url"`
			Cancel   string `json:"cancel_return_url"`
			Expiry   int    `json:"expires_in_hours"`
			Method   string `json:"payment_method_type_code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Amount != 50000 || body.Currency != "IDR" ||
			body.Expiry != 1 || body.Method != "QRIS" ||
			body.Success != origin+"/dashboard?aiPayment="+body.OrderID || body.Cancel != body.Success {
			t.Fatalf("wrong server quote or return binding: %+v %v", body, err)
		}
		if mode == "down" {
			return nil, errors.New("fixture provider down")
		}
		link := "https://pay-sandbox.sumopod.com/pay/fixture"
		if mode == "unsafe" {
			link = "https://example.test/pay/fixture"
		}
		response := fmt.Sprintf(`{"payment_id":%q,"order_id":%q,"amount":50000,"status":"pending","payment_link_url":%q}`,
			paymentID, body.OrderID, link)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	start := func(want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		a.startSumopodPayment(w, httptest.NewRequest("POST", origin+"/api/ai/sandbox-payments", nil), uid)
		if w.Code != want {
			t.Fatalf("create status %d, want %d: %s", w.Code, want, w.Body.String())
		}
		var response map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response["id"]
	}
	start(502)
	mode = "unsafe"
	start(502)
	mode = "ready"
	orderID := start(201)
	callback := func(event, status, key, pID, reference, currency string, amount int, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"event_type":%q,"data":{"status":%q,"payment_id":%q,"order_id":%q,"currency":%q,"amount":%d}}`,
			event, status, pID, reference, currency, amount)
		r := httptest.NewRequest(http.MethodPost, origin+sumopodWebhookPath, strings.NewReader(body))
		r.Header.Set("X-Webhook-Token", key)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s status %d, want %d: %s", event, w.Code, want, w.Body.String())
		}
	}
	assertBalance := func(wantBalance, wantCount int) {
		t.Helper()
		var balance, count, fraction int
		err := db.QueryRow(ctx, `SELECT balance,balance_subcredits,
			(SELECT count(*) FROM ledger WHERE user_id=$1 AND kind='ai_payment_sandbox')
			FROM users WHERE id=$1`, uid).Scan(&balance, &fraction, &count)
		if err != nil || balance != wantBalance || fraction != 123 || count != wantCount {
			t.Fatalf("balance=%d fraction=%d count=%d err=%v", balance, fraction, count, err)
		}
	}
	callback("payment.completed", "completed", "bad", paymentID, orderID, "", 50000, 401)
	callback("payment.test", "completed", token, paymentID, orderID, "", 50000, 204)
	callback("payment.completed", "pending", token, paymentID, orderID, "", 50000, 422)
	callback("payment.completed", "completed", token, id(), orderID, "", 50000, 422)
	callback("payment.completed", "completed", token, paymentID, id(), "", 50000, 422)
	callback("payment.completed", "completed", token, paymentID, orderID, "USD", 50000, 422)
	callback("payment.completed", "completed", token, paymentID, orderID, "", 100, 422)
	assertBalance(40, 0)
	completedID := paymentID
	for _, status := range []string{"failed", "expired"} {
		paymentID = id()
		terminal := start(201)
		callback("payment."+status, status, token, paymentID, terminal, "", 50000, 204)
		stored, err := a.readAIPaymentOrder(ctx, uid, terminal)
		if err != nil || stored.Status != "failed" || stored.Receipt != "" {
			t.Fatalf("terminal order did not remain uncredited: %+v %v", stored, err)
		}
	}
	assertBalance(40, 0)
	callback("payment.completed", "completed", token, completedID, orderID, "", 50000, 204)
	callback("payment.completed", "completed", token, completedID, orderID, "", 50000, 204)
	assertBalance(340, 1)
	stored, err := a.readAIPaymentOrder(ctx, uid, orderID)
	if err != nil || stored.Receipt != completedID || stored.Status != "paid" {
		t.Fatalf("wrong settled order: %+v %v", stored, err)
	}
}
