package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const hermesImage = "docker.io/nousresearch/hermes-agent:v1.1.1@sha256:0f6a4bb65f7dafe51fdcb42428fb58bdb6d529de59299f2ebf24cb6ec03e11c1"
const hermesLabel = "io.sumopod-clone.template=hermes-qa"
const hermesCookie = "sumopod_hermes_access"
const hermesAccessTTL = 15 * time.Minute

var hermesAsset = regexp.MustCompile("^/assets/[a-zA-Z0-9_.-]+$")

const hermesLocalSessionPattern = "local-[a-f0-9]{64}"

var hermesSessionMessages = regexp.MustCompile("^/api/sessions/" + hermesLocalSessionPattern + "/messages$")
var hermesInlineScript = regexp.MustCompile("(?s)<script>(.*?)</script>")
var hermesScript = regexp.MustCompile(`src="(?:\.)?(/assets/[a-zA-Z0-9_.-]+\.js)"`)

type hermesRuntime struct {
	containerRuntime
	host       string
	label      string
	provider   *hermesProvider
	stateOwner string
	statePath  string
}

func newHermesRuntime(ctx context.Context, name, addr string) (*hermesRuntime, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return nil, errors.New("Hermes dashboard requires a 127.0.0.1 listener")
	}
	path, err := exec.LookPath("docker")
	if err != nil {
		return nil, err
	}
	h := &hermesRuntime{containerRuntime: containerRuntime{path: path, context: name, image: hermesImage}, host: addr, label: hermesLabel}
	endpoint, err := h.command(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", name)
	if err != nil {
		return nil, err
	}
	switch strings.TrimSpace(string(endpoint)) {
	case "unix:///run/sumopod-hermes-qa/docker.sock":
	default:
		return nil, errors.New("Hermes requires a local Docker context")
	}
	info, err := h.command(ctx, "info", "--format", "{{json .}}")
	var limits struct {
		OSType, Architecture, CgroupVersion            string
		Runtimes                                       map[string]json.RawMessage
		MemoryLimit, SwapLimit, CpuCfsQuota, PidsLimit bool
	}
	if err != nil || json.Unmarshal(info, &limits) != nil || limits.OSType != "linux" || limits.Architecture != "x86_64" ||
		limits.Runtimes["runsc"] == nil || limits.CgroupVersion != "2" || !limits.MemoryLimit || !limits.SwapLimit || !limits.CpuCfsQuota || !limits.PidsLimit {
		return nil, errors.New("Hermes requires Linux amd64 Docker with memory, swap, CPU, and PID limits")
	}
	if _, err := h.command(ctx, "image", "inspect", hermesImage); err != nil {
		return nil, errors.New("preload the pinned Hermes image")
	}
	return h, nil
}

func hermesName(id string) string { return "sumopod-clone-hermes-" + id }

