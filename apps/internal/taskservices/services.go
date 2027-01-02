package taskservices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	groupLabel = "io.clickvibe.task-services"
	sourceRoot = "/clickvibe-source"
)

// Run owns a fresh container group and its attached check command.
type Run struct {
	Command *exec.Cmd

	engine    docker
	record    *lease
	check     string
	uncertain bool
}

// Prepare starts all declared services on a private network and stages the
// candidate snapshot into its check container. The caller owns Close even
// when the attached command subsequently fails to start.
func Prepare(ctx context.Context, stateDir string, services map[string]protocol.Service, argv []string, source io.Reader) (run *Run, err error) {
	checks := [][]string{append([]string{protocol.ServiceCheckMarker}, argv...)}
	project := protocol.Project{Checks: checks, Services: services}
	if err := project.ValidateServices(); err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	d, err := localDocker(probeCtx)
	if err != nil {
		return nil, err
	}
	id, err := d.daemonID(probeCtx)
	if err != nil {
		return nil, err
	}
	record, err := newLease(stateDir, d.host, id)
	if err != nil {
		return nil, errors.New("task services recovery: cannot record ownership before creating resources")
	}
	r := &Run{engine: d, record: record, check: record.name + "-check"}
	defer func() {
		if run == nil {
			err = errors.Join(err, r.Close())
		}
	}()
	if _, err := r.write(ctx, "network", "Docker refused to create the isolated bridge",
		"network", "create", "--driver=bridge", "--internal", "--ipv6=false",
		"--opt=com.docker.network.bridge.gateway_mode_ipv4=isolated", "--label="+r.label(), record.name); err != nil {
		return nil, err
	}
	created := make(map[string]imageConfig, len(services))
	for i, alias := range slices.Sorted(maps.Keys(services)) {
		service := services[alias]
		image, err := d.image(ctx, service.Image)
		if err != nil {
			return nil, err
		}
		name := fmt.Sprintf("%s-s%d", record.name, i)
		options := []string{"--network-alias=" + alias}
		for _, key := range slices.Sorted(maps.Keys(service.Env)) {
			options = append(options, "--env="+key+"="+service.Env[key])
		}
		if len(service.Healthcheck) > 0 {
			options = append(options, "--no-healthcheck")
		}
		if err := r.create(ctx, name, image, options, service.Command, false); err != nil {
			return nil, fmt.Errorf("service %s: %w", alias, err)
		}
		if _, err := r.write(ctx, "start", "Docker refused to start the service container", "start", name); err != nil {
			return nil, fmt.Errorf("service %s: %w", alias, err)
		}
		created[name] = image
	}
	for i, alias := range slices.Sorted(maps.Keys(services)) {
		name := fmt.Sprintf("%s-s%d", record.name, i)
		if err := r.ready(ctx, name, services[alias].Healthcheck, created[name].hasHealth()); err != nil {
			return nil, fmt.Errorf("service %s: %w", alias, err)
		}
	}
	checkImage, err := d.image(ctx, argv[0])
	if err != nil {
		return nil, err
	}
	if err := r.create(ctx, r.check, checkImage, []string{
		"--workdir=" + sourceRoot, "--entrypoint=" + argv[1], "--no-healthcheck",
	}, argv[2:], true); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, errors.New("task services source: candidate snapshot is missing")
	}
	if _, err := d.call(ctx, time.Minute, "source", "Docker could not stage the candidate snapshot",
		source, "cp", "-", r.check+":"+sourceRoot+"/"); err != nil {
		return nil, err
	}
	r.Command = d.command(ctx, "start", "--attach", r.check)
	return r, nil
}

func (r *Run) label() string { return groupLabel + "=" + r.record.name }

func (r *Run) write(ctx context.Context, stage, why string, args ...string) (string, error) {
	now := time.Now()
	if err := os.Chtimes(r.record.path, now, now); err != nil {
		return "", errors.New("task services recovery: cannot refresh active ownership record")
	}
	out, err := r.engine.call(ctx, operationTimeout, stage, why, nil, args...)
	if err != nil {
		// A client can lose the response after the daemon accepted the
		// operation. A later sweep must re-enumerate even after clean Close.
		r.uncertain = true
	}
	return out, err
}

type imageConfig struct {
	ID     string
	Config struct {
		Volumes     map[string]json.RawMessage
		Healthcheck *struct{ Test []string }
	}
}

func (i imageConfig) hasHealth() bool {
	return i.Config.Healthcheck != nil && len(i.Config.Healthcheck.Test) != 0 &&
		i.Config.Healthcheck.Test[0] != "NONE"
}

var imageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (d docker) image(ctx context.Context, ref string) (imageConfig, error) {
	inspect := func() (string, error) {
		return d.call(ctx, operationTimeout, "image", "local image unavailable", nil, "image", "inspect", "--format", "{{json .}}", ref)
	}
	value, err := inspect()
	if err != nil && ctx.Err() == nil {
		if _, err := d.call(ctx, 2*time.Minute, "pull", "Docker could not pull the image", nil, "image", "pull", ref); err != nil {
			return imageConfig{}, err
		}
		value, err = inspect()
	}
	if err != nil {
		return imageConfig{}, err
	}
	var image imageConfig
	if err := json.Unmarshal([]byte(value), &image); err != nil || !imageID.MatchString(image.ID) {
		return imageConfig{}, errors.New("task services image: invalid image metadata")
	}
	return image, nil
}

func containerFlags(group, name string) []string {
	return []string{
		"create", "--name=" + name, "--label=" + groupLabel + "=" + group,
		"--network=" + group, "--pull=never", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--security-opt=seccomp=builtin",
		"--cap-add=CHOWN", "--cap-add=DAC_OVERRIDE", "--cap-add=FOWNER",
		"--cap-add=SETUID", "--cap-add=SETGID",
	}
}

func validVolumeTarget(p string) bool {
	if !path.IsAbs(p) || path.Clean(p) != p || p == "/" || strings.ContainsAny(p, ` ,=\"`) ||
		strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for _, root := range []string{"/proc", "/sys", "/dev"} {
		if pathsOverlap(root, p) {
			return false
		}
	}
	return true
}

func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (r *Run) create(ctx context.Context, name string, image imageConfig, options, argv []string, check bool) error {
	args := append(containerFlags(r.record.name, name), options...)
	for i, dest := range slices.Sorted(maps.Keys(image.Config.Volumes)) {
		if !validVolumeTarget(dest) || (check && pathsOverlap(sourceRoot, dest)) {
			return errors.New("task services create: image declares an unsupported volume destination")
		}
		volume := fmt.Sprintf("%s-v%d", name, i)
		if _, err := r.write(ctx, "volume", "Docker refused to create isolated storage",
			"volume", "create", "--driver=local", "--label="+r.label(), volume); err != nil {
			return err
		}
		args = append(args, "--mount=type=volume,src="+volume+",dst="+dest)
	}
	args = append(args, image.ID)
	args = append(args, argv...)
	_, err := r.write(ctx, "create", "Docker refused to create the container", args...)
	return err
}

type containerState struct {
	Status    string
	StartedAt time.Time
	ExitCode  int
	Health    *struct{ Status string }
}

func (r *Run) state(ctx context.Context, name, stage string) (containerState, error) {
	out, err := r.engine.call(ctx, operationTimeout, stage, "Docker could not confirm container state", nil,
		"container", "inspect", "--format", "{{json .State}}", name)
	if err != nil {
		return containerState{}, err
	}
	var state containerState
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		return containerState{}, fmt.Errorf("task services %s: invalid container state", stage)
	}
	return state, nil
}

func (r *Run) ready(ctx context.Context, name string, health []string, builtIn bool) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		state, err := r.state(ctx, name, "health")
		if err != nil {
			return err
		}
		if state.Status != "running" {
			return errors.New("task services health: service exited before becoming ready")
		}
		switch {
		case len(health) > 0:
			args := append([]string{"exec", name}, health...)
			_, err := r.engine.call(ctx, 3*time.Second, "health", "service health command failed", nil, args...)
			if err == nil {
				return nil
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				// The daemon may still be running that probe. Do not launch
				// another one before the isolated group is cleaned up.
				return err
			}
		case !builtIn || state.Health != nil && state.Health.Status == "healthy":
			return nil
		case state.Health != nil && state.Health.Status == "unhealthy":
			return errors.New("task services health: image health check failed")
		}
		select {
		case <-ctx.Done():
			return stageError(ctx, "health", "service did not become ready")
		case <-tick.C:
		}
	}
}

// Result confirms whether the actual check process ran, independently of the
// exit status of the Docker client used to attach its output.
func (r *Run) Result(ctx context.Context) (bool, int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	state, err := r.state(ctx, r.check, "check execution")
	if err != nil {
		r.uncertain = true
		return false, 0, err
	}
	if state.StartedAt.IsZero() {
		r.uncertain = true
		return false, 0, nil
	}
	if state.Status != "exited" {
		r.uncertain = true
		return true, 0, errors.New("task services check execution: container did not report an exit status")
	}
	return true, state.ExitCode, nil
}
