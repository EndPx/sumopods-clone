package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	defaultImageMaxBytes  int64 = 512 << 20
	defaultImageMaxLayers       = 30
	registryManifestLimit int64 = 1 << 20
	registryConfigLimit   int64 = 1 << 20
)

var publicImagePattern = regexp.MustCompile(`^(docker\.io|ghcr\.io|quay\.io)/[a-z0-9]+(?:[._-]+[a-z0-9]+)*(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}|@sha256:[a-f0-9]{64})$`)
var pinnedImagePattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var workloadKeyPattern = regexp.MustCompile(`^[a-f0-9]{48}$`)
var imageAccountPattern = regexp.MustCompile(`^[a-f0-9]{48}$`)
var imageTagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
var imageDigestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var repositoryComponentPattern = regexp.MustCompile(`^[a-z0-9]+(?:[._-]+[a-z0-9]+)*$`)

var allowedImageHosts = map[string]bool{"docker.io": true, "ghcr.io": true, "quay.io": true}

type publicImageRef struct {
	Host       string
	Repository string
	Tag        string
	Digest     string
}

func (r publicImageRef) String() string {
	if r.Digest != "" {
		return r.Host + "/" + r.Repository + "@" + r.Digest
	}
	return r.Host + "/" + r.Repository + ":" + r.Tag
}

func (r publicImageRef) Pinned(digest string) string {
	return r.Host + "/" + r.Repository + "@" + digest
}

func parsePublicImageReference(ref string) (publicImageRef, error) {
	var parsed publicImageRef
	if len(ref) == 0 || len(ref) > 255 || ref != strings.TrimSpace(ref) || strings.ContainsAny(ref, "\r\n\t ") {
		return parsed, errors.New("invalid image reference")
	}
	rest := ref
	digest := ""
	if index := strings.IndexByte(rest, '@'); index >= 0 {
		if strings.IndexByte(rest[index+1:], '@') >= 0 {
			return parsed, errors.New("invalid image digest")
		}
		digest = rest[index+1:]
		rest = rest[:index]
	}
	tag := ""
	lastSlash := strings.LastIndexByte(rest, '/')
	if colon := strings.LastIndexByte(rest, ':'); colon > lastSlash {
		tag = rest[colon+1:]
		rest = rest[:colon]
	}
	if digest != "" {
		if tag != "" || !imageDigestPattern.MatchString(digest) {
			return parsed, errors.New("invalid image digest")
		}
	} else if !imageTagPattern.MatchString(tag) {
		return parsed, errors.New("invalid image tag")
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || !allowedImageHosts[parts[0]] {
		return parsed, errors.New("image must come from docker.io, ghcr.io or quay.io")
	}
	parsed.Host = parts[0]
	for _, component := range parts[1:] {
		if len(component) > 128 || !repositoryComponentPattern.MatchString(component) {
			return parsed, errors.New("invalid image repository")
		}
	}
	parsed.Repository = strings.Join(parts[1:], "/")
	if len(parsed.Host)+1+len(parsed.Repository)+1+max(len(parsed.Tag), len(parsed.Digest)) > 255 {
		return parsed, errors.New("image reference too long")
	}
	parsed.Tag, parsed.Digest = tag, digest
	return parsed, nil
}

func parsePinnedPublicImageReference(ref string) (publicImageRef, error) {
	parsed, err := parsePublicImageReference(ref)
	if err != nil || parsed.Digest == "" || parsed.Tag != "" {
		return publicImageRef{}, errors.New("public image must be pinned by sha256 digest")
	}
	return parsed, nil
}

type imageResolveError struct {
	Status  int
	Code    string
	Message string
}

func (e *imageResolveError) Error() string { return e.Message }

func resolveProblem(status int, code, message string) error {
	return &imageResolveError{Status: status, Code: code, Message: message}
}

type registryEndpoint struct {
	Registry string
	Auth     string
	Service  string
}

var defaultRegistryEndpoints = map[string]registryEndpoint{
	"docker.io": {Registry: "https://registry-1.docker.io/v2/", Auth: "https://auth.docker.io/token", Service: "registry.docker.io"},
	"ghcr.io":   {Registry: "https://ghcr.io/v2/", Auth: "https://ghcr.io/token", Service: "ghcr.io"},
	"quay.io":   {Registry: "https://quay.io/v2/", Auth: "https://quay.io/v2/auth", Service: "quay.io"},
}

type registryClient struct {
	httpClient *http.Client
	endpoints  map[string]registryEndpoint
	maxBytes   int64
	maxLayers  int
}

func newRegistryClient(maxBytes int64, maxLayers int) *registryClient {
	if maxBytes <= 0 {
		maxBytes = defaultImageMaxBytes
	}
	if maxLayers <= 0 {
		maxLayers = defaultImageMaxLayers
	}
	return &registryClient{
		httpClient: &http.Client{
			Timeout: 25 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 4 {
					return errors.New("too many registry redirects")
				}
				if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
					return errors.New("unsupported registry redirect")
				}
				return nil
			},
		},
		endpoints: defaultRegistryEndpoints,
		maxBytes:  maxBytes,
		maxLayers: maxLayers,
	}
}

