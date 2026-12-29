package main

import (
	"context"
	"net/http"
	"time"
)

func (a *app) betaWaitlist(w http.ResponseWriter, r *http.Request, uid string) {
	feature := r.PathValue("feature")
	switch feature {
	case "api-services", "managed-payment", "security-advisor", "cloud-payments", "pods", "vps", "database",
		"object-storage", "domains", "email-smtp", "email-inbox", "social-api", "affiliate":
	default:
		problem(w, http.StatusNotFound, "This beta waitlist is unavailable.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 7*time.Second)
	defer cancel()
	joined := false
	if r.Method == http.MethodPost {
		if _, err := a.db.Exec(ctx, `INSERT INTO beta_waitlist (user_id, feature) VALUES ($1, $2)
			ON CONFLICT (user_id, feature) DO NOTHING`, uid, feature); err != nil {
			internal(w, err)
			return
		}
		joined = true
	} else if err := a.db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM beta_waitlist WHERE user_id=$1 AND feature=$2
	)`, uid, feature).Scan(&joined); err != nil {
		internal(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]bool{"joined": joined})
}