func (h *hermesRuntime) start(ctx context.Context, name string) error {
	args := []string{"run", "--detach", "--init", "--rm", "--pull=never", "--name", name,
		"--label", h.label, "--runtime=runsc", "--network=none", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--memory=1g", "--memory-swap=1g", "--cpus=1",
		"--pids-limit=128", "--log-driver=local", "--log-opt=max-size=1m", "--log-opt=max-file=1", "--log-opt=compress=false",
		"--user=10000:10000",
		"--tmpfs=/tmp:rw,nosuid,nodev,size=64m", "--env=HOME=/opt/data",
		"--env=PYTHONDONTWRITEBYTECODE=1"}
	if h.provider != nil {
		if name == h.stateOwner {
			args = append(args, "--mount=type=bind,src="+h.statePath+",dst=/opt/data")
		} else {
			args = append(args, "--tmpfs=/opt/data:rw,nosuid,nodev,size=1536m,uid=10000,gid=10000,mode=0700")
		}
		args = append(args, "--env=OPENAI_API_KEY=local-provider",
			"--entrypoint=/opt/hermes/.venv/bin/python", h.image, "-c", hermesChatEntry, hermesChatConfig)
	} else {
		args = append(args, "--tmpfs=/opt/data:rw,nosuid,nodev,size=128m,uid=10000,gid=10000,mode=0700",
			"--entrypoint=/opt/hermes/.venv/bin/hermes", h.image, "dashboard", "--no-open", "--skip-build", "--host", "127.0.0.1", "--port", "9119")
	}
	output, err := h.command(ctx, args...)
	if err != nil {
		return fmt.Errorf("start pinned container: %w", err)
	}
	if len(bytes.TrimSpace(output)) == 0 {
		return errors.New("Docker did not return a container ID")
	}
	if h.provider != nil {
		if err := h.startProvider(ctx, name); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(900 * time.Millisecond)
	defer ticker.Stop()
	for {
		if h.ready(ctx, name) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// The container has no network interface other than loopback and publishes no
// ports. This relay only transports an allowlisted GET to that loopback.
const hermesRelay = `import http.client, os, sys
connection = http.client.HTTPConnection("127.0.0.1", 9119, timeout=4)
path = sys.argv[1]
headers = {}
method = "GET"
if path == "/webapp/window-session":
    method = "POST"
    headers = {"X-Hermes-Window-Ticket": sys.stdin.read(43), "Origin": "http://127.0.0.1:9119"}
elif path == "/api/webapp/window-ticket":
    from gateway import host_rendezvous
    token = host_rendezvous.read_token(host_rendezvous.ROLE_SERVE)
    if not token:
        from pathlib import Path
        from gateway.webapp_listener import browser_session_token
        token = browser_session_token(Path("/opt/data"))
    if token:
        headers["X-Hermes-Session-Token"] = token
    method = "POST"
elif path.startswith("/api/"):
    headers["X-Hermes-Session-Token"] = sys.stdin.read(128)
    if path == "/api/webapp/socket-ticket?socket=gateway&profile=default":
        method = "POST"
        headers["Origin"] = "http://127.0.0.1:9119"
connection.request(method, path, headers=headers)
response = connection.getresponse()
body = response.read(8388609)
if len(body) > 8388608:
    sys.exit(1)
content_type = response.getheader("Content-Type", "application/octet-stream")
payload = memoryview(f"HTTP/1.1 {response.status} Relay\r\nContent-Type: {content_type}\r\nContent-Length: {len(body)}\r\n\r\n".encode("ascii") + body)
while payload:
    written = os.write(1, payload[:32768])
    if written <= 0:
        sys.exit(1)
    payload = payload[written:]`

func (h *hermesRuntime) get(ctx context.Context, name, path string) (*http.Response, error) {
	if !allowedHermesPath(path) {
		return nil, errors.New("Hermes path is not available in setup mode")
	}
	return h.relay(ctx, name, path, "")
}

func (h *hermesRuntime) relay(ctx context.Context, name, path, input string) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.path, "--context", h.context, "exec", "--interactive", "--user=10000:10000", name, "/opt/hermes/.venv/bin/python", "-c", hermesRelay, path)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	source := bytes.NewReader(out)
	buffered := bufio.NewReader(source)
	response, err := http.ReadResponse(buffered, nil)
	if err != nil {
		return nil, err
	}
	if response.ContentLength != int64(buffered.Buffered()+source.Len()) {
		response.Body.Close()
		return nil, errors.New("incomplete Hermes response")
	}
	return response, nil
}

func allowedHermesPath(path string) bool {
	switch path {
	case "/", "/favicon.ico", "/api/status", "/api/auth/me", "/api/auth/providers",
		"/api/profiles", "/api/profiles/active", "/api/config", "/api/shared-metrics/consent",
		"/api/sessions", "/api/sessions/stats", "/api/dashboard/themes", "/api/dashboard/font", "/api/dashboard/plugins":
		return true
	}
	return hermesSessionMessages.MatchString(path) || (hermesAsset.MatchString(path) && !strings.HasSuffix(path, "."))
}

func (h *hermesRuntime) ready(ctx context.Context, name string) bool {
	page, err := h.get(ctx, name, "/")
	if err != nil {
		return false
	}
	defer page.Body.Close()
	body, err := io.ReadAll(page.Body)
	script := hermesScript.FindSubmatch(body)
	if err != nil || page.StatusCode != http.StatusOK || len(script) != 2 || !bytes.Contains(body, []byte("Hermes")) {
		return false
	}
	asset, err := h.get(ctx, name, string(script[1]))
	if err != nil {
		return false
	}
	defer asset.Body.Close()
	return asset.StatusCode == http.StatusOK && strings.Contains(asset.Header.Get("Content-Type"), "javascript")
}

func (h *hermesRuntime) containers(ctx context.Context) ([]string, error) {
	out, err := h.command(ctx, "ps", "--all", "--filter", "label="+h.label, "--format", "{{.Names}}")
	return strings.Fields(string(out)), err
}

func (h *hermesRuntime) stop(ctx context.Context, name string) error {
	if _, err := h.command(ctx, "rm", "--force", name); err == nil {
		return nil
	}
	names, err := h.containers(ctx)
	if err != nil {
		return err
	}
	for _, candidate := range names {
		if candidate == name {
			return errors.New("Hermes container could not be removed")
		}
	}
	return nil
}

var hermesWindowTicket = regexp.MustCompile("^[a-zA-Z0-9_-]{43}$")

var hermesID = regexp.MustCompile("^[a-f0-9]{48}$")

type hermesGrant struct {
	deployment   string
	windowTicket string
	expires      time.Time
}

type hermesWorker struct {
	runtime       *hermesRuntime
	token, origin string
	mu            sync.Mutex
	tickets       map[string]hermesGrant
	sessions      map[string]hermesGrant
	assets        *os.Root
}

func runHermesWorker() error {
	token, origin := os.Getenv("SUMOPOD_HERMES_CONTROL_TOKEN"), os.Getenv("SUMOPOD_HERMES_PREVIEW")
	if len(token) < 32 || !validHermesOrigin(origin) {
		return errors.New("dedicated Hermes worker token and HTTPS preview origin required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	previewAddr, controlAddr := "127.0.0.1:8491", "127.0.0.1:8490"
	staging := os.Getenv("SUMOPOD_HERMES_STAGE") == "1"
	if staging {
		previewAddr, controlAddr = "127.0.0.1:8591", "127.0.0.1:8590"
		origin = "http://127.0.0.1:8591"
	}
	runtime, err := newHermesRuntime(ctx, env("SUMOPOD_HERMES_DOCKER_CONTEXT", "sumopod-hermes-qa"), previewAddr)
	if err != nil {
		return err
	}
	if staging {
		runtime.label += "-staging"
	}
	runtime.provider, err = configureHermesProvider()
	if err != nil {
		return err
	}
	owner, statePath := os.Getenv("SUMOPOD_HERMES_STATE_OWNER"), os.Getenv("SUMOPOD_HERMES_STATE_PATH")
	if owner != "" || statePath != "" {
		if runtime.provider == nil || !hermesID.MatchString(owner) || !filepath.IsAbs(statePath) || strings.ContainsAny(statePath, ",\r\n") {
			return errors.New("Hermes persistent state requires a deployment ID and an absolute bind source")
		}
		runtime.stateOwner, runtime.statePath = hermesName(owner), statePath
		names, err := runtime.containers(ctx)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == runtime.stateOwner {
				if err := runtime.startProvider(ctx, name); err != nil {
					return fmt.Errorf("reattach Hermes provider: %w", err)
				}
			}
		}
	}
	w := &hermesWorker{runtime: runtime, token: token, origin: origin, tickets: map[string]hermesGrant{}, sessions: map[string]hermesGrant{}}
	if runtime.provider != nil && !staging {
		w.assets, err = os.OpenRoot("/var/lib/sumopod-hermes-worker/webapp-assets")
		if err != nil {
			return fmt.Errorf("open pinned Hermes Webapp assets: %w", err)
		}
		defer w.assets.Close()
	}
	mux := http.NewServeMux()
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		mux.HandleFunc(method+" /deployments/{id}", w.control)
	}
	mux.HandleFunc("POST /deployments/{id}/access", w.control)
	listener, err := net.Listen("tcp4", controlAddr)
	if err != nil {
		return err
	}
	defer listener.Close()
	control := http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 100 * time.Second, IdleTimeout: 25 * time.Second}
	go func() { log.Print(control.Serve(listener)) }()
	preview := http.Server{Addr: runtime.host, Handler: http.HandlerFunc(w.dashboard), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 25 * time.Second}
	return preview.ListenAndServe()
}

