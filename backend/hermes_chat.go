package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"

	"golang.org/x/net/websocket"
)

var hermesGatewayProtocol = regexp.MustCompile(`^hermes-gateway-ticket\.[A-Za-z0-9_-]{20,1000}$`)
var hermesLocalSessionID = regexp.MustCompile("^" + hermesLocalSessionPattern + "$")

const hermesSocketRelay = `import json,os,sys,threading
from websockets.sync.client import connect

def emit(raw):
    pending = memoryview(raw.encode() + b"\n")
    while pending:
        count = os.write(1, pending[:32768])
        if count <= 0:
            raise EOFError()
        pending = pending[count:]

protocol = sys.stdin.readline(2048).strip()
with connect("ws://127.0.0.1:9119/api/ws?native_dial=browser", origin="http://127.0.0.1:9119",
             subprotocols=["hermes-gateway-v1",protocol], proxy=None, open_timeout=5, max_size=2097152) as peer:
    emit("{}")
    def write():
        try:
            for line in sys.stdin:
                peer.send(line.rstrip("\n"))
        finally:
            peer.close()
    threading.Thread(target=write, daemon=True).start()
    for message in peer:
        if isinstance(message, str):
            emit(json.dumps(json.loads(message),separators=(",",":")))
`

type hermesChatRPC struct {
	JSONRPC string                     `json:"jsonrpc"`
	ID      json.RawMessage            `json:"id"`
	Method  string                     `json:"method"`
	Params  map[string]json.RawMessage `json:"params"`
}

func allowHermesRPC(input hermesChatRPC) bool {
	if input.JSONRPC != "2.0" || len(input.ID) > 128 {
		return false
	}
	switch input.Method {
	case "gateway.ping", "ping", "client.hello", "client.activity", "client.capabilities",
		"session.active_list", "session.info", "session.list", "session.transcript",
		"session.context_breakdown", "session.account_usage", "session.history",
		"session.subscribe", "session.unsubscribe", "session.interrupt",
		"config.get", "commands.catalog", "runtime.describe", "onboarding.state", "profiles.list", "provider.auth.status", "free_tier.status", "prompt.history.list", "i18n.languages", "i18n.catalog":
		return true
	case "setup.status", "setup.runtime_check", "model.options":
		for key, value := range input.Params {
			if (key != "profile" || (string(value) != `"default"` && string(value) != "null")) && (key != "explicit_only" || string(value) != "true") {
				return false
			}
		}
		return true
	case "session.resume":
		var id string
		if json.Unmarshal(input.Params["session_id"], &id) != nil || !hermesLocalSessionID.MatchString(id) {
			return false
		}
		for key, value := range input.Params {
			switch key {
			case "session_id":
			case "profile":
				if string(value) != `"default"` {
					return false
				}
			case "source":
				if string(value) != `"desktop"` && string(value) != `"gui"` && string(value) != `"webui"` {
					return false
				}
			case "cols":
				if string(value) != "96" {
					return false
				}
			case "defer_history", "omit_messages":
				if string(value) != "true" && string(value) != "false" {
					return false
				}
			default:
				return false
			}
		}
		return true
	case "session.create":
		// Client-supplied configuration can select capabilities or a workspace.
		for key := range input.Params {
			switch key {
			case "profile", "idempotency_key", "request_id", "client_request_id", "session_id", "draft_id", "source", "client", "fast", "service_tier":
			default:
				return false
			}
		}
		if source, ok := input.Params["source"]; ok && string(source) != `"desktop"` && string(source) != `"gui"` && string(source) != `"webui"` {
			return false
		}
		if profile, ok := input.Params["profile"]; ok && string(profile) != `"default"` {
			return false
		}
		return true
	case "prompt.submit":
		found := false
		for key, value := range input.Params {
			switch key {
			case "session_id", "submission_id", "task_id", "idempotency_key", "client_request_id", "request_id", "execution_generation", "input_id", "surface", "queued":
			case "clarify_batch":
				if string(value) != "true" && string(value) != "false" {
					return false
				}
			case "attachments":
				if string(value) != "[]" && string(value) != "null" {
					return false
				}
			case "prompt", "text":
				var prompt string
				if found || json.Unmarshal(value, &prompt) != nil {
					return false
				}
				prompt = strings.TrimSpace(prompt)
				if prompt == "" || len(prompt) > 1500 || strings.HasPrefix(prompt, "/") || strings.HasPrefix(prompt, "!") {
					return false
				}
				found = true
			default:
				return false
			}
		}
		return found
	}
	return false
}

