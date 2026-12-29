package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type supportRequest struct {
	Subject     string `json:"subject"`
	Category    string `json:"category"`
	Service     string `json:"service"`
	Priority    string `json:"priority"`
	Description string `json:"description"`
}

type supportTicket struct {
	ID string `json:"id"`
	supportRequest
	Status     string    `json:"status"`
	StatusNote string    `json:"statusNote,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

const ticketFields = "id,subject,category,service,priority,description,status,status_note,created_at,updated_at"
const ticketsPageSize = 30

func (ticket *supportTicket) dest() []any {
	return []any{&ticket.ID, &ticket.Subject, &ticket.Category, &ticket.Service, &ticket.Priority,
		&ticket.Description, &ticket.Status, &ticket.StatusNote, &ticket.CreatedAt, &ticket.UpdatedAt}
}

func validTicketStatus(status string) bool {
	return status == "open" || status == "in_progress" || status == "resolved"
}

func validTicketText(value string, limit int) bool {
	return value != "" && utf8.RuneCountInString(value) <= limit && !strings.ContainsRune(value, 0)
}

var errTicketConflict = errors.New("ticket request key reused")
var errTicketQuota = errors.New("ticket daily limit reached")

func (a *app) createSupportTicket(w http.ResponseWriter, r *http.Request, uid string) {
	var input supportRequest
	if !readJSON(w, r, &input, "subject", "category", "service", "priority", "description") {
		return
	}
	input.Subject = strings.TrimSpace(input.Subject)
	input.Description = strings.TrimSpace(input.Description)
	if !validTicketText(input.Subject, 120) || !validTicketText(input.Description, 3000) ||
		!slices.Contains([]string{"technical", "billing", "feature", "other"}, input.Category) ||
		!slices.Contains([]string{"account", "ai", "apps", "billing", "other"}, input.Service) ||
		!slices.Contains([]string{"low", "normal", "urgent"}, input.Priority) {
		problem(w, 400, "Check the subject, category, service, priority, and description.")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !validIdempotencyHeader(key) {
		problem(w, 400, "A valid Idempotency-Key is required.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 7*time.Second)
	defer cancel()
	var ticket supportTicket
	status := http.StatusCreated
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var owner string
		if err := tx.QueryRow(ctx, "SELECT id FROM users WHERE id=$1 FOR UPDATE", uid).Scan(&owner); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, "SELECT "+ticketFields+" FROM support_tickets WHERE user_id=$1 AND request_key=$2", uid, key).Scan(ticket.dest()...)
		if err == nil {
			if ticket.supportRequest != input {
				return errTicketConflict
			}
			status = http.StatusOK
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var recent int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM support_tickets WHERE user_id=$1 AND created_at >= now()-interval '1 day'`, uid).Scan(&recent); err != nil {
			return err
		}
		if recent >= 20 {
			return errTicketQuota
		}
		return tx.QueryRow(ctx, `INSERT INTO support_tickets(id,user_id,request_key,subject,category,service,priority,description)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+ticketFields,
			id(), uid, key, input.Subject, input.Category, input.Service, input.Priority, input.Description).Scan(ticket.dest()...)
	})
	switch {
	case errors.Is(err, errTicketConflict):
		problem(w, 409, "The same ticket request was already used with different details.", "TICKET_KEY_CONFLICT")
	case errors.Is(err, errTicketQuota):
		problem(w, 429, "You have reached the daily support ticket limit.")
	case err != nil:
		internal(w, err)
	default:
		respond(w, status, map[string]any{"ticket": ticket})
	}
}

func (a *app) listSupportTickets(w http.ResponseWriter, r *http.Request, uid string) {
	query := r.URL.Query()
	status, search := query.Get("status"), strings.TrimSpace(query.Get("q"))
	page := 1
	if rawPage := query.Get("page"); rawPage != "" {
		var err error
		page, err = strconv.Atoi(rawPage)
		if err != nil || page < 1 || page > 1000 {
			problem(w, 400, "Invalid ticket page.")
			return
		}
	}
	if status != "" && !validTicketStatus(status) || search != "" && !validTicketText(search, 120) {
		problem(w, 400, "Invalid ticket filter.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	rows, err := a.db.Query(ctx, "SELECT "+ticketFields+` FROM support_tickets
		WHERE user_id=$1 AND ($2='' OR status=$2) AND ($3='' OR strpos(lower(subject),lower($3))>0 OR strpos(id,$3)=1)
		ORDER BY created_at DESC,id DESC LIMIT $4 OFFSET $5`,
		uid, status, search, ticketsPageSize+1, (page-1)*ticketsPageSize)
	if err != nil {
		internal(w, err)
		return
	}
	tickets := make([]supportTicket, 0, ticketsPageSize+1)
	tickets, err = pgx.AppendRows(tickets, rows, func(row pgx.CollectableRow) (supportTicket, error) {
		var ticket supportTicket
		err := row.Scan(ticket.dest()...)
		return ticket, err
	})
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 200, map[string]any{"tickets": tickets[:min(len(tickets), ticketsPageSize)], "hasMore": len(tickets) > ticketsPageSize && page < 1000})
}

func (a *app) getSupportTicket(w http.ResponseWriter, r *http.Request, uid string) {
	var ticket supportTicket
	err := a.db.QueryRow(r.Context(), "SELECT "+ticketFields+" FROM support_tickets WHERE user_id=$1 AND id=$2", uid, r.PathValue("id")).Scan(ticket.dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, 404, "Support ticket not found.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	respond(w, 200, map[string]any{"ticket": ticket})
}

func updateSupportTicket(ctx context.Context, db *pgxpool.Pool, ticketID, status, note string) error {
	if !validTicketStatus(status) || note != "" && !validTicketText(note, 1000) {
		return errors.New("invalid ticket status or note")
	}
	result, err := db.Exec(ctx, `UPDATE support_tickets SET status=$2,status_note=$3,updated_at=now()
		WHERE id=$1 AND (status<>'resolved' OR status=$2)`, ticketID, status, note)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.New("ticket not found or already resolved")
	}
	return nil
}

func runSupportCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: support-tickets list | show ID | status ID open|in_progress|resolved [NOTE]")
	}
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer db.Close()
	if args[0] == "list" && len(args) == 1 {
		rows, err := db.Query(ctx, `SELECT id,status,priority,subject FROM support_tickets
			WHERE status<>'resolved' ORDER BY created_at DESC,id DESC LIMIT 100`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, status, priority, subject string
			if err := rows.Scan(&id, &status, &priority, &subject); err != nil {
				return err
			}
			fmt.Printf("%s\t%s\t%s\t%q\n", id, status, priority, subject)
		}
		return rows.Err()
	}
	if args[0] == "show" && len(args) == 2 {
		var ticket supportTicket
		if err := db.QueryRow(ctx, "SELECT "+ticketFields+" FROM support_tickets WHERE id=$1", args[1]).Scan(ticket.dest()...); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(ticket)
	}
	if args[0] == "status" && (len(args) == 3 || len(args) == 4) {
		note := ""
		if len(args) == 4 {
			note = strings.TrimSpace(args[3])
		}
		if err := updateSupportTicket(ctx, db, args[1], args[2], note); err != nil {
			return err
		}
		fmt.Println("Support ticket updated.")
		return nil
	}
	return errors.New("usage: support-tickets list | show ID | status ID open|in_progress|resolved [NOTE]")
}
