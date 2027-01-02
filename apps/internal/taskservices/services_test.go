package taskservices

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestContainerBoundary(t *testing.T) {
	flags := containerFlags("cv-test", "cv-test-container")
	for _, want := range []string{"--network=cv-test", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--security-opt=seccomp=builtin", "--pull=never"} {
		if !containsFlag(flags, want) {
			t.Errorf("missing %s in %v", want, flags)
		}
	}
	for _, flag := range flags {
		for _, forbidden := range []string{"--privileged", "--volume", "--publish", "--pid", "--device", "--ipc", "type=bind"} {
			if strings.HasPrefix(flag, forbidden) {
				t.Errorf("unsafe flag: %s", flag)
			}
		}
	}
	for _, bad := range []string{"/", "/dev/x", "/proc", "/sys/test", "/base/../data", "/before,readonly", "/before\"bad"} {
		if validVolumeTarget(bad) {
			t.Errorf("accepted unsafe volume target %q", bad)
		}
	}
	if !validVolumeTarget("/var/lib/data") {
		t.Error("valid image volume refused")
	}
}

func containsFlag(flags []string, want string) bool {
	for _, flag := range flags {
		if flag == want {
			return true
		}
	}
	return false
}

func TestUnavailableRuntimeDoesNotStartCheck(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "unavailable"))
	t.Setenv("DOCKER_CONTEXT", "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, err := Prepare(ctx, t.TempDir(), map[string]protocol.Service{"service": {Image: "alpine:3"}}, []string{"alpine:3", "true"}, nil)
	if run != nil || err == nil || !strings.Contains(err.Error(), "runtime") || strings.Contains(err.Error(), "unavailable/") || strings.Contains(err.Error(), "unix://") {
		t.Fatalf("run=%v err=%v", run, err)
	}
}
