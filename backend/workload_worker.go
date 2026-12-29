package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const workloadLabel = "io.dockbench.public-image=1"
const workloadTTL = 15 * time.Minute
const workloadNamePrefix = "dockbench-oci-"
const previewLimit = 512 << 10

type workloadWorker struct {
	mu           sync.Mutex
	slots        chan struct{}
	active       map[string]bool
	token        string
	binary       string
	config       string
	runtime      string
	pinned       string
	public       bool
	label        string
	prefix       string
	controlAddr  string
	previewAddr  string
	ttl          time.Duration
	pullTimeout  time.Duration
	maxBytes     int64
	minFreeBytes int64
	diskPath     string
}

func runWorkloadWorker() error {
	token := os.Getenv("DOCKBENCH_WORKLOAD_TOKEN")
	if len(token) < 32 {
		return errors.New("dedicated workload token required")
	}
	if os.Getenv("DOCKBENCH_DEDICATED_WORKER") != "1" {
		return errors.New("dedicated workload host must be explicitly provisioned")
	}
	public := os.Getenv("DOCKBENCH_PUBLIC_IMAGE_DEPLOY") == "1"
	pinned := os.Getenv("DOCKBENCH_WORKLOAD_IMAGE_ID")
	if public {
		pinned = ""
	} else if !pinnedImagePattern.MatchString(pinned) {
		return errors.New("preloaded pinned image ID required")
	}
	runtimeName := os.Getenv("DOCKBENCH_WORKLOAD_RUNTIME")
	if runtimeName == "" {
		runtimeName = "runsc"
	}
	label := env("DOCKBENCH_WORKLOAD_LABEL", workloadLabel)
	if !validWorkloadLabel(label) {
		return errors.New("invalid workload label")
	}
	prefix := env("DOCKBENCH_WORKLOAD_PREFIX", workloadNamePrefix)
	if !validWorkloadPrefix(prefix) {
		return errors.New("invalid workload name prefix")
	}
	controlAddr := env("DOCKBENCH_WORKLOAD_CONTROL_ADDR", "127.0.0.1:8190")
	previewAddr := env("DOCKBENCH_WORKLOAD_PREVIEW_ADDR", "127.0.0.1:8191")
	if !validLoopbackAddress(controlAddr) || !validLoopbackAddress(previewAddr) || controlAddr == previewAddr {
		return errors.New("worker listeners must be distinct loopback addresses")
	}
	maxSlots, err := parseBoundedEnvInt("DOCKBENCH_WORKLOAD_MAX_SLOTS", 4, 1, 32)
	if err != nil {
		return err
	}
	ttl, err := parseBoundedEnvDuration("DOCKBENCH_WORKLOAD_TTL", workloadTTL, 30*time.Second, 24*time.Hour)
	if err != nil {
		return err
	}
	pullTimeout, err := parseBoundedEnvDuration("DOCKBENCH_WORKLOAD_PULL_TIMEOUT", 75*time.Second, 15*time.Second, 120*time.Second)
	if err != nil {
		return err
	}
	maxMB, err := parseBoundedEnvInt("DOCKBENCH_IMAGE_MAX_MB", int(defaultImageMaxBytes>>20), 1, 8192)
	if err != nil {
		return err
	}
	minFreeMB, err := parseBoundedEnvInt("DOCKBENCH_WORKLOAD_MIN_FREE_MB", 2048, 64, 1<<20)
	if err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	config, err := os.MkdirTemp("", "dockbench-registry-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(config)
	w := &workloadWorker{
		slots:        make(chan struct{}, maxSlots),
		active:       make(map[string]bool),
		token:        token,
		binary:       binary,
		config:       config,
		runtime:      runtimeName,
		pinned:       pinned,
		public:       public,
		label:        label,
		prefix:       prefix,
		controlAddr:  controlAddr,
		previewAddr:  previewAddr,
		ttl:          ttl,
		pullTimeout:  pullTimeout,
		maxBytes:     int64(maxMB) << 20,
		minFreeBytes: int64(minFreeMB) << 20,
		diskPath:     os.Getenv("DOCKBENCH_WORKLOAD_DISK_PATH"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	info, err := w.docker(ctx, "info", "--format", "{{.OSType}} {{.CgroupVersion}} {{.MemoryLimit}} {{.SwapLimit}} {{.CPUCfsQuota}} {{.PidsLimit}} {{json .Runtimes}}")
	if err != nil || !strings.HasPrefix(string(info), "linux 2 true true true true ") || !strings.Contains(string(info), `"`+w.runtime+`"`) {
		return errors.New("worker needs Linux Docker with cgroup v2 limits and its configured sandbox runtime")
	}
	if !w.public {
		probe, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", pinned)
		if err != nil || strings.TrimSpace(string(probe)) != pinned {
			return errors.New("pinned image is not preloaded in local Docker")
		}
	}
	if w.diskPath == "" {
		if raw, err := w.docker(ctx, "info", "--format", "{{.DockerRootDir}}"); err == nil && strings.TrimSpace(string(raw)) != "" {
			w.diskPath = strings.TrimSpace(string(raw))
		} else {
			w.diskPath = "/"
		}
	}
	if err = w.reap(ctx, true); err != nil {
		return err
	}
	go func() {
		for range time.NewTicker(15 * time.Second).C {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			if err := w.reap(ctx, false); err != nil {
				log.Print("workload cleanup: ", err)
			}
			cancel()
		}
	}()
	control := http.NewServeMux()
	control.HandleFunc("/workloads/{key}", w.control)
	preview := http.NewServeMux()
	preview.HandleFunc("GET /p/{key}/{expires}/{signature}/{path...}", w.preview)
	return serveWorkloads(control, preview, w.controlAddr, w.previewAddr, w.pullTimeout+30*time.Second)
}

func validWorkloadLabel(label string) bool {
	key, value, ok := strings.Cut(label, "=")
	if !ok || key == "" || value == "" || strings.ContainsAny(label, " ,\t\r\n") {
		return false
	}
	for _, r := range label {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-/:=", r)) {
			return false
		}
	}
	return true
}

func validWorkloadPrefix(prefix string) bool {
	if !strings.HasPrefix(prefix, "dockbench-") || !strings.HasSuffix(prefix, "-") || len(prefix) > 48 {
		return false
	}
	for _, r := range prefix {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func validLoopbackAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !loopbackHostname(host) {
		return false
	}
	value, err := strconv.Atoi(port)
	return err == nil && value >= 1 && value <= 65535
}

func serveWorkloads(control, preview http.Handler, controlAddr, previewAddr string, controlWriteTimeout time.Duration) error {
	addresses := []string{controlAddr, previewAddr}
	listeners := make([]net.Listener, 0, 2)
	for _, address := range addresses {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			for _, opened := range listeners {
				opened.Close()
			}
			return err
		}
		listeners = append(listeners, listener)
	}
	server := func(handler http.Handler, writeTimeout time.Duration) *http.Server {
		return &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: writeTimeout, MaxHeaderBytes: 16 << 10}
	}
	failures := make(chan error, 2)
	go func() { failures <- server(control, controlWriteTimeout).Serve(listeners[0]) }()
	go func() { failures <- server(preview, 78*time.Second).Serve(listeners[1]) }()
	return <-failures
}

func (w *workloadWorker) docker(ctx context.Context, args ...string) ([]byte, error) {
	// An empty CLI config prevents registry credentials or credential helpers from being used.
	host := "unix:///var/run/docker.sock"
	if runtime.GOOS == "windows" {
		host = "npipe:////./pipe/dockerDesktopLinuxEngine"
	}
	args = append([]string{"--config", w.config, "--host", host}, args...)
	cmd := exec.CommandContext(ctx, "docker", args...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "DOCKER_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	var output limitedCommandOutput
	cmd.Stdout = &output
	var diagnostics limitedCommandOutput
	cmd.Stderr = &diagnostics
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(diagnostics.String())
		if message != "" {
			return nil, fmt.Errorf("%w: %s", err, message)
		}
		return nil, err
	}
	if output.overflow {
		return nil, errors.New("Docker response exceeded its output limit")
	}
	return output.Bytes(), nil
}

type limitedCommandOutput struct {
	bytes.Buffer
	overflow bool
}

func (o *limitedCommandOutput) Write(p []byte) (int, error) {
	keep := min(len(p), previewLimit-o.Len())
	o.overflow = o.overflow || keep < len(p)
	_, _ = o.Buffer.Write(p[:keep])
	return len(p), nil
}

func (w *workloadWorker) reap(ctx context.Context, all bool) error {
	raw, err := w.docker(ctx, "ps", "-a", "--filter", "label="+w.label, "--format", "{{.Names}}")
	if err != nil {
		return err
	}
	for _, name := range strings.Fields(string(raw)) {
		if !strings.HasPrefix(name, w.prefix) || !workloadKeyPattern.MatchString(strings.TrimPrefix(name, w.prefix)) {
			continue
		}
		if !all {
			raw, err := w.docker(ctx, "inspect", "--format", "{{.Created}}", name)
			created, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
			if err != nil || parseErr != nil || time.Since(created) < w.ttl {
				continue
			}
		}
		imageID := ""
		if w.public {
			if raw, err := w.docker(ctx, "inspect", "--format", "{{.Image}}", name); err == nil {
				imageID = strings.TrimSpace(string(raw))
			}
		}
		if _, err := w.docker(ctx, "rm", "-f", "-v", name); err != nil && all {
			return err
		}
		if w.public {
			w.removeImage(ctx, imageID)
		}
	}
	return nil
}

func (w *workloadWorker) control(rw http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Dockbench-Workload-Token")), []byte(w.token)) != 1 {
		http.NotFound(rw, r)
		return
	}
	key := r.PathValue("key")
	if !workloadKeyPattern.MatchString(key) {
		http.NotFound(rw, r)
		return
	}
	name := w.prefix + key
	switch r.Method {
	case http.MethodPut:
		var input workloadInput
		if !readJSON(rw, r, &input, "image", "port") {
			return
		}
		if !input.valid() {
			problem(rw, 400, "Invalid workload.")
			return
		}
		if w.public {
			if _, err := parsePinnedPublicImageReference(input.Image); err != nil {
				problem(rw, 400, "Public workloads must be pinned by sha256 digest.")
				return
			}
		} else if input.Image != w.pinned {
			problem(rw, 400, "Image is outside the approved pilot pin.")
			return
		}
		select {
		case w.slots <- struct{}{}:
			defer func() { <-w.slots }()
		default:
			fmt.Fprint(rw, "failed")
			return
		}
		w.mu.Lock()
		if w.active[key] {
			w.mu.Unlock()
			fmt.Fprint(rw, "provisioning")
			return
		}
		w.active[key] = true
		w.mu.Unlock()
		defer func() { w.mu.Lock(); delete(w.active, key); w.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(r.Context(), w.pullTimeout+20*time.Second)
		defer cancel()
		if w.status(ctx, name) == "running" {
			fmt.Fprint(rw, "running")
			return
		}
		raw, err := w.docker(ctx, "ps", "-aq", "--filter", "label="+w.label)
		if err != nil || len(strings.Fields(string(raw)))+len(w.slots) > cap(w.slots) {
			fmt.Fprint(rw, "failed")
			return
		}
		err = w.start(ctx, name, input)
		if err != nil {
			log.Printf("workload provisioning failed: %v", err)
			fmt.Fprint(rw, "failed")
			return
		}
		fmt.Fprint(rw, "running")
	case http.MethodGet:
		w.mu.Lock()
		starting := w.active[key]
		w.mu.Unlock()
		if starting {
			fmt.Fprint(rw, "provisioning")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		status := w.status(ctx, name)
		if status == "unavailable" {
			http.Error(rw, "Runtime unavailable", 503)
			return
		}
		fmt.Fprint(rw, status)
	case http.MethodDelete:
		w.mu.Lock()
		starting := w.active[key]
		w.mu.Unlock()
		if starting {
			http.Error(rw, "Provisioning", 409)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		imageID := ""
		if w.public {
			if raw, err := w.docker(ctx, "inspect", "--format", "{{.Image}}", name); err == nil {
				imageID = strings.TrimSpace(string(raw))
			}
		}
		if _, err := w.docker(ctx, "rm", "-f", "-v", name); err != nil && w.status(ctx, name) != "stopped" {
			http.Error(rw, "Runtime unavailable", 503)
			return
		}
		if w.public {
			w.removeImage(ctx, imageID)
		}
		fmt.Fprint(rw, "stopped")
	default:
		rw.WriteHeader(405)
	}
}

func (w *workloadWorker) status(ctx context.Context, name string) string {
	out, err := w.docker(ctx, "ps", "--filter", "label="+w.label, "--filter", "name=^/"+name+"$", "--format", "{{.Names}}")
	if err != nil {
		return "unavailable"
	}
	if strings.TrimSpace(string(out)) == name {
		return "running"
	}
	return "stopped"
}

func (w *workloadWorker) ensureDiskFree() error {
	if runtime.GOOS != "linux" {
		return nil
	}
	path := w.diskPath
	if path == "" {
		path = "/"
	}
	free, err := diskFreeBytes(path)
	if err != nil {
		return fmt.Errorf("disk free check: %w", err)
	}
	if free < uint64(w.minFreeBytes) {
		return errors.New("insufficient disk space for image pull")
	}
	return nil
}

func (w *workloadWorker) removeImage(ctx context.Context, imageID string) {
	if !w.public || imageID == "" || imageID == w.pinned || !pinnedImagePattern.MatchString(imageID) {
		return
	}
	removeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, _ = w.docker(removeCtx, "image", "rm", imageID)
}

func (w *workloadWorker) removeImageReference(ctx context.Context, reference string) {
	if !w.public {
		return
	}
	if raw, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", reference); err == nil {
		w.removeImage(ctx, strings.TrimSpace(string(raw)))
	}
}

func (w *workloadWorker) prepareImage(ctx context.Context, input workloadInput) (string, error) {
	if !w.public {
		if input.Image != w.pinned {
			return "", errors.New("image is outside the preloaded pilot pin")
		}
		raw, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", w.pinned)
		if err != nil || strings.TrimSpace(string(raw)) != w.pinned {
			return "", errors.New("preloaded image unavailable")
		}
		return w.pinned, nil
	}
	ref, err := parsePinnedPublicImageReference(input.Image)
	if err != nil {
		return "", err
	}
	if err := w.ensureDiskFree(); err != nil {
		return "", err
	}
	pullCtx, cancel := context.WithTimeout(ctx, w.pullTimeout)
	_, err = w.docker(pullCtx, "pull", "--platform", "linux/amd64", input.Image)
	cancel()
	if err != nil {
		w.removeImageReference(context.Background(), input.Image)
		return "", fmt.Errorf("pull image: %w", err)
	}
	raw, err := w.docker(ctx, "image", "inspect", "--format", "{{json .}}", input.Image)
	if err != nil {
		w.removeImageReference(context.Background(), input.Image)
		return "", fmt.Errorf("inspect image: %w", err)
	}
	var image struct {
		ID           string   `json:"Id"`
		Os           string   `json:"Os"`
		Architecture string   `json:"Architecture"`
		Size         int64    `json:"Size"`
		RepoDigests  []string `json:"RepoDigests"`
		Config       struct {
			Volumes map[string]any
		}
	}
	if err := json.Unmarshal(raw, &image); err != nil || !pinnedImagePattern.MatchString(image.ID) {
		w.removeImageReference(context.Background(), input.Image)
		return "", errors.New("unsupported image configuration")
	}
	valid := image.Os == "linux" && image.Architecture == "amd64" && len(image.Config.Volumes) == 0 && image.Size > 0 && image.Size <= w.maxBytes
	digestMatch := false
	for _, item := range image.RepoDigests {
		if imageRepoDigestMatches(item, ref) {
			digestMatch = true
			break
		}
	}
	if err := w.dockerInspectProbe(ctx, image.ID); err != nil {
		valid = false
	}
	if !valid || !digestMatch {
		w.removeImage(context.Background(), image.ID)
		if !valid {
			return "", errors.New("image is unsupported, too large, or failed digest verification")
		}
		return "", errors.New("image digest verification failed")
	}
	if err := w.ensureDiskFree(); err != nil {
		w.removeImage(context.Background(), image.ID)
		return "", err
	}
	return image.ID, nil
}

func imageRepoDigestMatches(item string, ref publicImageRef) bool {
	name, digest, ok := strings.Cut(item, "@")
	if !ok || digest != ref.Digest {
		return false
	}
	if ref.Host == "docker.io" {
		name = strings.TrimPrefix(name, "docker.io/")
		if name == ref.Repository {
			return true
		}
		return strings.HasPrefix(ref.Repository, "library/") && name == strings.TrimPrefix(ref.Repository, "library/")
	}
	return name == ref.Host+"/"+ref.Repository
}

func (w *workloadWorker) dockerInspectProbe(ctx context.Context, imageID string) error {
	raw, err := w.docker(ctx, "image", "inspect", "--format", "{{.Id}}", imageID)
	if err != nil || strings.TrimSpace(string(raw)) != imageID {
		return errors.New("image inspect mismatch")
	}
	return nil
}

func (w *workloadWorker) start(ctx context.Context, name string, input workloadInput) (retErr error) {
	imageID, err := w.prepareImage(ctx, input)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if keep {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = w.docker(cleanup, "rm", "-f", "-v", name)
		w.removeImage(cleanup, imageID)
	}()
	raw, err := w.docker(ctx, "image", "inspect", "--format", "{{json .}}", imageID)
	var image struct {
		ID           string `json:"Id"`
		Os           string `json:"Os"`
		Architecture string `json:"Architecture"`
		Size         int64  `json:"Size"`
		Config       struct{ Volumes map[string]any }
	}
	if err != nil {
		return fmt.Errorf("inspect image: %w", err)
	}
	if json.Unmarshal(raw, &image) != nil || image.ID != imageID || image.Os != "linux" || image.Architecture != "amd64" || len(image.Config.Volumes) > 0 || (w.public && (image.Size <= 0 || image.Size > w.maxBytes)) {
		return errors.New("unsupported image configuration")
	}
	port := strconv.Itoa(input.Port)
	_, err = w.docker(ctx, "run", "--detach", "--rm", "--pull=never", "--name", name, "--label", w.label,
		"--label", "io.dockbench.http-port="+port, "--runtime", w.runtime, "--network=none", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--no-healthcheck", "--memory=128m", "--memory-swap=128m", "--cpus=0.5",
		"--pids-limit=64", "--ulimit", "nofile=256:256", "--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=16m",
		"--log-driver=local", "--log-opt=max-size=1m", "--log-opt=max-file=1", "--log-opt=compress=false",
		"--mount", "type=bind,source="+w.binary+",target=/dockbench-probe,readonly", image.ID)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 16; attempt++ {
		if _, err = w.fetch(ctx, name, port, "/"); err == nil {
			keep = true
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return err
}

func (w *workloadWorker) fetch(ctx context.Context, name, port, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return w.docker(ctx, "exec", name, "/dockbench-probe", "workload-probe", port, path)
}

func (w *workloadWorker) preview(rw http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	expires := r.PathValue("expires")
	expiry, err := strconv.ParseInt(expires, 10, 64)
	signature := r.PathValue("signature")
	if !workloadKeyPattern.MatchString(key) || r.Header.Get("Cookie") != "" || err != nil ||
		expiry <= time.Now().Unix() || expiry > time.Now().Add(2*time.Minute).Unix() ||
		!hmac.Equal([]byte(signature), []byte(previewSignature(w.token, key, expires))) {
		http.NotFound(rw, r)
		return
	}
	select {
	case previewSlots <- struct{}{}:
		defer func() { <-previewSlots }()
	default:
		http.Error(rw, "Preview capacity reached", 503)
		return
	}
	name := w.prefix + key
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	raw, err := w.docker(ctx, "inspect", "--format", `{{.State.Running}} {{.Created}} {{index .Config.Labels "io.dockbench.http-port"}}`, name)
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) != 3 || fields[0] != "true" {
		http.NotFound(rw, r)
		return
	}
	created, err := time.Parse(time.RFC3339Nano, fields[1])
	if err != nil || time.Since(created) >= w.ttl {
		http.NotFound(rw, r)
		return
	}
	path := "/" + r.PathValue("path")
	if strings.HasPrefix(path, "//") || len(path) > 2048 {
		http.NotFound(rw, r)
		return
	}
	page, err := w.fetch(ctx, name, fields[2], path)
	if err != nil {
		http.Error(rw, "Workload HTTP preview unavailable", 502)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	rw.Header().Set("Referrer-Policy", "no-referrer")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Write(page)
}

var previewSlots = make(chan struct{}, 8)

func workloadProbe(port, path string) error {
	value, err := strconv.Atoi(port)
	if err != nil || value < 1 || value > 65535 || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return errors.New("invalid HTTP destination")
	}
	client := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return errors.New("workload did not return success")
	}
	page, err := io.ReadAll(io.LimitReader(res.Body, previewLimit+1))
	if err != nil || len(page) > previewLimit {
		return errors.New("preview exceeds response limit")
	}
	_, err = os.Stdout.Write(page)
	return err
}
