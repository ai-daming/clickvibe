//go:build darwin

package team

// The constructed isolated launch keeps the contract the wrapped argv used
// to carry on macOS: the sandbox-exec wrapper label in every bounded cause,
// and the complete filtered environment — the tool endpoint included —
// reaching the inner tool without joining the writable set (#905 stage D).

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"
)

func TestSandboxLaunchKeepsWrapperLabel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	_, err := runIsolatedWithStdout(ctx, []string{"sh", "-c", "echo boom >&2; exit 3"}, dir, "", nil, nil, io.Discard, nil, nil)
	if err == nil {
		t.Fatal("runIsolatedWithStdout succeeded, want the child failure")
	}
	if !strings.HasPrefix(err.Error(), "sandbox-exec: ") {
		t.Fatalf("failure label = %q, want the sandbox-exec wrapper label", err.Error())
	}
}

func TestSandboxLaunchEndpointTravelsWithoutWritable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	var out bytes.Buffer
	endpoint := []string{"CV_TOOL_ENDPOINT=http://127.0.0.1:9/v1"}
	got, err := runIsolatedWithStdout(ctx, []string{"sh", "-c", `printf %s "$CV_TOOL_ENDPOINT"`}, dir, "", nil, endpoint, &out, nil, nil)
	if err != nil {
		t.Fatalf("runIsolatedWithStdout: %v", err)
	}
	if out.String() != "http://127.0.0.1:9/v1" {
		t.Fatalf("endpoint seen by the tool = %q (tail %q), want the passed value", out.String(), got)
	}
}
