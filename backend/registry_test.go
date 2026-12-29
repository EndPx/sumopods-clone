package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParsePublicImageReference(t *testing.T) {
	valid := []struct {
		ref              string
		host, repository string
		tag, digest      string
	}{
		{"docker.io/traefik/whoami:v1.11.0", "docker.io", "traefik/whoami", "v1.11.0", ""},
		{"docker.io/library/httpd:alpine", "docker.io", "library/httpd", "alpine", ""},
		{"ghcr.io/owner/app:sha-abc_1", "ghcr.io", "owner/app", "sha-abc_1", ""},
		{"quay.io/org/image@sha256:" + strings.Repeat("a", 64), "quay.io", "org/image", "", "sha256:" + strings.Repeat("a", 64)},
		{"docker.io/org/sub/image:latest", "docker.io", "org/sub/image", "latest", ""},
	}
	for _, test := range valid {
		ref, err := parsePublicImageReference(test.ref)
		if err != nil {
			t.Fatalf("expected %q to parse: %v", test.ref, err)
		}
		if ref.Host != test.host || ref.Repository != test.repository || ref.Tag != test.tag || ref.Digest != test.digest {
			t.Fatalf("unexpected parse for %q: %+v", test.ref, ref)
		}
	}
	invalid := []string{
		"",
		"docker.io/traefik/whoami",
		"docker.io/traefik/whoami:bad tag",
		"docker.io/Traefik/whoami:v1",
		"docker.io/traefik/whoami@sha256:short",
		"docker.io/traefik/whoami:v1@sha256:" + strings.Repeat("a", 64),
		"example.com/org/image:v1",
		"ghcr.io/owner/repo",
		"ghcr.io/owner/repo:",
		"docker.io/../evil:latest",
		"http://docker.io/org/image:v1",
		" docker.io/org/image:v1",
	}
	for _, ref := range invalid {
		if _, err := parsePublicImageReference(ref); err == nil {
			t.Fatalf("expected %q to be rejected", ref)
		}
	}
}

func TestPublicImageReferencePinnedOnly(t *testing.T) {
	if _, err := parsePinnedPublicImageReference("docker.io/org/app:v1"); err == nil {
		t.Fatal("tag-only reference must not be accepted as pinned")
	}
	if _, err := parsePinnedPublicImageReference("docker.io/org/app@sha256:" + strings.Repeat("a", 64)); err != nil {
		t.Fatalf("pinned reference rejected: %v", err)
	}
}

type fakeRegistry struct {
	responses map[string][]byte
	headers   map[string]string
	config    []byte
	status    map[string]int
}

func newFakeRegistry(t *testing.T, manifest []byte, config []byte) (*httptest.Server, *fakeRegistry) {
	t.Helper()
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	manifestDigest := digest(manifest)
	configDigest := digest(config)
	fake := &fakeRegistry{responses: map[string][]byte{}, headers: map[string]string{}, status: map[string]int{}}
	fake.responses["/token"] = []byte(`{"token":"test-token"}`)
	fake.responses["/v2/org/app/manifests/latest"] = manifest
	fake.responses["/v2/org/app/manifests/"+manifestDigest] = manifest
	fake.headers["/v2/org/app/manifests/latest"] = "application/vnd.docker.distribution.manifest.v2+json"
	fake.headers["/v2/org/app/manifests/"+manifestDigest] = "application/vnd.docker.distribution.manifest.v2+json"
	fake.responses["/v2/org/app/blobs/"+configDigest] = config
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, ok := fake.status[r.URL.Path]; ok {
			w.WriteHeader(status)
			return
		}
		body, ok := fake.responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if header := fake.headers[r.URL.Path]; header != "" {
			w.Header().Set("Content-Type", header)
		}
		w.Write(body)
	}))
	t.Cleanup(server.Close)
	fake.responses["/v2/org/app/manifests/"+configDigest] = config
	_ = manifestDigest
	return server, fake
}

func manifestFor(configDigest string, layerSize int64, layers int) []byte {
	items := make([]map[string]any, 0, layers)
	for i := 0; i < layers; i++ {
		items = append(items, map[string]any{
			"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip",
			"digest":    "sha256:" + strings.Repeat(string(rune('a'+i)), 64),
			"size":      layerSize,
		})
	}
	payload := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.docker.distribution.manifest.v2+json",
		"config": map[string]any{
			"mediaType": "application/vnd.docker.container.image.v1+json",
			"digest":    configDigest,
			"size":      len(configDigest),
		},
		"layers": items,
	}
	data, _ := json.Marshal(payload)
	return data
}

func testRegistryClient(server *httptest.Server) *registryClient {
	client := newRegistryClient(defaultImageMaxBytes, defaultImageMaxLayers)
	client.endpoints = map[string]registryEndpoint{
		"docker.io": {Registry: server.URL + "/v2/", Auth: server.URL + "/token", Service: "registry.docker.io"},
	}
	return client
}

