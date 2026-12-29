package main

import (
	"strings"
	"testing"
)

func TestImageRepoDigestMatches(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	refs := map[string]publicImageRef{
		"docker.io/traefik/whoami": {Host: "docker.io", Repository: "traefik/whoami", Digest: digest},
		"docker.io/library/nginx":  {Host: "docker.io", Repository: "library/nginx", Digest: digest},
		"ghcr.io/owner/app":        {Host: "ghcr.io", Repository: "owner/app", Digest: digest},
	}
	cases := []struct {
		ref  string
		item string
		want bool
	}{
		{"docker.io/traefik/whoami", "traefik/whoami@" + digest, true},
		{"docker.io/traefik/whoami", "docker.io/traefik/whoami@" + digest, true},
		{"docker.io/traefik/whoami", "evil.test/traefik/whoami@" + digest, false},
		{"docker.io/traefik/whoami", "traefik/whoami@sha256:" + strings.Repeat("b", 64), false},
		{"docker.io/library/nginx", "nginx@" + digest, true},
		{"docker.io/library/nginx", "docker.io/library/nginx@" + digest, true},
		{"docker.io/library/nginx", "library/nginx@" + digest, true},
		{"ghcr.io/owner/app", "ghcr.io/owner/app@" + digest, true},
		{"ghcr.io/owner/app", "docker.io/owner/app@" + digest, false},
		{"ghcr.io/owner/app", "owner/app@" + digest, false},
	}
	for _, test := range cases {
		if got := imageRepoDigestMatches(test.item, refs[test.ref]); got != test.want {
			t.Fatalf("imageRepoDigestMatches(%q, %q) = %v, want %v", test.item, test.ref, got, test.want)
		}
	}
}

func TestWorkloadClientEndpointsStaySeparate(t *testing.T) {
	token := strings.Repeat("a", 64)
	gateway := strings.Repeat("b", 32)
	const app = "https://dockbench-public-qa.endpx.workers.dev"
	if _, err := newWorkloadClient(
		"https://8390-stage.instabox.tech", "https://8391-stage.instabox.tech",
		token, gateway, app, "", true,
	); err != nil {
		t.Fatalf("distinct control and preview hosts on the staging provider should be accepted: %v", err)
	}
	if _, err := newWorkloadClient(
		"https://stage-app.instabox.tech", "https://stage-app.instabox.tech",
		token, gateway, app, "", true,
	); err == nil {
		t.Fatal("control and preview must not share a host")
	}
	if _, err := newWorkloadClient(
		"https://stage-control.instabox.tech", "https://dockbench-public-qa.endpx.workers.dev",
		token, gateway, app, "", true,
	); err == nil {
		t.Fatal("preview must not share the website origin")
	}
	if _, err := newWorkloadClient(
		"https://stage-control.instabox.tech", "https://other-app.endpx.workers.dev",
		token, gateway, app, "", true,
	); err == nil {
		t.Fatal("preview must live on a separate registrable domain from the website")
	}
}
