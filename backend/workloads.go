package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/net/publicsuffix"
)

const workloadProvisionTimeout = 115 * time.Second

var errImageQuota = errors.New("image deployment capacity reached")

type workloadInput struct {
	Image string `json:"image"`
	Port  int    `json:"port"`
}

func (i workloadInput) valid() bool {
	return len(i.Image) <= 255 && i.Port >= 1 && i.Port <= 65535 &&
		(publicImagePattern.MatchString(i.Image) || pinnedImagePattern.MatchString(i.Image))
}

func loadImageAccounts(value, file string) (map[string]bool, error) {
	accounts := make(map[string]bool)
	add := func(text string) error {
		for _, field := range strings.FieldsFunc(text, func(r rune) bool {
			return r == ',' || r == ';' || unicode.IsSpace(r)
		}) {
			if !imageAccountPattern.MatchString(field) {
				return errors.New("invalid image account ID in allowlist")
			}
			accounts[field] = true
		}
		return nil
	}
	if err := add(value); err != nil {
		return nil, err
	}
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(data), "\n") {
			if index := strings.Index(line, "#"); index >= 0 {
				line = line[:index]
			}
			if err := add(line); err != nil {
				return nil, err
			}
		}
	}
	return accounts, nil
}

type workloadClient struct {
	control, preview, token, gatewayToken, pinnedImage string
}

func loopbackHostname(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func newWorkloadClient(control, preview, token, gatewayToken, appOrigin, pinnedImage string, public bool) (*workloadClient, error) {
	if public {
		pinnedImage = ""
	} else if !pinnedImagePattern.MatchString(pinnedImage) {
		return nil, errors.New("workload image must be a pinned sha256 image ID")
	}
	for _, origin := range []string{control, preview} {
		u, err := url.Parse(origin)
		if err != nil || u.Hostname() == "" || origin != u.Scheme+"://"+u.Host {
			return nil, errors.New("workload endpoints must be canonical origins")
		}
		if u.Scheme == "https" {
			continue
		}
		if u.Scheme == "http" && appOrigin == "" && loopbackHostname(u.Hostname()) {
			continue
		}
		return nil, errors.New("workload endpoints must use HTTPS")
	}
	p, _ := url.Parse(preview)
	c, _ := url.Parse(control)
	a, _ := url.Parse(appOrigin)
	if strings.EqualFold(p.Hostname(), c.Hostname()) || strings.EqualFold(p.Hostname(), a.Hostname()) {
		return nil, errors.New("preview must use a separate hostname from the website and control endpoint")
	}
	if appOrigin != "" {
		previewSite, pErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(p.Hostname()))
		appSite, aErr := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(a.Hostname()))
		if pErr != nil || aErr != nil || previewSite == appSite {
			return nil, errors.New("preview must live on a separate registrable domain from the website")
		}
	}
	if len(token) < 32 {
		return nil, errors.New("workload control requires a dedicated worker token")
	}
	if strings.HasPrefix(control, "https://") && len(gatewayToken) < 16 {
		return nil, errors.New("private HTTPS workload control requires its gateway token")
	}
	return &workloadClient{control: control, preview: preview, token: token, gatewayToken: gatewayToken, pinnedImage: pinnedImage}, nil
}

func (c *workloadClient) request(ctx context.Context, method, key string, input workloadInput) (string, bool) {
	var body io.Reader
	if method == http.MethodPut {
		payload, err := json.Marshal(input)
		if err != nil {
			return "", false
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.control+"/workloads/"+key, body)
	if err != nil {
		return "", false
	}
	req.Header.Set("X-Dockbench-Workload-Token", c.token)
	if c.gatewayToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.gatewayToken)
	}
	if method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
	}
	timeout := 15 * time.Second
	if method == http.MethodPut {
		timeout = 110 * time.Second
	}
	client := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return "", false
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 65))
	status := string(raw)
	if err != nil || res.StatusCode != http.StatusOK {
		return "", false
	}
	switch status {
	case "running", "failed", "stopped", "provisioning":
		return status, true
	}
	return "", false
}

func (a *app) imageAllowed(uid string) bool {
	return a.workloads != nil && uid != "" && (a.publicImages || a.imageAccounts[uid] || a.isCloneOwner(uid))
}