type resolvedImage struct {
	Ref        string
	Host       string
	Repository string
	Digest     string
	Layers     int
	Size       int64
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type imageManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Config        ociDescriptor   `json:"config"`
	Layers        []ociDescriptor `json:"layers"`
	Manifests     []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
		Platform  struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant"`
		} `json:"platform"`
	} `json:"manifests"`
}

func (c *registryClient) Resolve(ctx context.Context, ref publicImageRef) (resolvedImage, error) {
	ep, ok := c.endpoints[ref.Host]
	if !ok {
		return resolvedImage{}, resolveProblem(400, "INVALID_IMAGE", "Use a public image from docker.io, ghcr.io, or quay.io.")
	}
	token, err := c.token(ctx, ep, ref.Repository)
	if err != nil {
		return resolvedImage{}, err
	}
	reference := ref.Tag
	if ref.Digest != "" {
		reference = ref.Digest
	}
	body, digest, mediaType, err := c.fetchManifest(ctx, ep, ref.Repository, reference, token)
	if err != nil {
		return resolvedImage{}, err
	}
	manifestDigest := digest
	var doc imageManifest
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	if err := decoder.Decode(&doc); err != nil {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image manifest is not supported.")
	}
	isIndex := len(doc.Manifests) > 0 || strings.Contains(mediaType, "manifest.list") || strings.Contains(mediaType, "image.index") || strings.Contains(doc.MediaType, "manifest.list") || strings.Contains(doc.MediaType, "image.index")
	if isIndex {
		if len(doc.Manifests) == 0 {
			return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image manifest is not supported.")
		}
		selected := ""
		for _, candidate := range doc.Manifests {
			if candidate.Platform.OS == "linux" && candidate.Platform.Architecture == "amd64" && candidate.Platform.Variant == "" {
				if !imageDigestPattern.MatchString(candidate.Digest) {
					return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image manifest is not supported.")
				}
				selected = candidate.Digest
				break
			}
		}
		if selected == "" {
			return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Only linux/amd64 images are supported.")
		}
		body, digest, mediaType, err = c.fetchManifest(ctx, ep, ref.Repository, selected, token)
		if err != nil {
			return resolvedImage{}, err
		}
		if digest != selected {
			return resolvedImage{}, resolveProblem(502, "REGISTRY_UNAVAILABLE", "Registry manifest digest verification failed.")
		}
		manifestDigest = digest
		doc = imageManifest{}
		if err := json.NewDecoder(strings.NewReader(string(body))).Decode(&doc); err != nil {
			return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image manifest is not supported.")
		}
		if len(doc.Manifests) > 0 {
			return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Nested image indexes are not supported.")
		}
	}
	if doc.SchemaVersion != 2 || doc.Config.Digest == "" {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image manifest is not supported.")
	}
	if !imageDigestPattern.MatchString(doc.Config.Digest) {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image manifest is not supported.")
	}
	if doc.Config.Size < 0 || doc.Config.Size > registryConfigLimit {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image configuration is not supported.")
	}
	if len(doc.Layers) > c.maxLayers {
		return resolvedImage{}, resolveProblem(413, "IMAGE_TOO_LARGE", fmt.Sprintf("Image exceeds the %d layer limit.", c.maxLayers))
	}
	var total int64
	for _, layer := range doc.Layers {
		if !imageDigestPattern.MatchString(layer.Digest) || layer.Size < 0 {
			return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image layers are not supported.")
		}
		lowerType := strings.ToLower(layer.MediaType)
		if strings.Contains(lowerType, "foreign") || strings.Contains(lowerType, "nondistributable") {
			return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Non-distributable image layers are not supported.")
		}
		if total > c.maxBytes-layer.Size {
			return resolvedImage{}, resolveProblem(413, "IMAGE_TOO_LARGE", fmt.Sprintf("Image exceeds the %d MiB size limit.", c.maxBytes>>20))
		}
		total += layer.Size
	}
	if total+doc.Config.Size > c.maxBytes {
		return resolvedImage{}, resolveProblem(413, "IMAGE_TOO_LARGE", fmt.Sprintf("Image exceeds the %d MiB size limit.", c.maxBytes>>20))
	}
	config, err := c.fetchConfig(ctx, ep, ref.Repository, doc.Config.Digest, token)
	if err != nil {
		return resolvedImage{}, err
	}
	var configDoc struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Config       struct {
			Volumes map[string]json.RawMessage `json:"Volumes"`
		} `json:"config"`
	}
	if err := json.Unmarshal(config, &configDoc); err != nil {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image configuration is not supported.")
	}
	if configDoc.OS != "linux" || configDoc.Architecture != "amd64" {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Only linux/amd64 images are supported.")
	}
	if len(configDoc.Config.Volumes) > 0 {
		return resolvedImage{}, resolveProblem(400, "IMAGE_UNSUPPORTED", "Images that declare volumes are not supported.")
	}
	return resolvedImage{
		Ref:        ref.Pinned(manifestDigest),
		Host:       ref.Host,
		Repository: ref.Repository,
		Digest:     manifestDigest,
		Layers:     len(doc.Layers),
		Size:       total + doc.Config.Size,
	}, nil
}

