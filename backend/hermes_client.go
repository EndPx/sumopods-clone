package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/net/publicsuffix"
)

type hermesClient struct {
	control, preview, token, gateway, owner string
}

type hermesResult struct {
	Status string
	Ticket string
}

func validHermesOrigin(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Hostname() != "" && value == "https://"+u.Host
}

func configureHermes(reviewer string) (*hermesClient, error) {
	control := os.Getenv("SUMOPOD_HERMES_CONTROL")
	if control == "" {
		return nil, nil
	}
	c := &hermesClient{control: control, preview: os.Getenv("SUMOPOD_HERMES_PREVIEW"), token: os.Getenv("SUMOPOD_HERMES_CONTROL_TOKEN"), gateway: os.Getenv("SUMOPOD_HERMES_GATEWAY_TOKEN"), owner: os.Getenv("SUMOPOD_HERMES_OWNER_ID")}
	if !validHermesOrigin(reviewer) || !validHermesOrigin(c.control) || !validHermesOrigin(c.preview) || c.control == c.preview ||
		len(c.token) < 32 || len(c.gateway) < 16 || !hermesID.MatchString(c.owner) {
		return nil, errors.New("Hermes requires HTTPS reviewer, dedicated control and preview origins, tokens and one owner ID")
	}
	mainURL, _ := url.Parse(reviewer)
	previewURL, _ := url.Parse(c.preview)
	mainSite, err := publicsuffix.EffectiveTLDPlusOne(mainURL.Hostname())
	if err != nil {
		return nil, err
	}
	previewSite, err := publicsuffix.EffectiveTLDPlusOne(previewURL.Hostname())
	if err != nil || mainSite == previewSite {
		return nil, errors.New("Hermes dashboard requires a separate site")
	}
	return c, nil
}

func (a *app) hermesAllowed(uid string) bool {
	return a.hermes != nil && (uid == a.hermes.owner || a.isCloneOwner(uid))
}

func (c *hermesClient) request(ctx context.Context, method, key string) (hermesResult, bool) {
	var result hermesResult
	path := "/deployments/" + key
	timeout := 7 * time.Second
	if method == http.MethodPost {
		path += "/access"
	}
	if method == http.MethodPut {
		timeout = 48 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.control+path, nil)
	if err != nil {
		return result, false
	}
	req.Header.Set("Authorization", "Bearer "+c.gateway)
	req.Header.Set("X-SumoPod-Hermes-Token", c.token)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return result, false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 512)).Decode(&result) != nil {
		return result, false
	}
	switch result.Status {
	case "running", "starting", "failed", "stopped":
		return result, true
	default:
		return result, false
	}
}

func (a *app) deployHermes(w http.ResponseWriter, r *http.Request, uid string) {
	if !a.hermesAllowed(uid) {
		problem(w, 403, "Hermes is available to the approved QA account.")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 55*time.Second)
	defer cancel()
	var d deployment
	err := a.db.QueryRow(ctx, "INSERT INTO deployments (id,user_id,name,status,template) VALUES ($1,$2,'Hermes','starting','hermes') ON CONFLICT DO NOTHING RETURNING "+deploymentFields, id(), uid).Scan(d.dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, 409, "The Hermes QA slot is in use.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	result, ok := a.hermes.request(ctx, http.MethodPut, d.ID)
	if ok {
		a.recordHermes(ctx, &d, uid, result.Status)
	}
	respond(w, 201, d)
}

func (a *app) recordHermes(ctx context.Context, d *deployment, uid, status string) {
	message := ""
	if status == "failed" {
		message = "The Hermes dashboard is no longer ready. Deploy again after stopping any previous instance."
	}
	tag, err := a.db.Exec(ctx, "UPDATE deployments SET status=$1,error=$2 WHERE id=$3 AND user_id=$4 AND status=$5", status, message, d.ID, uid, d.Status)
	if err == nil && tag.RowsAffected() == 1 {
		d.Status, d.Error = status, message
	}
}

func (a *app) reconcileHermes(ctx context.Context, uid string, items []deployment) {
	for i := range items {
		d := &items[i]
		if d.Template != "hermes" || (d.Status != "running" && d.Status != "starting") {
			continue
		}
		// A concurrent list request can see the record before Deploy reaches the worker.
		if d.Status == "starting" && time.Since(d.CreatedAt) < 55*time.Second {
			continue
		}
		if !a.hermesAllowed(uid) {
			d.Status = "unavailable"
			continue
		}
		result, ok := a.hermes.request(ctx, http.MethodGet, d.ID)
		if !ok {
			d.Status, d.Error = "unavailable", "The Hermes QA machine may be paused. Resume it in InstaBox and refresh."
			continue
		}
		if d.Status != result.Status {
			a.recordHermes(ctx, d, uid, result.Status)
		}
	}
}

func (a *app) stopHermes(w http.ResponseWriter, r *http.Request, uid string, d deployment) {
	if !a.hermesAllowed(uid) {
		problem(w, 403, "Hermes is available to the approved QA account.")
		return
	}
	if d.Status == "starting" && time.Since(d.CreatedAt) < 55*time.Second {
		problem(w, 409, "Wait for Hermes deployment to finish.")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Second)
	defer cancel()
	result, ok := a.hermes.request(ctx, http.MethodDelete, d.ID)
	if !ok || result.Status != "stopped" {
		runtimeUnavailable(w)
		return
	}
	a.recordHermes(ctx, &d, uid, "stopped")
	if d.Status != "stopped" {
		runtimeUnavailable(w)
		return
	}
	respond(w, 200, d)
}

func (a *app) accessHermes(w http.ResponseWriter, r *http.Request, uid string, d deployment) {
	if !a.hermesAllowed(uid) {
		problem(w, 403, "Hermes is available to the approved QA account.")
		return
	}
	if d.Status != "running" {
		problem(w, 409, "Hermes dashboard is not running.")
		return
	}
	result, ok := a.hermes.request(r.Context(), http.MethodPost, d.ID)
	if !ok || result.Status != "running" || !hermesID.MatchString(result.Ticket) {
		runtimeUnavailable(w)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, a.hermes.preview+"/connect#"+result.Ticket, http.StatusSeeOther)
}
