package main

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type aiPaymentQuote struct {
	Provider, Merchant, Environment string
	AmountMinor                     int64
	Currency                        string
}

type aiPaymentOrder struct {
	ID, UserID, Status, Receipt string
	ProviderPaymentID           string
	aiPaymentQuote
	CreditCents int
}

// An adapter must authenticate the notification and match it to trusted
// payment data before constructing this value.
type verifiedAIPayment struct {
	OrderID, Status, Receipt string
	ProviderPaymentID        string
	aiPaymentQuote
}

var errAIPaymentMismatch = errors.New("verified payment does not match the order")

func (a *app) createAIPaymentOrder(ctx context.Context, uid string, quote aiPaymentQuote, creditCents int) (aiPaymentOrder, error) {
	order := aiPaymentOrder{ID: id(), UserID: uid, Status: "pending", aiPaymentQuote: quote, CreditCents: creditCents}
	_, err := a.db.Exec(ctx, `INSERT INTO ai_payment_orders
		(id,user_id,provider,merchant,environment,amount_minor,currency,credit_cents)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		order.ID, uid, quote.Provider, quote.Merchant, quote.Environment, quote.AmountMinor, quote.Currency, creditCents)
	return order, err
}

const aiPaymentOrderFields = `id,user_id,provider,merchant,environment,amount_minor,currency,
	credit_cents,status,COALESCE(receipt,''),COALESCE(provider_payment_id,'')`

func scanAIPaymentOrder(row pgx.Row) (aiPaymentOrder, error) {
	var order aiPaymentOrder
	err := row.Scan(&order.ID, &order.UserID, &order.Provider, &order.Merchant, &order.Environment,
		&order.AmountMinor, &order.Currency, &order.CreditCents, &order.Status, &order.Receipt, &order.ProviderPaymentID)
	return order, err
}

func (a *app) readAIPaymentOrder(ctx context.Context, uid, orderID string) (aiPaymentOrder, error) {
	return scanAIPaymentOrder(a.db.QueryRow(ctx, "SELECT "+aiPaymentOrderFields+
		" FROM ai_payment_orders WHERE id=$1 AND user_id=$2", orderID, uid))
}

func (a *app) settleAIPayment(ctx context.Context, payment verifiedAIPayment) error {
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		order, err := scanAIPaymentOrder(tx.QueryRow(ctx, "SELECT "+aiPaymentOrderFields+
			" FROM ai_payment_orders WHERE id=$1 FOR UPDATE", payment.OrderID))
		if err != nil {
			return err
		}
		if order.aiPaymentQuote != payment.aiPaymentQuote || order.ProviderPaymentID != payment.ProviderPaymentID {
			return errAIPaymentMismatch
		}
		switch payment.Status {
		case "pending":
			return nil
		case "failed":
			_, err := tx.Exec(ctx, "UPDATE ai_payment_orders SET status='failed' WHERE id=$1 AND status='pending'", order.ID)
			return err
		case "paid":
			if payment.Receipt == "" || (order.Status == "paid" && order.Receipt != payment.Receipt) {
				return errAIPaymentMismatch
			}
		default:
			return errAIPaymentMismatch
		}
		if order.Status == "paid" {
			return nil
		}
		_, err = tx.Exec(ctx, "UPDATE ai_payment_orders SET status='paid',receipt=$2,paid_at=now() WHERE id=$1",
			order.ID, payment.Receipt)
		if err != nil {
			return err
		}
		kind := "ai_payment"
		if order.Environment == "sandbox" {
			kind = "ai_payment_sandbox"
		}
		if err := record(ctx, tx, order.UserID, kind, order.ID, order.CreditCents); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE users SET balance=balance+$2 WHERE id=$1", order.UserID, order.CreditCents)
		return err
	})
}