func (c *registryClient) token(ctx context.Context, ep registryEndpoint, repository string) (string, error) {
	u, err := url.Parse(ep.Auth)
	if err != nil {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	query := u.Query()
	query.Set("service", ep.Service)
	query.Set("scope", "repository:"+repository+":pull")
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.httpClient.Do(req)
	if err != nil {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return "", resolveProblem(400, "IMAGE_NOT_FOUND", "Image was not found or is not public.")
	}
	if res.StatusCode != http.StatusOK {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	var payload struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	value := payload.Token
	if value == "" {
		value = payload.AccessToken
	}
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	return value, nil
}

func (c *registryClient) fetchManifest(ctx context.Context, ep registryEndpoint, repository, reference, token string) ([]byte, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.Registry+repository+"/manifests/"+reference, nil)
	if err != nil {
		return nil, "", "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.oci.image.index.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.v2+json",
	}, ", "))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, "", "", resolveProblem(400, "IMAGE_NOT_FOUND", "Image was not found or is not public.")
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return nil, "", "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Registry rate limit reached. Try again shortly.")
	}
	if res.StatusCode != http.StatusOK {
		return nil, "", "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, registryManifestLimit+1))
	if err != nil {
		return nil, "", "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	if int64(len(body)) > registryManifestLimit {
		return nil, "", "", resolveProblem(413, "IMAGE_TOO_LARGE", "Image manifest exceeds the supported size.")
	}
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if strings.HasPrefix(reference, "sha256:") && digest != reference {
		return nil, "", "", resolveProblem(502, "REGISTRY_UNAVAILABLE", "Registry manifest digest verification failed.")
	}
	mediaType := strings.TrimSpace(strings.Split(res.Header.Get("Content-Type"), ";")[0])
	if mediaType == "" {
		var header struct {
			MediaType string `json:"mediaType"`
		}
		if json.Unmarshal(body, &header) == nil {
			mediaType = header.MediaType
		}
	}
	return body, digest, mediaType, nil
}

func (c *registryClient) fetchConfig(ctx context.Context, ep registryEndpoint, repository, digest, token string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.Registry+repository+"/blobs/"+digest, nil)
	if err != nil {
		return nil, resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.httpClient.Do(req)
	if err != nil {
		return nil, resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, resolveProblem(400, "IMAGE_NOT_FOUND", "Image was not found or is not public.")
	}
	if res.StatusCode != http.StatusOK {
		return nil, resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, registryConfigLimit+1))
	if err != nil {
		return nil, resolveProblem(502, "REGISTRY_UNAVAILABLE", "Could not resolve image from the registry. Try again.")
	}
	if int64(len(body)) > registryConfigLimit {
		return nil, resolveProblem(400, "IMAGE_UNSUPPORTED", "Image configuration is not supported.")
	}
	sum := sha256.Sum256(body)
	if "sha256:"+hex.EncodeToString(sum[:]) != digest {
		return nil, resolveProblem(502, "REGISTRY_UNAVAILABLE", "Registry configuration digest verification failed.")
	}
	return body, nil
}

func parseBoundedEnvInt(name string, fallback, minimum, maximum int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum || value > maximum {
		return 0, fmt.Errorf("%s must be an integer from %d to %d", name, minimum, maximum)
	}
	return value, nil
}
