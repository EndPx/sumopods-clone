package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

const demoImage = "dockbench-field-notes:local"
const demoLabel = "io.dockbench.template=field-notes"

var imageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var rootlessDocker = regexp.MustCompile(`^unix:///run/user/[1-9][0-9]*/docker\.sock$`)

type containerRuntime struct {
	path, context, image string
	lifecycle            sync.Mutex
}

func newContainerRuntime(ctx context.Context, name, pinned string, public bool) (*containerRuntime, error) {
	path, err := exec.LookPath("docker")
	if err != nil {
		return nil, err
	}
	runtime := &containerRuntime{path: path, context: name}
	endpoint, err := runtime.command(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}", name)
	if err != nil {
		return nil, err
	}
	host := strings.TrimSpace(string(endpoint))
	if public || rootlessDocker.MatchString(host) {
		if !rootlessDocker.MatchString(host) || !imageID.MatchString(pinned) {
			return nil, errors.New("isolated Docker runtime requires a rootless socket and a pinned image ID")
		}
		info, err := runtime.command(ctx, "info", "--format", "{{json .}}")
		var limits struct {
			SecurityOptions                                []string
			CgroupVersion                                  string
			MemoryLimit, SwapLimit, CpuCfsQuota, PidsLimit bool
		}
		if err != nil || json.Unmarshal(info, &limits) != nil ||
			!strings.Contains(strings.Join(limits.SecurityOptions, ","), "name=rootless") ||
			limits.CgroupVersion != "2" || !limits.MemoryLimit || !limits.SwapLimit || !limits.CpuCfsQuota || !limits.PidsLimit {
			return nil, errors.New("rootless Docker requires cgroup v2 and enforceable memory, swap, CPU, and PID limits")
		}
	} else {
		switch host {
		case "npipe:////./pipe/dockerDesktopLinuxEngine", "npipe:////./pipe/docker_engine", "unix:///var/run/docker.sock":
		default:
			return nil, errors.New("a supported local Docker context is required")
		}
	}
	ref := demoImage
	if pinned != "" {
		ref = pinned
	}
	output, err := runtime.command(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	runtime.image = strings.TrimSpace(string(output))
	if err != nil || !imageID.MatchString(runtime.image) {
		return nil, errors.New("build the local Field Notes image before enabling Docker")
	}
	return runtime, nil
}

func (d *containerRuntime) command(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, d.path, append([]string{"--context", d.context}, args...)...).Output()
}

func containerName(id string) string { return "dockbench-field-notes-" + id }

func (d *containerRuntime) running(ctx context.Context) (map[string]bool, error) {
	output, err := d.command(ctx, "ps", "--filter", "label="+demoLabel, "--format", "{{.Names}}")
	running := make(map[string]bool)
	for _, name := range strings.Fields(string(output)) {
		running[name] = true
	}
	return running, err
}

func (d *containerRuntime) start(ctx context.Context, name string) error {
	_, err := d.command(ctx, "run", "--detach", "--rm", "--pull=never", "--name", name, "--label", demoLabel,
		"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--memory=32m", "--memory-swap=32m", "--cpus=0.25", "--pids-limit=32", "--log-driver=local", "--log-opt=max-size=1m",
		"--log-opt=max-file=1", "--log-opt=compress=false", d.image, "serve-demo")
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 8; attempt++ {
		if _, err = d.preview(ctx, name); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return err
}

func (d *containerRuntime) preview(ctx context.Context, name string) ([]byte, error) {
	return d.command(ctx, "exec", name, "/field-notes", "preview")
}