func (w *hermesWorker) control(response http.ResponseWriter, request *http.Request) {
	if subtle.ConstantTimeCompare([]byte(request.Header.Get("X-SumoPod-Hermes-Token")), []byte(w.token)) != 1 {
		problem(response, 403, "Hermes control credential required.")
		return
	}
	key := request.PathValue("id")
	if !hermesID.MatchString(key) {
		problem(response, 404, "Deployment not found.")
		return
	}
	w.runtime.lifecycle.Lock()
	defer w.runtime.lifecycle.Unlock()
	timeout := 35 * time.Second
	if request.Method == http.MethodPut && w.runtime.provider != nil {
		timeout = 75 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), timeout)
	defer cancel()
	name := hermesName(key)
	names, err := w.runtime.containers(ctx)
	if err != nil {
		runtimeUnavailable(response)
		return
	}
	present := false
	for _, candidate := range names {
		present = present || candidate == name
	}
	switch request.Method {
	case http.MethodPut:
		if !present {
			if len(names) != 0 {
				problem(response, 409, "The Hermes QA slot is in use.")
				return
			}
			if err := w.runtime.start(ctx, name); err != nil {
				log.Printf("Hermes startup: %v", err)
				cleanup, finish := context.WithTimeout(context.Background(), 10*time.Second)
				defer finish()
				if err := w.runtime.stop(cleanup, name); err != nil {
					log.Printf("Hermes cleanup: %v", err)
				}
				respond(response, 200, map[string]string{"status": "failed"})
				return
			}
			respond(response, 200, map[string]string{"status": "running"})
			return
		}
	case http.MethodDelete:
		if present {
			if err := w.runtime.stop(ctx, name); err != nil {
				runtimeUnavailable(response)
				return
			}
		}
		w.mu.Lock()
		for key, grant := range w.sessions {
			if grant.deployment == request.PathValue("id") {
				delete(w.sessions, key)
			}
		}
		for key, grant := range w.tickets {
			if grant.deployment == request.PathValue("id") {
				delete(w.tickets, key)
			}
		}
		w.mu.Unlock()
		respond(response, 200, map[string]string{"status": "stopped"})
		return
	}
	status := "failed"
	if present {
		status = "starting"
		if w.runtime.ready(ctx, name) {
			status = "running"
		}
	}
	if request.Method == http.MethodPost {
		if status != "running" {
			problem(response, 409, "Hermes dashboard is not ready.")
			return
		}
		upstream, err := w.runtime.relay(ctx, name, "/api/webapp/window-ticket", "")
		if err != nil {
			runtimeUnavailable(response)
			return
		}
		defer upstream.Body.Close()
		var answer struct{ Ticket string }
		if upstream.StatusCode != http.StatusOK || json.NewDecoder(upstream.Body).Decode(&answer) != nil || !hermesWindowTicket.MatchString(answer.Ticket) {
			runtimeUnavailable(response)
			return
		}
		ticket := id()
		w.mu.Lock()
		expireHermesGrants(w.tickets)
		if len(w.tickets) >= 32 {
			w.mu.Unlock()
			problem(response, 429, "Too many Hermes access requests.")
			return
		}
		w.tickets[ticket] = hermesGrant{deployment: key, windowTicket: answer.Ticket, expires: time.Now().Add(30 * time.Second)}
		w.mu.Unlock()
		respond(response, 200, map[string]string{"status": status, "ticket": ticket})
		return
	}
	respond(response, 200, map[string]string{"status": status})
}

