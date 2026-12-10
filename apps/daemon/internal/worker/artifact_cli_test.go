package worker

// Focused tests for Reviewer finding F2 on the artifact-get CLI: stdout
// must carry exactly the requested artifact byte range (binary-safe, no
// added terminator) and the paging continuation must stay off the data
// channel, so stdout redirection and concatenation reassemble managed
// evidence byte-exactly. The fixture helpers live in artifact_test.go
// (publication Worker owned) and are reused unchanged.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/google/uuid"
)

// binaryArtifactPages builds deterministic content spanning several bounded
// artifact reads. The i*251%256 pattern covers every byte value including
// 0x00 and 0xff, and the content does not end in a newline, so any added
// terminator or interleaved notice breaks byte equality.
func binaryArtifactPages(total int) []byte {
	content := make([]byte, total)
	for i := range content {
		content[i] = byte(i * 251 % 256)
	}
	return content
}

// TestReviewCLIArtifactGetRawStdoutBytes drives the production artifact-get
// CLI handling end to end over authenticated IPC after Worker checkout
// deletion: a mid-artifact read writes only the requested bytes to stdout
// with the continuation on stderr, multiple bounded pages appended through
// one redirected stdout file reassemble the artifact exactly, and a missing
// entry fails as a bounded single-line phase-specific diagnostic without
// polluting stdout.
func TestReviewCLIArtifactGetRawStdoutBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newArtifactFixture(t, ctx)

	content := binaryArtifactPages(2*runlog.MaxArtifactReadLength + 32768)
	if err := os.WriteFile(filepath.Join(f.worktree, "binary.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	put := postArtifactSocket(t, ctx, f.socket, f.workerCred, Request{
		Op: artifactPutOp, RequestID: uuid.NewString(), Path: "binary.bin", Name: "binary.bin",
	})
	if put.Error != "" || put.Artifact == nil {
		t.Fatalf("retention failed: %s", put.Error)
	}
	// The finding was observed after the Worker checkout was deleted; the
	// managed store must still serve exact ranges.
	if err := os.RemoveAll(f.worktree); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envSocket, f.socket)
	t.Setenv(envToken, f.leadToken)

	// The production argv from the finding: a bounded mid-artifact read.
	var stdout, stderr bytes.Buffer
	if err := CLIStreams(ctx, []string{"artifact-get", "--ref", put.Artifact.Reference,
		"--offset", "5", "--length", "12"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stdout.Bytes(), content[5:17]) {
		t.Fatalf("stdout returned %d bytes for --length 12: %q", stdout.Len(), stdout.String())
	}
	notice := strings.TrimSuffix(stderr.String(), "\n")
	if !strings.Contains(notice, "Managed artifact continues at --offset 17") ||
		strings.ContainsAny(notice, "\n\r") || strings.Contains(stderr.String(), "\n\n") {
		t.Fatalf("continuation must be a single stderr line: %q", stderr.String())
	}

	// Redirection and concatenation semantics: three bounded reads appended
	// to one redirected stdout file reassemble the full artifact exactly.
	outPath := filepath.Join(t.TempDir(), "reassembled.bin")
	page := func(offset int64) error {
		file, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer file.Close()
		var pageStderr bytes.Buffer
		return CLIStreams(ctx, []string{"artifact-get", "--ref", put.Artifact.Reference,
			"--offset", strconv.FormatInt(offset, 10),
			"--length", strconv.FormatInt(runlog.MaxArtifactReadLength, 10)},
			file, &pageStderr)
	}
	for _, offset := range []int64{0, runlog.MaxArtifactReadLength, 2 * runlog.MaxArtifactReadLength} {
		if err := page(offset); err != nil {
			t.Fatalf("page at offset %d: %v", offset, err)
		}
	}
	reassembled, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reassembled, content) {
		t.Fatalf("concatenated stdout is %d bytes, want the exact %d-byte artifact", len(reassembled), len(content))
	}

	// The legacy CLI entry point keeps working for existing callers: the
	// provided writer still receives exactly the artifact bytes and the
	// continuation goes to the process stderr, never to stdout.
	stdout.Reset()
	stderr.Reset()
	adapterStderr := filepath.Join(t.TempDir(), "adapter-stderr.txt")
	file, err := os.Create(adapterStderr)
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = file
	adapterErr := CLI(ctx, []string{"artifact-get", "--ref", put.Artifact.Reference,
		"--offset", "5", "--length", "12"}, &stdout)
	file.Close()
	os.Stderr = saved
	if adapterErr != nil {
		t.Fatal(adapterErr)
	}
	if !bytes.Equal(stdout.Bytes(), content[5:17]) {
		t.Fatalf("compat CLI stdout returned %d bytes: %q", stdout.Len(), stdout.String())
	}
	adapterNotice, err := os.ReadFile(adapterStderr)
	if err != nil || !strings.Contains(string(adapterNotice), "Managed artifact continues at --offset 17") {
		t.Fatalf("compat CLI continuation on process stderr: %q (%v)", adapterNotice, err)
	}

	// Failure path: a missing entry fails with a bounded single-line
	// phase-specific diagnostic and stdout stays empty.
	ref, ok := runlog.ParseArtifactRef(put.Artifact.Reference)
	if !ok {
		t.Fatalf("reference: %s", put.Artifact.Reference)
	}
	ref.TurnID = 999999
	stdout.Reset()
	stderr.Reset()
	cliErr := CLIStreams(ctx, []string{"artifact-get", "--ref", ref.String(),
		"--offset", "0", "--length", "16"}, &stdout, &stderr)
	if cliErr == nil {
		t.Fatal("missing artifact entry read must fail")
	}
	if stdout.Len() != 0 {
		t.Fatalf("failed read wrote %d stdout bytes", stdout.Len())
	}
	message := cliErr.Error()
	if strings.ContainsAny(message, "\n\r") {
		t.Fatalf("diagnostic is not single-line: %q", message)
	}
	if !strings.Contains(message, "artifact read") {
		t.Fatalf("diagnostic does not name the phase: %q", message)
	}
}
