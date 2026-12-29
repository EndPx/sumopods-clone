package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

type deployment struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	PreviewURL  string    `json:"previewUrl"`
	CreatedAt   time.Time `json:"createdAt"`
	Error       string    `json:"error,omitempty"`
	Image       string    `json:"image,omitempty"`
	Port        int       `json:"port,omitempty"`
	Template    string    `json:"template,omitempty"`
	WorkloadKey string    `json:"-"`
}

const deploymentFields = "id,name,status,'/api/deployments/' || id || '/preview',created_at,error,image,COALESCE(http_port,0),template,COALESCE(workload_key,'')"

func (d *deployment) dest() []any {
	return []any{&d.ID, &d.Name, &d.Status, &d.PreviewURL, &d.CreatedAt, &d.Error, &d.Image, &d.Port, &d.Template, &d.WorkloadKey}
}

func (a *app) deployments(w http.ResponseWriter, r *http.Request, uid string) {
	if a.runtime != nil {
		a.runtime.lifecycle.Lock()
		defer a.runtime.lifecycle.Unlock()
	}
	rows, err := a.db.Query(r.Context(), "SELECT "+deploymentFields+" FROM deployments WHERE user_id=$1 ORDER BY created_at DESC,id", uid)
	if err != nil {
		internal(w, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[deployment])
	if err != nil {
		internal(w, err)
		return
	}
	if a.runtime != nil && len(items) > 0 {
		running, err := a.runtime.running(r.Context())
		if err != nil {
			runtimeUnavailable(w)
			return
		}
		for i := range items {
			item := &items[i]
			if item.Template == "" && item.WorkloadKey == "" && item.Status == "running" && !running[containerName(item.ID)] {
				item.Status = "failed"
				item.Error = "Field Notes container is no longer running."
				if _, err := a.db.Exec(r.Context(), "UPDATE deployments SET status=$1,error=$2 WHERE id=$3 AND user_id=$4", item.Status, item.Error, item.ID, uid); err != nil {
					internal(w, err)
					return
				}
			}
		}
	}
	a.reconcileWorkloads(r.Context(), uid, items)
	a.reconcileHermes(r.Context(), uid, items)
	if items == nil {
		items = []deployment{}
	}
	respond(w, 200, map[string]any{"deployments": items})
}

func runtimeUnavailable(w http.ResponseWriter) {
	problem(w, 503, "Deployment runtime is unavailable in this local setup.", "RUNTIME_UNAVAILABLE")
}

func (a *app) deploy(w http.ResponseWriter, r *http.Request, uid string) {
	var input struct{ Template string }
	if !readJSON(w, r, &input, "template") {
		return
	}
	if input.Template == "hermes" {
		a.deployHermes(w, r, uid)
		return
	}
	if input.Template != "field-notes" {
		problem(w, 400, "Unknown deployment template.")
		return
	}
	if a.runtime == nil {
		runtimeUnavailable(w)
		return
	}
	a.runtime.lifecycle.Lock()
	defer a.runtime.lifecycle.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 18*time.Second)
	defer cancel()
	running, err := a.runtime.running(ctx)
	if err != nil {
		runtimeUnavailable(w)
		return
	}
	if len(running) >= 4 {
		problem(w, 409, "Local capacity reached. Stop a deployment and retry.")
		return
	}
	var active bool
	err = a.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM deployments WHERE user_id=$1 AND status='running' AND 'dockbench-field-notes-' || id = ANY($2))", uid, runningNames(running)).Scan(&active)
	if err != nil {
		internal(w, err)
		return
	}
	if active {
		problem(w, 409, "Stop the current Field Notes deployment first.")
		return
	}
	deploymentID := id()
	name := containerName(deploymentID)
	keep := false
	defer func() {
		if !keep {
			if _, err := a.runtime.command(context.Background(), "rm", "--force", name); err != nil {
				log.Printf("Field Notes cleanup for %s: %v", name, err)
			}
		}
	}()
	if err := a.runtime.start(ctx, name); err != nil {
		log.Printf("Field Notes start: %v", err)
		problem(w, 503, "Field Notes did not become ready.", "RUNTIME_UNAVAILABLE")
		return
	}
	var d deployment
	err = a.db.QueryRow(ctx, "INSERT INTO deployments (id,user_id,name,status) VALUES ($1,$2,'Field Notes','running') RETURNING "+deploymentFields, deploymentID, uid).
		Scan(d.dest()...)
	if err != nil {
		internal(w, err)
		return
	}
	keep = true
	respond(w, 201, d)
}