func (w *hermesWorker) chatSocket(response http.ResponseWriter, request *http.Request, grant hermesGrant) {
	protocols := strings.Split(request.Header.Get("Sec-WebSocket-Protocol"), ",")
	if len(protocols) != 2 || strings.TrimSpace(protocols[0]) != "hermes-gateway-v1" {
		problem(response, 403, "A dashboard chat protocol is required.")
		return
	}
	offered := strings.TrimSpace(protocols[1])
	if request.Header.Get("Origin") != w.origin || (request.URL.RawQuery != "" && request.URL.RawQuery != "native_dial=browser" && request.URL.RawQuery != "profile=default&native_dial=browser" && request.URL.RawQuery != "native_dial=browser&profile=default") || !hermesGatewayProtocol.MatchString(offered) {
		problem(response, 403, "A dashboard chat ticket is required.")
		return
	}
	server := websocket.Server{
		Handshake: func(config *websocket.Config, _ *http.Request) error {
			config.Protocol = []string{"hermes-gateway-v1"}
			return nil
		},
		Handler: websocket.Handler(func(conn *websocket.Conn) {
			_ = conn.SetDeadline(grant.expires)
			conn.MaxPayloadBytes = 16 << 10
			ctx, cancel := context.WithDeadline(request.Context(), grant.expires)
			defer cancel()
			cmd := exec.CommandContext(ctx, w.runtime.path, "--context", w.runtime.context, "exec", "--interactive", "--user=10000:10000",
				hermesName(grant.deployment), "/opt/hermes/.venv/bin/python", "-c", hermesSocketRelay)
			in, err := cmd.StdinPipe()
			if err != nil {
				return
			}
			defer in.Close()
			out, err := cmd.StdoutPipe()
			if err != nil {
				return
			}
			defer out.Close()
			if cmd.Start() != nil {
				return
			}
			defer func() {
				cancel()
				_ = cmd.Wait()
			}()
			if _, err := io.WriteString(in, offered+"\n"); err != nil {
				return
			}
			scanner := bufio.NewScanner(out)
			scanner.Buffer(make([]byte, 8192), 2<<20)
			if !scanner.Scan() || scanner.Text() != "{}" {
				return
			}
			denied := make(chan string, 16)
			replies := make(chan string)
			go func() {
				defer close(replies)
				for scanner.Scan() {
					select {
					case replies <- scanner.Text():
					case <-ctx.Done():
						return
					}
				}
			}()
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					var frame string
					if websocket.Message.Receive(conn, &frame) != nil {
						return
					}
					var rpc hermesChatRPC
					if json.Unmarshal([]byte(frame), &rpc) != nil {
						return
					}
					if !allowHermesRPC(rpc) {
						if len(rpc.ID) > 0 && len(rpc.ID) <= 128 {
							deniedReply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": -32601, "message": "Unavailable in text-only QA chat."}})
							select {
							case denied <- string(deniedReply):
							case <-ctx.Done():
								return
							}
						}
						continue
					}
					if rpc.Method == "prompt.submit" {
						delete(rpc.Params, "clarify_batch")
					}
					if rpc.Method == "session.resume" {
						// Browser layout hints do not belong to the gateway resume request.
						delete(rpc.Params, "cols")
						delete(rpc.Params, "defer_history")
					}
					payload, err := json.Marshal(rpc)
					if err != nil {
						return
					}
					if _, err := in.Write(append(payload, '\n')); err != nil {
						return
					}
				}
			}()
			for {
				var message string
				select {
				case <-done:
					return
				case <-ctx.Done():
					return
				case reply, ok := <-replies:
					if !ok {
						return
					}
					message = reply
				case message = <-denied:
				}
				if websocket.Message.Send(conn, message) != nil {
					return
				}
			}
		}),
	}
	server.ServeHTTP(response, request)
}
