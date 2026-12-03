package intake

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// ---------------------------------------------------------------------------
// PR #230 review fixture (F6): retained diagnostics on the attachment
// GET/POST path, plus an offline integration regression that drives the REAL
// GH adapter (fake gh subprocess) through the shared promotion fixture and
// observes collecting/preflight vs upload_unknown/promotion_unknown, the
// Feishu notices, redaction, the valid repair actions, exactly one POST and
// no Issue create.
// ---------------------------------------------------------------------------

func TestReviewInvalidAttachmentResponseRetainsDiagnostic(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
printf 'HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n{"url":'
printf 'upstream response body malformed token=ghp_synthetic_secret_value\n' >&2
exit 0
`)
	file := filepath.Join(dir, "photo.png")
	if err := os.WriteFile(file, []byte("local fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	cli := &GH{Bin: filepath.Join(dir, "gh")}
	_, err := cli.UploadAttachment(context.Background(), dir, 1, "photo.png", "image/png", file)
	if err == nil || !strings.Contains(err.Error(), "upstream response body malformed") ||
		strings.Contains(err.Error(), "ghp_synthetic_secret_value") {
		t.Fatalf("expected retained redacted CLI cause on invalid upload response: %v", err)
	}
}

// realGHEnv swaps the shared promotion fixture's fake GH adapter for the
// real *GH client backed by the offline fake gh subprocess in dir. All other
// helpers (messages, attachments, process loop, outbox readers) are reused
// unchanged.
func realGHEnv(t *testing.T, dir string) *promotionEnv {
	t.Helper()
	e := newPromotionEnv(t)
	e.svc.opts.GitHub = &GH{Bin: filepath.Join(dir, "gh")}
	return e
}

// ghLog reads the fake subprocess invocation log (CALL lines per run).
func ghLog(t *testing.T, path string) string {
	t.Helper()
	logged, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read gh log: %v", err)
	}
	return string(logged)
}

// realGHScript dispatches on the invocation: issue list → `[]` (dedupe sees
// no duplicates), repository GET → valid typed 200, upload POST → the
// reviewed invalid 2xx reply (truncated JSON body + secret-bearing stderr)
// or the given GET body instead. Any other invocation fails loudly.
func realGHScript(getBody, getStderr, postBody, postStderr string) string {
	return `#!/bin/sh
printf 'CALL %s\n' "$*" >> "$GHIT_LOG"
case "$1 $2" in
  "issue list") printf '[]\n'; exit 0 ;;
esac
case "$*" in
  *"--method GET"*)
    printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\n\r\n'
    printf '` + getBody + `'
` + getStderr + `
    ;;
  *"--method POST"*)
` + (func() string {
		if postBody == "" {
			return `    printf 'HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n{"url":'
` + postStderr
		}
		return `    printf 'HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n'
    printf '` + postBody + `'
` + postStderr
	})() + `
    ;;
  *)
    printf 'unexpected gh invocation: %s\n' "$*" >&2
    exit 64
    ;;
esac
exit 0
`
}

// Integration regression (upload side): the REAL GH adapter receives a
// successful-process 2xx reply whose body is invalid JSON. The POST runs
// exactly once (never retried or reclassified), the row lands
// upload_unknown, the intake promotion_unknown, the Feishu admin notice
// cites the redacted retained stderr with the reopen-only repair action,
// and gh issue create is never dispatched.
func TestRealGHUploadValidationFailureIsUploadUnknownWithRedactedNotice(t *testing.T) {
	dir := writeFakeGH(t, realGHScript(`{"id":4242}`, "",
		"", `    printf 'upstream response body malformed token=ghp_synthetic_secret_value\n' >&2`))
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	e := realGHEnv(t, dir)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}
	e.process()

	invocations := ghLog(t, log)
	if got := strings.Count(invocations, "--method POST"); got != 1 {
		t.Fatalf("POST invocations = %d, want exactly one (no blind retry):\n%s", got, invocations)
	}
	if strings.Contains(invocations, "issue create") {
		t.Fatalf("issue create dispatched after an upload failure; want none:\n%s", invocations)
	}
	if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentUploadUnknown || row.AssetURL != "" {
		t.Fatalf("row = %s/%s, want upload_unknown without url", row.UploadState, row.AssetURL)
	}
	if e.intake.State != StatePromotionUnknwn {
		t.Fatalf("intake state = %s, want promotion_unknown", e.intake.State)
	}
	notice := e.adminNotice()
	for _, want := range []string{
		"附件上传阶段", "Issue 尚未创建", "--resolve-promotion in_promo --reopen",
		"invalid response (missing url)", "upstream response body malformed", "[REDACTED]",
	} {
		if !strings.Contains(notice, want) {
			t.Errorf("admin notice lacks %q: %s", want, notice)
		}
	}
	for _, leak := range []string{"ghp_synthetic_secret_value", `{"url":`, "uploads.github.com"} {
		if strings.Contains(notice, leak) {
			t.Errorf("admin notice leaks %q: %s", leak, notice)
		}
	}
	for _, key := range e.outboxKeys() {
		if strings.HasSuffix(key, "issue-unknown") {
			t.Errorf("generic create-unknown card present although create never ran: %s", key)
		}
	}
}

// Integration regression (preflight side): the REAL GH adapter receives a
// 2xx repository reply with a non-positive id. The preflight GET fails
// closed with the retained redacted evidence: the intake stays collecting,
// the row stays pending, no POST and no Issue create ever run, and the
// collecting-state Feishu notice invites a fresh confirmation.
func TestRealGHRepositoryIDValidationFailureKeepsCollecting(t *testing.T) {
	dir := writeFakeGH(t, realGHScript(`{"id":0}`,
		`    printf 'gh: repository payload garbage token=ghp_synthetic_secret_value\n' >&2`,
		`{"url":"https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678"}`, ""))
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	e := realGHEnv(t, dir)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot-a.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}
	e.process()

	invocations := ghLog(t, log)
	if strings.Contains(invocations, "--method POST") {
		t.Fatalf("POST ran despite the preflight failure; want none:\n%s", invocations)
	}
	if strings.Contains(invocations, "issue create") {
		t.Fatalf("issue create dispatched despite the preflight failure:\n%s", invocations)
	}
	if e.intake.State != StateCollecting {
		t.Fatalf("intake state = %s, want still collecting", e.intake.State)
	}
	if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentPending {
		t.Fatalf("row = %s, want still pending", row.UploadState)
	}
	joined := strings.Join(e.outboxTexts("notice:"), "|")
	for _, want := range []string{
		"附件上传准备暂时失败", "repository id lookup", "missing positive numeric id",
		"repository payload garbage", "[REDACTED]", "再说一次「可以了」",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("preflight notice lacks %q: %s", want, joined)
		}
	}
	for _, leak := range []string{"ghp_synthetic_secret_value", `{"id":0}`} {
		if strings.Contains(joined, leak) {
			t.Errorf("preflight notice leaks %q: %s", leak, joined)
		}
	}
}
