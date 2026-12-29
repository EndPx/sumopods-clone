package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
)

const canonicalCloneOrigin = "https://sumopod-clone.endpx.workers.dev"
const reviewGrantHeader = "X-SumoPod-Review-Grant"
const cloneOwnerTopupLimit = 50

type cloneAccess struct {
	owner      string
	inviteHash []byte
}

func (a *app) configureCloneAccess(ctx context.Context) error {
	if a.origin != canonicalCloneOrigin {
		return nil
	}
	hash, err := hex.DecodeString(os.Getenv("SUMOPOD_CLONE_REVIEW_INVITE_SHA256"))
	if err != nil || len(hash) != sha256.Size {
		return errors.New("clone reviewer invitation hash is required")
	}
	c := &cloneAccess{inviteHash: hash}
	if file := os.Getenv("SUMOPOD_CLONE_OWNER_ID_FILE"); file != "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return errors.New("could not read clone owner identity file")
		}
		c.owner = strings.TrimSpace(string(raw))
		var linked bool
		if !hermesID.MatchString(c.owner) || a.db.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM users WHERE id=$1 AND google_subject IS NOT NULL)", c.owner).Scan(&linked) != nil || !linked {
			return errors.New("clone owner must be a verified Google-linked account")
		}
	}
	a.cloneAccess = c
	return nil
}

func (a *app) pilotAllowed(r *http.Request, uid string) bool {
	if a.cloneAccess == nil {
		return true
	}
	if uid == "" {
		return false
	}
	if uid == a.cloneAccess.owner {
		return true
	}
	token := r.Header.Get(reviewGrantHeader)
	if len(token) != 64 {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(digest[:], a.cloneAccess.inviteHash) == 1
}

func (a *app) isCloneOwner(uid string) bool {
	return a.cloneAccess != nil && uid != "" && uid == a.cloneAccess.owner
}

func (a *app) authorizePilot(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return a.authorize(func(w http.ResponseWriter, r *http.Request, uid string) {
		if !a.pilotAllowed(r, uid) {
			problem(w, http.StatusForbidden, "This live feature is available to approved pilot accounts.")
			return
		}
		next(w, r, uid)
	})
}
