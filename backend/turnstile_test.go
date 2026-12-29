package main

import "testing"

func TestTurnstileLocalTestConfig(t *testing.T) {
	t.Setenv("DOCKBENCH_TURNSTILE_SITE_KEY", "")
	t.Setenv("DOCKBENCH_TURNSTILE_SECRET", "")
	t.Setenv("DOCKBENCH_TURNSTILE_LOCAL_TEST", "1")
	if config, err := configureTurnstile(""); err != nil || config == nil || !config.testing {
		t.Fatalf("expected a loopback test widget: %v", err)
	}
	if _, err := configureTurnstile("https://dockbench.example.test"); err == nil {
		t.Fatal("expected Turnstile test mode on a public origin to be rejected")
	}
}