func expireHermesGrants(grants map[string]hermesGrant) {
	now := time.Now()
	for key, grant := range grants {
		if !grant.expires.After(now) {
			delete(grants, key)
		}
	}
}

const hermesEntryPage = `<!doctype html><html lang="en"><meta charset="utf-8"><title>Hermes Access</title>
<p id="status">Open Access from SumoPod Apps.</p><script>
const ticket = location.hash.slice(1);
history.replaceState(null, '', '/connect');
if (/^[a-f0-9]{48}$/.test(ticket)) {
  fetch('/connect', {method:'POST', body:ticket}).then(response => {
    if (!response.ok) throw Error();
    return response.json();
  }).then(({ticket: windowTicket}) => fetch('/webapp/window-session', {
    method:'POST', headers:{'X-Hermes-Window-Ticket':windowTicket}
  })).then(response => {
    if (!response.ok) throw Error();
    return response.json();
  }).then(({token}) => {
    if (typeof token !== 'string' || !token) throw Error();
    sessionStorage.setItem('hermes.webapp.session.v1:'+JSON.stringify([location.origin,'']),token);
    location.replace('/');
  }).catch(() => {
    document.querySelector('#status').textContent = 'Access expired. Reopen Access in SumoPod Apps.';
  });
}
</script></html>`