func (a *app) deployImage(w http.ResponseWriter, r *http.Request, uid string) {
	if a.workloads == nil {
		runtimeUnavailable(w)
		return
	}
	if !a.imageAllowed(uid) {
		problem(w, 403, "This account is not approved for the image deployment pilot.")
		return
	}
	var input workloadInput
	if !readJSON(w, r, &input, "image", "port") {
		return
	}
	if !input.valid() {
		problem(w, 400, "Use a public image from docker.io, ghcr.io, or quay.io with a tag or sha256 digest, and an HTTP port from 1 to 65535.")
		return
	}
	workerInput := input
	if a.publicImages {
		ref, err := parsePublicImageReference(input.Image)
		if err != nil {
			problem(w, 400, "Use a public image from docker.io, ghcr.io, or quay.io with a tag or sha256 digest.", "INVALID_IMAGE")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		resolved, err := a.registry.Resolve(ctx, ref)
		cancel()
		if err != nil {
			var resolveErr *imageResolveError
			if errors.As(err, &resolveErr) {
				problem(w, resolveErr.Status, resolveErr.Message, resolveErr.Code)
			} else {
				internal(w, err)
			}
			return
		}
		workerInput = workloadInput{Image: resolved.Ref, Port: input.Port}
	} else if input.Image != a.workloads.pinnedImage {
		problem(w, 400, "Use the approved pinned image and an HTTP port from 1 to 65535.")
		return
	}
	deploymentID, key := id(), id()
	var d deployment
	err := pgx.BeginFunc(r.Context(), a.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), "SELECT pg_advisory_xact_lock(7165092)"); err != nil {
			return err
		}
		if a.publicImages {
			var active int
			if err := tx.QueryRow(r.Context(), "SELECT count(*) FROM deployments WHERE workload_key IS NOT NULL AND status IN ('provisioning','running')").Scan(&active); err != nil {
				return err
			}
			if active >= a.imageGlobalLimit {
				return errImageQuota
			}
		}
		return tx.QueryRow(r.Context(), "INSERT INTO deployments(id,user_id,name,status,image,http_port,workload_key) VALUES($1,$2,$3,'provisioning',$4,$5,$6) RETURNING "+deploymentFields, deploymentID, uid, input.Image, workerInput.Image, input.Port, key).Scan(d.dest()...)
	})
	if errors.Is(err, errImageQuota) {
		problem(w, 429, "Image deployment capacity reached. Try again shortly.", "IMAGE_QUOTA")
		return
	}
	var conflict *pgconn.PgError
	if errors.As(err, &conflict) && conflict.ConstraintName == "deployments_one_active_image" {
		problem(w, 409, "Stop your active image deployment first.")
		return
	}
	if err != nil {
		internal(w, err)
		return
	}
	go func(d deployment, input workloadInput) {
		workerCtx, cancel := context.WithTimeout(context.Background(), workloadProvisionTimeout)
		status, ok := a.workloads.request(workerCtx, http.MethodPut, key, input)
		cancel()
		dbCtx, dbCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer dbCancel()
		if !ok {
			a.recordWorkload(dbCtx, &d, uid, "failed")
			return
		}
		a.recordWorkload(dbCtx, &d, uid, status)
	}(d, workerInput)
	respond(w, 202, d)
}

func (a *app) expireWorkloads(ctx context.Context) error {
	ttl := a.workloadTTL
	if ttl <= 0 {
		ttl = workloadTTL
	}
	_, err := a.db.Exec(ctx, "UPDATE deployments SET status='stopped',error='' WHERE workload_key IS NOT NULL AND status IN ('provisioning','running') AND created_at < now() - ($1 * interval '1 second')", int64(ttl/time.Second))
	return err
}

func (a *app) runWorkloadExpiry() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := a.expireWorkloads(ctx); err != nil {
			log.Print("workload expiry: ", err)
		}
		cancel()
	}
}

func (a *app) recordWorkload(ctx context.Context, d *deployment, uid, status string) {
	message := ""
	if status == "failed" {
		message = "The image could not be pulled or did not serve HTTP on the selected port, or the runtime was unavailable."
	}
	tag, err := a.db.Exec(ctx, "UPDATE deployments SET status=$1,error=$2 WHERE id=$3 AND user_id=$4 AND status=$5", status, message, d.ID, uid, d.Status)
	if err == nil && tag.RowsAffected() == 1 {
		d.Status, d.Error = status, message
	}
}

func (a *app) reconcileWorkloads(ctx context.Context, uid string, items []deployment) {
	if a.workloads == nil {
		return
	}
	for i := range items {
		d := &items[i]
		if d.WorkloadKey == "" || (d.Status != "running" && d.Status != "provisioning") {
			continue
		}
		if d.Status == "provisioning" && time.Since(d.CreatedAt) < 125*time.Second {
			continue
		}
		status, ok := a.workloads.request(ctx, http.MethodGet, d.WorkloadKey, workloadInput{})
		if ok {
			if d.Status == "provisioning" && status == "stopped" {
				status = "failed"
			}
			a.recordWorkload(ctx, d, uid, status)
		}
	}
}

func previewSignature(token, key, expires string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte("dockbench-preview-v1:" + key + ":" + expires))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *workloadClient) previewURL(key string) string {
	expires := strconv.FormatInt(time.Now().Add(2*time.Minute).Unix(), 10)
	return c.preview + "/p/" + key + "/" + expires + "/" + previewSignature(c.token, key, expires) + "/"
}
