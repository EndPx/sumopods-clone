package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAIPaymentSettlement(t *testing.T) {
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
	a := &app{db: db}
	uid, other := id(), id()
	if _, err := db.Exec(ctx, `INSERT INTO users(id,email,google_subject,balance,balance_subcredits)
		VALUES ($1,$1 || '@example.test',$1,40,123),($2,$2 || '@example.test',$2,0,0)`, uid, other); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `INSERT INTO ledger(id,user_id,kind,reference_id,delta)
		VALUES ($1,$2,'topup',$1,10)`, id(), uid); err != nil {
		t.Fatal(err)
	}
	quote := aiPaymentQuote{Provider: "fixture", Merchant: "fixture-clone",
		Environment: "sandbox", Currency: "IDR", AmountMinor: 2000}
	order, err := a.createAIPaymentOrder(ctx, uid, quote, 12)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.readAIPaymentOrder(ctx, other, order.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("cross-account read: %v", err)
	}
	assertState := func(orderID, status string, balance int64, entries int) {
		t.Helper()
		stored, err := a.readAIPaymentOrder(ctx, uid, orderID)
		if err != nil || stored.Status != status {
			t.Fatalf("order status = %s, err = %v, want %s", stored.Status, err, status)
		}
		var whole, fraction int64
		var count, live, legacy int
		err = db.QueryRow(ctx, `SELECT u.balance,u.balance_subcredits,
			count(*) FILTER (WHERE l.kind='ai_payment_sandbox'),
			count(*) FILTER (WHERE l.kind='ai_payment'),
			count(*) FILTER (WHERE l.kind='topup')
			FROM users u LEFT JOIN ledger l ON l.user_id=u.id WHERE u.id=$1 GROUP BY u.id`, uid).
			Scan(&whole, &fraction, &count, &live, &legacy)
		if err != nil || whole != balance || fraction != 123 || count != entries || live != 0 || legacy != 1 {
			t.Fatalf("balance=%d/%d sandbox=%d live=%d legacy=%d err=%v", whole, fraction, count, live, legacy, err)
		}
	}
	payment := verifiedAIPayment{OrderID: order.ID, aiPaymentQuote: quote, Status: "pending"}
	if err := a.settleAIPayment(ctx, payment); err != nil {
		t.Fatal(err)
	}
	assertState(order.ID, "pending", 40, 0)
	payment.Status = "failed"
	if err := a.settleAIPayment(ctx, payment); err != nil {
		t.Fatal(err)
	}
	assertState(order.ID, "failed", 40, 0)

	payment.Status, payment.Receipt = "paid", id()
	mismatches := []aiPaymentQuote{quote, quote, quote, quote, quote}
	mismatches[0].AmountMinor++
	mismatches[1].Currency = "USD"
	mismatches[2].Merchant = "other"
	mismatches[3].Environment = "live"
	mismatches[4].Provider = "other"
	for _, mismatch := range mismatches {
		wrong := payment
		wrong.aiPaymentQuote = mismatch
		if err := a.settleAIPayment(ctx, wrong); !errors.Is(err, errAIPaymentMismatch) {
			t.Fatalf("mismatched callback: %v", err)
		}
	}
	assertState(order.ID, "failed", 40, 0)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := a.settleAIPayment(ctx, payment); err != nil {
				t.Errorf("concurrent callback: %v", err)
			}
		})
	}
	wg.Wait()
	if err := a.settleAIPayment(ctx, payment); err != nil {
		t.Fatal(err)
	}
	assertState(order.ID, "paid", 52, 1)

	next, err := a.createAIPaymentOrder(ctx, uid, quote, 12)
	if err != nil {
		t.Fatal(err)
	}
	payment.OrderID = next.ID
	if err := a.settleAIPayment(ctx, payment); err == nil {
		t.Fatal("receipt replay settled a second order")
	}
	assertState(next.ID, "pending", 52, 1)
	payment.Receipt = id()
	if err := a.settleAIPayment(ctx, payment); err != nil {
		t.Fatal(err)
	}
	assertState(next.ID, "paid", 64, 2)
}
