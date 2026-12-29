package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

const hermesChatModel = "workers-granite"
const hermesChatAPI = "https://sumopod-review.endpx.workers.dev/v1/chat/completions"

type hermesProvider struct{ key string }

func configureHermesProvider() (*hermesProvider, error) {
	key := os.Getenv("SUMOPOD_HERMES_INFERENCE_KEY")
	if key == "" {
		return nil, nil
	}
	if len(key) < 24 || strings.ContainsAny(key, " \r\n") {
		return nil, errors.New("invalid Hermes inference credential")
	}
	return &hermesProvider{key: key}, nil
}

const hermesChatConfig = `webapp:
  enabled: true
  host: 127.0.0.1
  port: 9119
model:
  provider: custom
  default: workers-granite
  base_url: http://127.0.0.1:9127/v1
  api_mode: chat_completions
  api_key: local-provider
  context_length: 65536
platform_toolsets:
  cli: []
  webapp: []
  api_server: []
skills:
  enabled: []
plugins:
  enabled: []
`

const hermesChatEntry = `import os
from pathlib import Path
import sys
config = Path("/opt/data/config.yaml")
if not config.exists():
    config.write_text(sys.argv[1])
os.execv("/opt/hermes/.venv/bin/hermes", ["hermes", "gateway", "run", "--no-supervise", "--external-supervisor", "--listen", "127.0.0.1:9119"])`

// Provider requests travel over this one supervised docker exec stream. The
// sandbox stays network=none and the upstream key never enters the sandbox.
const hermesProviderBridge = `import http.server,json,os,sys

def write_line(payload):
    pending = memoryview(payload + b"\n")
    while pending:
        count = os.write(1, pending[:32768])
        if count <= 0:
            raise EOFError()
        pending = pending[count:]

class Provider(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def send_json(self, status, data):
        body = json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/v1/models":
            self.send_json(200, {"object":"list","data":[{"id":"workers-granite","object":"model"}]})
        else:
            self.send_error(404)

    def do_POST(self):
        size = int(self.headers.get("Content-Length", 0))
        if self.path != "/v1/chat/completions" or not 0 < size <= 131072:
            self.send_error(400)
            return
        request = json.loads(self.rfile.read(size))
        write_line(json.dumps(request).encode())
        result = json.loads(sys.stdin.buffer.readline(262144))
        if result.get("error"):
            self.send_json(502, result)
            return
        if not request.get("stream"):
            self.send_json(200, result)
            return
        choice = result["choices"][0]
        parts = [
            {"delta":{"role":"assistant","content":choice["message"]["content"]},"finish_reason":None},
            {"delta":{},"finish_reason":choice.get("finish_reason") or "stop"},
        ]
        chunks = []
        for part in parts:
            chunk = {k:result[k] for k in ("id","created","model") if k in result}
            chunk["object"] = "chat.completion.chunk"
            chunk["choices"] = [dict(part,index=0)]
            chunks.append("data: " + json.dumps(chunk) + "\n\n")
        body = ("".join(chunks) + "data: [DONE]\n\n").encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

server = http.server.HTTPServer(("127.0.0.1",9127),Provider)
write_line(b'{"ready":true}')
server.serve_forever()
`

func (p *hermesProvider) complete(ctx context.Context, raw []byte) json.RawMessage {
	failed := json.RawMessage(`{"error":{"message":"The Hermes QA provider is unavailable for this request."}}`)
	var input completionInput
	if json.Unmarshal(raw, &input) != nil || input.Model != hermesChatModel {
		return failed
	}
	// Only plain conversation goes to the reviewer API. Hermes supplies its
	// own long system context, which the reviewer endpoint does not accept.
	messages := make([]chatMessage, 0, len(input.Messages)+1)
	messages = append(messages, chatMessage{Role: "system", Content: "Answer plainly as Hermes in this private SumoPod text-only QA chat."})
	for _, message := range input.Messages {
		switch message.Role {
		case "system", "developer":
		case "user", "assistant":
			messages = append(messages, message)
		default:
			return failed
		}
	}
	if !validMessages(messages) {
		return failed
	}
	input.Messages, input.Stream = messages, false
	payload, err := json.Marshal(input)
	if err != nil {
		return failed
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hermesChatAPI, bytes.NewReader(payload))
	if err != nil {
		return failed
	}
	req.Header.Set("Authorization", "Bearer "+p.key)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return failed
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil || res.StatusCode != 200 || !json.Valid(body) {
		return failed
	}
	return body
}

func (h *hermesRuntime) startProvider(ctx context.Context, name string) error {
	cmd := exec.Command(h.path, "--context", h.context, "exec", "--interactive",
		"--user=10000:10000", name, "/opt/hermes/.venv/bin/python", "-c", hermesProviderBridge)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return err
	}
	ready := make(chan bool, 1)
	go func() {
		defer cmd.Wait()
		defer in.Close()
		scanner := bufio.NewScanner(out)
		scanner.Buffer(make([]byte, 8192), 262144)
		ok := scanner.Scan() && scanner.Text() == `{"ready":true}`
		ready <- ok
		if !ok {
			return
		}
		for scanner.Scan() {
			answer := h.provider.complete(context.Background(), scanner.Bytes())
			if _, err := in.Write(append(answer, '\n')); err != nil {
				return
			}
		}
		log.Print("Hermes provider relay closed")
	}()
	select {
	case ok := <-ready:
		if ok {
			return nil
		}
	case <-ctx.Done():
		_ = cmd.Process.Kill()
	}
	return errors.New("Hermes provider relay did not become ready")
}