func TestRegistryResolvePinDigest(t *testing.T) {
	config := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
	configDigest := sha256.Sum256(config)
	configHex := "sha256:" + hex.EncodeToString(configDigest[:])
	manifest := manifestFor(configHex, 1024, 2)
	server, _ := newFakeRegistry(t, manifest, config)
	ref, _ := parsePublicImageReference("docker.io/org/app:latest")
	resolved, err := testRegistryClient(server).Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	sum := sha256.Sum256(manifest)
	want := "docker.io/org/app@sha256:" + hex.EncodeToString(sum[:])
	if resolved.Ref != want {
		t.Fatalf("got %q want %q", resolved.Ref, want)
	}
	if resolved.Layers != 2 || resolved.Size != 2048+71 {
		t.Fatalf("unexpected size: %+v", resolved)
	}
}

func TestRegistryResolveIndexSelectsAMD64(t *testing.T) {
	amdConfig := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
	armConfig := []byte(`{"architecture":"arm64","os":"linux","config":{}}`)
	amdDigest := sha256.Sum256(amdConfig)
	armDigest := sha256.Sum256(armConfig)
	amdManifest := manifestFor("sha256:"+hex.EncodeToString(amdDigest[:]), 1024, 1)
	armManifest := manifestFor("sha256:"+hex.EncodeToString(armDigest[:]), 1024, 1)
	amdSum := sha256.Sum256(amdManifest)
	armSum := sha256.Sum256(armManifest)
	index := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:" + hex.EncodeToString(armSum[:]), "size": len(armManifest), "platform": map[string]string{"os": "linux", "architecture": "arm64"}},
			{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:" + hex.EncodeToString(amdSum[:]), "size": len(amdManifest), "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
		},
	}
	indexBody, _ := json.Marshal(index)
	server, fake := newFakeRegistry(t, indexBody, amdConfig)
	fake.responses["/v2/org/app/manifests/sha256:"+hex.EncodeToString(amdSum[:])] = amdManifest
	fake.responses["/v2/org/app/manifests/sha256:"+hex.EncodeToString(armSum[:])] = armManifest
	fake.responses["/v2/org/app/blobs/sha256:"+hex.EncodeToString(armDigest[:])] = armConfig
	ref, _ := parsePublicImageReference("docker.io/org/app:latest")
	resolved, err := testRegistryClient(server).Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if resolved.Digest != "sha256:"+hex.EncodeToString(amdSum[:]) {
		t.Fatalf("expected amd64 manifest digest, got %q", resolved.Digest)
	}
}

func TestRegistryResolveRejectsLimitsAndVolumes(t *testing.T) {
	configDigest := func(config []byte) string {
		sum := sha256.Sum256(config)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	t.Run("oversize", func(t *testing.T) {
		config := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
		manifest := manifestFor(configDigest(config), 1<<30, 1)
		server, _ := newFakeRegistry(t, manifest, config)
		ref, _ := parsePublicImageReference("docker.io/org/app:latest")
		_, err := testRegistryClient(server).Resolve(context.Background(), ref)
		var resolveErr *imageResolveError
		if !errors.As(err, &resolveErr) || resolveErr.Status != 413 || resolveErr.Code != "IMAGE_TOO_LARGE" {
			t.Fatalf("expected size error, got %v", err)
		}
	})
	t.Run("layers", func(t *testing.T) {
		config := []byte(`{"architecture":"amd64","os":"linux","config":{}}`)
		manifest := manifestFor(configDigest(config), 1, 31)
		server, _ := newFakeRegistry(t, manifest, config)
		ref, _ := parsePublicImageReference("docker.io/org/app:latest")
		_, err := testRegistryClient(server).Resolve(context.Background(), ref)
		var resolveErr *imageResolveError
		if !errors.As(err, &resolveErr) || resolveErr.Status != 413 {
			t.Fatalf("expected layer error, got %v", err)
		}
	})
	t.Run("volumes", func(t *testing.T) {
		config := []byte(`{"architecture":"amd64","os":"linux","config":{"Volumes":{"/data":{}}}}`)
		manifest := manifestFor(configDigest(config), 1, 1)
		server, _ := newFakeRegistry(t, manifest, config)
		ref, _ := parsePublicImageReference("docker.io/org/app:latest")
		_, err := testRegistryClient(server).Resolve(context.Background(), ref)
		var resolveErr *imageResolveError
		if !errors.As(err, &resolveErr) || resolveErr.Code != "IMAGE_UNSUPPORTED" {
			t.Fatalf("expected unsupported error, got %v", err)
		}
	})
	t.Run("platform", func(t *testing.T) {
		config := []byte(`{"architecture":"arm64","os":"linux","config":{}}`)
		manifest := manifestFor(configDigest(config), 1, 1)
		server, _ := newFakeRegistry(t, manifest, config)
		ref, _ := parsePublicImageReference("docker.io/org/app:latest")
		_, err := testRegistryClient(server).Resolve(context.Background(), ref)
		var resolveErr *imageResolveError
		if !errors.As(err, &resolveErr) || resolveErr.Code != "IMAGE_UNSUPPORTED" {
			t.Fatalf("expected platform error, got %v", err)
		}
	})
}
