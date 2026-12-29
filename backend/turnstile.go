package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type turnstileConfig struct {
	siteKey string
	secret  string
	testing bool
}

func configureTurnstile(origin string) (*turnstileConfig, error) {
	siteKey := os.Getenv("DOCKBENCH_TURNSTILE_SITE_KEY")
	secret := os.Getenv("DOCKBENCH_TURNSTILE_SECRET")
	if os.Getenv("DOCKBENCH_TURNSTILE_LOCAL_TEST") == "1" {
		if origin != "" || siteKey != "" || secret != "" {
			return nil, errors.New("Turnstile test mode requires a loopback instance without production widget keys")
		}
		// Cloudflare's public dummy pair works only with dummy test tokens.
		return &turnstileConfig{siteKey: "1x00000000000000000000AA", secret: "1x0000000000000000000000000000000AA", testing: true}, nil
	}
	if siteKey == "" && secret == "" {
		return nil, nil
	}
	if siteKey == "" || secret == "" || origin == "" {
		return nil, errors.New("Turnstile requires both widget keys and the SumoPod HTTPS origin")
	}
	return &turnstileConfig{siteKey: siteKey, secret: secret}, nil
}

func (config *turnstileConfig) verify(w http.ResponseWriter, r *http.Request, token, action string) bool {
	if token == "" || len(token) > 2048 {
		problem(w, 400, "Complete security verification before continuing.")
		return false
	}
	if config.testing && token != "XXXX.DUMMY.TOKEN.XXXX" {
		problem(w, 400, "Security verification failed. Try again.")
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	payload := url.Values{"secret": {config.secret}, "response": {token}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(payload.Encode()))
	if err != nil {
		problem(w, 502, "Security verification is unavailable. Try again.")
		return false
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		problem(w, 502, "Security verification is unavailable. Try again.")
		return false
	}
	defer response.Body.Close()
	var result struct {
		Success  bool   `json:"success"`
		Hostname string `json:"hostname"`
		Action   string `json:"action"`
	}
	if response.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&result) != nil {
		problem(w, 502, "Security verification is unavailable. Try again.")
		return false
	}
	hostname := r.Host
	if host, _, err := net.SplitHostPort(r.Host); err == nil {
		hostname = host
	}
	if !result.Success || (!config.testing && (result.Hostname != hostname || result.Action != action)) {
		problem(w, 400, "Security verification failed. Try again.")
		return false
	}
	return true
}
