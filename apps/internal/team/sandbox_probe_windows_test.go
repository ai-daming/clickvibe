//go:build windows

package team

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestProbeMXCContainerHonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ProbeMXCContainer(ctx, t.TempDir())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ProbeMXCContainer(cancelled) = %v, want context.Canceled", err)
	}
}

func TestProbeMXCContainerRealProbe(t *testing.T) {
	if _, err := exec.LookPath("wxc-exec.exe"); err != nil {
		t.Fatalf("wxc-exec.exe must be installed for the container probe test: %v", err)
	}
	work := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := ProbeMXCContainer(ctx, work); err != nil {
		t.Fatalf("ProbeMXCContainer: %v", err)
	}
	assertNoStartStatusResidue(t, work, t.TempDir())
}

func TestProbeTailIsBoundedSingleLine(t *testing.T) {
	long := strings.Repeat("z", 400)
	got := probeTail("first line\r\nsecond line: " + long)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("probeTail kept line breaks: %q", got)
	}
	if len(got) > 200 {
		t.Fatalf("probeTail length = %d, want <= 200", len(got))
	}
	if !strings.HasPrefix(got, "second line: ") && !strings.HasSuffix(got, strings.Repeat("z", 20)) {
		t.Fatalf("probeTail lost the tail content: %q", got)
	}
}
