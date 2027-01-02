// Package taskservices manages the Docker resources for one formal check.
// Only the Runner uses the local daemon. Project processes see its private
// container network and their own filesystems.
package taskservices

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type docker struct {
	bin  string
	host string
}

func localDocker(ctx context.Context) (docker, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return docker{}, errors.New("task services runtime: host platform is unsupported")
	}
	bin, err := exec.LookPath("docker")
	if err != nil || !filepath.IsAbs(bin) {
		return docker{}, errors.New("task services runtime: Docker CLI unavailable")
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" || os.Getenv("DOCKER_CONTEXT") != "" {
		cmd := exec.CommandContext(ctx, bin, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
		cmd.Dir = "/"
		cmd.WaitDelay = time.Second
		var out commandOutput
		cmd.Stdout = &out
		if err := cmd.Run(); err != nil || out.overflow {
			return docker{}, stageError(ctx, "runtime", "unable to resolve the local Docker context")
		}
		host = strings.TrimSpace(out.String())
	}
	socket, ok := strings.CutPrefix(host, "unix://")
	if !ok || !filepath.IsAbs(socket) {
		return docker{}, errors.New("task services runtime: a supported local Docker Unix socket is required")
	}
	socket, err = filepath.EvalSymlinks(socket)
	if err != nil {
		return docker{}, errors.New("task services runtime: local Docker socket unavailable")
	}
	host = "unix://" + socket
	if !validHost(host) {
		return docker{}, errors.New("task services runtime: a supported local Docker Unix socket is required")
	}
	return docker{bin: bin, host: host}, nil
}

// DarwinDockerSockets lists the daemon endpoints allowed by the service
// runtime. The Team's macOS sandbox denies connections to these same paths
// for every member, including work on projects that do not use services.
func DarwinDockerSockets(home string) []string {
	sockets := []string{"/private/var/run/docker.sock"}
	if filepath.IsAbs(home) && home != "/" {
		sockets = append(sockets, filepath.Join(home, ".docker", "run", "docker.sock"))
	}
	return sockets
}

func validHost(host string) bool {
	socket, ok := strings.CutPrefix(host, "unix://")
	if !ok || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || strings.ContainsAny(socket, "\x00\r\n") {
		return false
	}
	if runtime.GOOS == "linux" {
		// These paths are outside the synthetic filesystem grants of Linux
		// Team processes. Darwin explicitly filters outbound Unix sockets.
		return socket == "/run/docker.sock" ||
			socket == fmt.Sprintf("/run/user/%d/docker.sock", os.Getuid())
	}
	home, err := os.UserHomeDir()
	if err == nil {
		home, _ = filepath.EvalSymlinks(home)
	}
	for _, allowed := range DarwinDockerSockets(home) {
		if socket == allowed {
			return true
		}
	}
	return false
}

func (d docker) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, d.bin, append([]string{"--host", d.host}, args...)...)
	cmd.Dir = "/"
	cmd.WaitDelay = 2 * time.Second
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_API_VERSION", "DOCKER_TLS_VERIFY", "DOCKER_TLS":
		default:
			cmd.Env = append(cmd.Env, entry)
		}
	}
	return cmd
}

type commandOutput struct {
	bytes.Buffer
	overflow bool
}

func (b *commandOutput) Write(p []byte) (int, error) {
	if remaining := 1<<20 - b.Len(); len(p) > remaining {
		b.overflow = true
		_, _ = b.Buffer.Write(p[:remaining])
	} else {
		_, _ = b.Buffer.Write(p)
	}
	return len(p), nil
}

func (d docker) call(ctx context.Context, limit time.Duration, stage, why string, in io.Reader, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := d.command(ctx, args...)
	var out commandOutput
	cmd.Stdout = &out
	cmd.Stdin = in
	if err := cmd.Run(); err != nil || out.overflow {
		return "", stageError(ctx, stage, why)
	}
	return strings.TrimSpace(out.String()), nil
}

func stageError(ctx context.Context, stage, why string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("task services %s: %w", stage, err)
	}
	return fmt.Errorf("task services %s: %s", stage, why)
}

const operationTimeout = 12 * time.Second

func (d docker) daemonID(ctx context.Context) (string, error) {
	value, err := d.call(ctx, operationTimeout, "runtime", "local Docker daemon unavailable", nil, "info", "--format", "{{json .}}")
	if err != nil {
		return "", err
	}
	var info struct {
		ID              string
		OSType          string
		ServerVersion   string
		SecurityOptions []string
	}
	if err := json.Unmarshal([]byte(value), &info); err != nil || info.ID == "" {
		return "", errors.New("task services runtime: Docker daemon identity could not be confirmed")
	}
	majorText, _, _ := strings.Cut(info.ServerVersion, ".")
	major, _ := strconv.Atoi(majorText)
	if info.OSType != "linux" || major < 28 {
		return "", errors.New("task services runtime: a Linux Docker Engine 28 or newer is required")
	}
	for _, option := range info.SecurityOptions {
		if strings.HasPrefix(option, "name=seccomp,") {
			return info.ID, nil
		}
	}
	return "", errors.New("task services runtime: Docker seccomp support is required")
}

// Probe observes the runtime without creating any resources.
func Probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	d, err := localDocker(ctx)
	if err != nil {
		return err
	}
	_, err = d.daemonID(ctx)
	return err
}