func runningNames(running map[string]bool) []string {
	names := make([]string, 0, len(running))
	for name := range running {
		names = append(names, name)
	}
	return names
}

func (a *app) ownedDeployment(w http.ResponseWriter, r *http.Request, uid string) (deployment, bool) {
	var d deployment
	err := a.db.QueryRow(r.Context(), "SELECT "+deploymentFields+" FROM deployments WHERE id=$1 AND user_id=$2", r.PathValue("id"), uid).
		Scan(d.dest()...)
	if errors.Is(err, pgx.ErrNoRows) {
		problem(w, 404, "Deployment not found.")
		return d, false
	}
	if err != nil {
		internal(w, err)
		return d, false
	}
	return d, true
}

func (a *app) stop(w http.ResponseWriter, r *http.Request, uid string) {
	if a.runtime != nil {
		a.runtime.lifecycle.Lock()
		defer a.runtime.lifecycle.Unlock()
	}
	d, ok := a.ownedDeployment(w, r, uid)
	if !ok {
		return
	}
	if d.Status == "stopped" {
		respond(w, 200, d)
		return
	}
	if d.Template == "hermes" {
		a.stopHermes(w, r, uid, d)
		return
	}
	if d.WorkloadKey != "" {
		if a.workloads == nil {
			runtimeUnavailable(w)
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Second)
		defer cancel()
		status, ok := a.workloads.request(ctx, http.MethodDelete, d.WorkloadKey, workloadInput{})
		if !ok || status != "stopped" {
			runtimeUnavailable(w)
			return
		}
		a.recordWorkload(ctx, &d, uid, status)
		if d.Status != "stopped" {
			runtimeUnavailable(w)
			return
		}
		respond(w, 200, d)
		return
	}
	if a.runtime == nil {
		runtimeUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 18*time.Second)
	defer cancel()
	name := containerName(d.ID)
	if _, err := a.runtime.command(ctx, "rm", "--force", name); err != nil {
		running, inspectErr := a.runtime.running(ctx)
		if inspectErr != nil || running[name] {
			runtimeUnavailable(w)
			return
		}
	}
	if _, err := a.db.Exec(ctx, "UPDATE deployments SET status='stopped',error='' WHERE id=$1 AND user_id=$2", d.ID, uid); err != nil {
		internal(w, err)
		return
	}
	d.Status, d.Error = "stopped", ""
	respond(w, 200, d)
}

func (a *app) preview(w http.ResponseWriter, r *http.Request, uid string) {
	d, ok := a.ownedDeployment(w, r, uid)
	if !ok {
		return
	}
	if d.Template == "hermes" {
		a.accessHermes(w, r, uid, d)
		return
	}
	if d.WorkloadKey != "" {
		if a.workloads == nil {
			runtimeUnavailable(w)
			return
		}
		if d.Status != "running" {
			problem(w, 409, "Deployment is not running.")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, a.workloads.previewURL(d.WorkloadKey), http.StatusSeeOther)
		return
	}
	if a.runtime == nil {
		runtimeUnavailable(w)
		return
	}
	if d.Status != "running" {
		problem(w, 409, "Field Notes deployment is not running.")
		return
	}
	page, err := a.runtime.preview(r.Context(), containerName(d.ID))
	if err != nil {
		runtimeUnavailable(w)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	_, _ = w.Write(page)
}