func (w *hermesWorker) dashboard(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "private, no-store")
	response.Header().Set("Referrer-Policy", "no-referrer")
	response.Header().Set("X-Robots-Tag", "noindex, nofollow")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	if request.URL.Path == "/connect" && request.Method == http.MethodGet {
		response.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		response.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(response, hermesEntryPage)
		return
	}
	if request.URL.Path == "/connect" && request.Method == http.MethodPost {
		if request.Header.Get("Origin") != w.origin || request.ContentLength != 48 {
			problem(response, 403, "Invalid Hermes access request.")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(response, request.Body, 48))
		if err != nil {
			problem(response, 400, "Invalid Hermes access request.")
			return
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		expireHermesGrants(w.tickets)
		grant, ok := w.tickets[string(body)]
		if !ok {
			problem(response, 401, "Hermes access expired.")
			return
		}
		expireHermesGrants(w.sessions)
		if len(w.sessions) >= 32 {
			problem(response, 429, "Too many dashboard sessions.")
			return
		}
		delete(w.tickets, string(body))
		session := id()
		w.sessions[session] = hermesGrant{deployment: grant.deployment, windowTicket: grant.windowTicket, expires: time.Now().Add(hermesAccessTTL)}
		http.SetCookie(response, &http.Cookie{Name: "__Host-" + hermesCookie, Value: session, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: int(hermesAccessTTL / time.Second)})
		respond(response, http.StatusOK, map[string]string{"ticket": grant.windowTicket})
		return
	}
	chatPage := w.runtime != nil && w.runtime.provider != nil && request.Method == http.MethodGet && request.URL.Path == "/chat"
	socketTicket := w.runtime != nil && w.runtime.provider != nil && request.Method == http.MethodPost && request.URL.Path == "/api/webapp/socket-ticket"
	chatSocket := w.runtime != nil && w.runtime.provider != nil && request.Method == http.MethodGet && request.URL.Path == "/api/ws"
	windowSession := request.Method == http.MethodPost && request.URL.Path == "/webapp/window-session"
	if !windowSession && !chatPage && !socketTicket && !chatSocket && (request.Method != http.MethodGet || !allowedHermesPath(request.URL.EscapedPath())) {
		http.NotFound(response, request)
		return
	}
	cookie, err := request.Cookie("__Host-" + hermesCookie)
	if err != nil {
		problem(response, 401, "Open Access from SumoPod Apps.")
		return
	}
	w.mu.Lock()
	expireHermesGrants(w.sessions)
	grant, ok := w.sessions[cookie.Value]
	w.mu.Unlock()
	if !ok {
		problem(response, 401, "Hermes access expired. Reopen Access in Apps.")
		return
	}
	if w.assets != nil && hermesAsset.MatchString(request.URL.EscapedPath()) {
		name := strings.TrimPrefix(request.URL.Path, "/assets/")
		file, err := w.assets.Open(name)
		if err != nil {
			http.NotFound(response, request)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(response, request)
			return
		}
		http.ServeContent(response, request, info.Name(), time.Time{}, file)
		return
	}
	if chatSocket {
		w.chatSocket(response, request, grant)
		return
	}
	var result *http.Response
	name := hermesName(grant.deployment)
	if windowSession {
		ticket := request.Header.Get("X-Hermes-Window-Ticket")
		if request.Header.Get("Origin") != w.origin || !hermesWindowTicket.MatchString(ticket) ||
			subtle.ConstantTimeCompare([]byte(ticket), []byte(grant.windowTicket)) != 1 {
			problem(response, 403, "Invalid Hermes window request.")
			return
		}
		result, err = w.runtime.relay(request.Context(), name, "/webapp/window-session", ticket)
	} else if socketTicket {
		token := request.Header.Get("X-Hermes-Session-Token")
		query := request.URL.Query()
		profile := query.Get("profile")
		if request.Header.Get("Origin") != w.origin || query.Get("socket") != "gateway" || (profile != "" && profile != "default") ||
			len(token) > 128 || strings.ContainsAny(token, "\r\n") || request.ContentLength != 0 {
			problem(response, 403, "Only a dashboard chat ticket is supported.")
			return
		}
		result, err = w.runtime.relay(request.Context(), name, "/api/webapp/socket-ticket?socket=gateway&profile=default", token)
	} else if chatPage {
		result, err = w.runtime.relay(request.Context(), name, "/chat", "")
	} else if strings.HasPrefix(request.URL.Path, "/api/") {
		token := request.Header.Get("X-Hermes-Session-Token")
		if len(token) > 128 || strings.ContainsAny(token, "\r\n") {
			problem(response, 403, "Invalid Hermes session.")
			return
		}
		result, err = w.runtime.relay(request.Context(), name, request.URL.EscapedPath(), token)
	} else {
		result, err = w.runtime.get(request.Context(), name, request.URL.EscapedPath())
	}
	if err != nil {
		runtimeUnavailable(response)
		return
	}
	defer result.Body.Close()
	policy := "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; frame-ancestors 'none'; form-action 'none'; base-uri 'none'; script-src 'self'"
	var body io.Reader = result.Body
	if (request.URL.Path == "/" || chatPage) && result.StatusCode == http.StatusOK {
		html, err := io.ReadAll(result.Body)
		if err != nil {
			runtimeUnavailable(response)
			return
		}
		for _, script := range hermesInlineScript.FindAllSubmatch(html, -1) {
			digest := sha256.Sum256(script[1])
			policy += " 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
		}
		body = bytes.NewReader(html)
	}
	response.Header().Set("Content-Security-Policy", policy)
	response.Header().Set("Content-Type", result.Header.Get("Content-Type"))
	response.WriteHeader(result.StatusCode)
	_, _ = io.Copy(response, body)
}
