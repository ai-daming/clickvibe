package intake

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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

// ---------------------------------------------------------------------------
// PR #230 F8 offline integration: a typed refusal-status header from a
// failed upload POST is insufficient when the body transfer or parse
// failed. gh v2.96.0 (pkg/cmd/api/api.go processResponse) prints --include
// status line and headers BEFORE reading the body; the final diagnostic —
// generic "gh: HTTP N" or response-derived "gh: <message> (HTTP N)" — is
// emitted only after the body has been fully processed and copied, while an
// interrupted transfer surfaces a bare transport error instead. The fakes
// below reproduce those faithful upstream shapes and drive the real *GH
// adapter through the shared promotion fixture: truncated typed refusals
// must land upload_unknown with exactly one POST, no Issue create and the
// reopen-only admin notice; a complete typed 413 remains the definitive
// manual-required control.
// ---------------------------------------------------------------------------

// offlineTruncatedRefusalScript dispatches issue list → `[]`, repository
// GET → typed 200 {"id":42}, upload POST → a typed status header block
// whose declared Content-Length (500) exceeds the 23 body bytes actually
// printed, followed by a bare gh transport failure on stderr and exit 1 —
// the faithful real-gh shape for a body transfer broken after the typed
// headers were emitted.
func offlineTruncatedRefusalScript(status int) string {
	return `#!/bin/sh
# Issue operations bypass the strict attachment probe: the probe's
# unconditional --hostname/--include fragment checks only guard gh api calls.
case "$1 $2" in
  "issue list") printf '[]\n'; exit 0 ;;
esac
` + attachmentFakeProbe + `
case "$*" in
  *"--method GET"*)
    req_repo_get
    printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\n\r\n{"id":42}'
    ;;
  *"--method POST"*)
    req_upload
    printf 'HTTP/2.0 ` + strconv.Itoa(status) + ` Truncated\n'
    printf 'Content-Length: 500\n'
    printf 'Content-Type: text/plain\r\n\r\n'
    printf 'incomplete fixture body'
    printf 'unexpected EOF\n' >&2
    exit 1
    ;;
esac
exit 0
`
}

// Truncated typed refusal headers (413 and 503) are ambiguous, never
// definitive: exactly one POST, upload_unknown without a url, promotion
// stopped before any Issue create, and the attachment-phase admin notice
// citing the transport cause with the reopen-only repair action.
func TestOfflineTruncatedTypedRefusalStaysUploadUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "truncated 413", status: 413},
		{name: "truncated 503", status: 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFakeGH(t, offlineTruncatedRefusalScript(tc.status))
			log := filepath.Join(dir, "args.log")
			t.Setenv("GHIT_LOG", log)
			e := realGHEnv(t, dir)
			a := e.addAttachment("om_p1", AttachmentKindImage, "shot.png", []byte("png"))
			e.addUserMessage("om_p1", "可以了")
			e.ag.results = []Result{completeResult("om_p1")}
			e.process()

			invocations := ghLog(t, log)
			if got := strings.Count(invocations, "--method POST"); got != 1 {
				t.Fatalf("POST invocations = %d, want exactly one (no blind retry):\n%s", got, invocations)
			}
			if strings.Contains(invocations, "issue create") {
				t.Fatalf("issue create dispatched after an ambiguous upload; want none:\n%s", invocations)
			}
			if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentUploadUnknown || row.AssetURL != "" {
				t.Fatalf("row = %s/%q, want upload_unknown without url", row.UploadState, row.AssetURL)
			}
			if e.intake.State != StatePromotionUnknwn {
				t.Fatalf("intake state = %s, want promotion_unknown", e.intake.State)
			}
			notice := e.adminNotice()
			for _, want := range []string{
				"附件上传阶段", "Issue 尚未创建", "unexpected EOF", "--resolve-promotion in_promo --reopen",
			} {
				if !strings.Contains(notice, want) {
					t.Errorf("admin notice lacks %q: %s", want, notice)
				}
			}
			if strings.Contains(notice, "已创建") {
				t.Errorf("admin notice wrongly implies an issue exists: %s", notice)
			}
			for _, key := range e.outboxKeys() {
				if strings.HasSuffix(key, "issue-unknown") {
					t.Errorf("generic create-unknown card present although create never ran: %s", key)
				}
			}
		})
	}
}

// offlineCompleteRefusalScript answers the upload POST with a complete,
// upstream-faithful typed 413 refusal — full `--include` block with an
// echoed Content-Length matching the GitHub JSON error body exactly, gh's
// structured completion diagnostic on stderr, exit 1 — plus valid issue
// list/create/view replies so the refusal settles manual and the create
// continues.
func offlineCompleteRefusalScript() string {
	body := `{"message":"payload refused"}` // exactly 29 bytes
	return `#!/bin/sh
# Issue operations bypass the strict attachment probe: the probe's
# unconditional --hostname/--include fragment checks only guard gh api calls.
case "$1 $2" in
  "issue list") printf 'CALL %s\n' "$*" >> "$GHIT_LOG"; printf '[]\n'; exit 0 ;;
  "issue create") printf 'CALL %s\n' "$*" >> "$GHIT_LOG"; printf 'https://github.com/1b-coach/mr-1b/issues/101\n'; exit 0 ;;
  "issue view") printf 'CALL %s\n' "$*" >> "$GHIT_LOG"; printf '{"number":101,"title":"t","url":"https://github.com/1b-coach/mr-1b/issues/101","state":"open","body":"b"}\n'; exit 0 ;;
esac
` + attachmentFakeProbe + `
case "$*" in
  *"--method GET"*)
    req_repo_get
    printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\n\r\n{"id":42}'
    ;;
  *"--method POST"*)
    req_upload
    printf 'HTTP/2.0 413 Request Entity Too Large\n'
    printf 'Content-Length: ` + strconv.Itoa(len(body)) + `\n'
    printf 'Content-Type: application/json\r\n\r\n'
    printf '%s' '` + body + `'
    printf 'gh: payload refused (HTTP 413)\n' >&2
    exit 1
    ;;
esac
exit 0
`
}

// Manual control: a COMPLETE typed 413 refusal is definitive — the row
// settles manual_required, the promotion continues and the Issue is created
// (with the attachment listed for manual addition), proving the completion
// gate only demotes incomplete captures.
func TestOfflineCompleteTypedRefusalManualControl(t *testing.T) {
	dir := writeFakeGH(t, offlineCompleteRefusalScript())
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	e := realGHEnv(t, dir)
	a := e.addAttachment("om_p1", AttachmentKindImage, "shot.png", []byte("png"))
	e.addUserMessage("om_p1", "可以了")
	e.ag.results = []Result{completeResult("om_p1")}
	e.process()

	invocations := ghLog(t, log)
	if got := strings.Count(invocations, "--method POST"); got != 1 {
		t.Fatalf("POST invocations = %d, want exactly one:\n%s", got, invocations)
	}
	if strings.Count(invocations, "issue create") != 1 {
		t.Fatalf("want exactly one issue create after the definitive refusal:\n%s", invocations)
	}
	if row := e.attachmentByID(a.ID); row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
		t.Fatalf("row = %s/%q, want manual_required without url", row.UploadState, row.AssetURL)
	}
	if e.intake.State != StatePromoted {
		t.Fatalf("intake state = %s, want promoted", e.intake.State)
	}
	receipt := e.receiptText()
	for _, want := range []string{"issues/101", "shot.png"} {
		if !strings.Contains(receipt, want) {
			t.Errorf("receipt lacks %q: %s", want, receipt)
		}
	}
}

// ---------------------------------------------------------------------------
// PR #230 F9 offline integration: the mixed structured 422 refusal observed
// from real gh v2.96.0 (errors array with a message-bearing object followed
// by a message-less object). gh reuses one object decode destination across
// the array, so the emitted diagnostic block is
// "gh: invalid attachment\ninvalid attachment\n" — the adapter must derive
// the same block from the body to settle the refusal as definitive. The
// truncated variant of the SAME status is the fail-closed comparison: a
// declared Content-Length whose bytes were not captured stays ambiguous.
// ---------------------------------------------------------------------------

// offlineMixed422RefusalScript answers issue list/create/view with valid
// replies and the upload POST with the observed mixed 422: complete carries
// the exact JSON error body with a matching echoed Content-Length plus gh's
// verbatim multiline diagnostic on stderr and exit 1; truncated declares
// Content-Length 500 over a short text/plain body with a bare transport
// failure instead.
func offlineMixed422RefusalScript(truncated bool) string {
	body := `{"errors":[{"message":"invalid attachment"},{"resource":"Asset","field":"name","code":"invalid"}]}`
	const diag = `gh: invalid attachment\ninvalid attachment\n`
	var postBlock string
	if truncated {
		postBlock = `    printf 'HTTP/2.0 422 Unprocessable Entity\n'
    printf 'Content-Length: 500\n'
    printf 'Content-Type: text/plain\r\n\r\n'
    printf 'incomplete fixture body'
    printf 'unexpected EOF\n' >&2
    exit 1`
	} else {
		postBlock = `    printf 'HTTP/2.0 422 Unprocessable Entity\n'
    printf 'Content-Length: ` + strconv.Itoa(len(body)) + `\n'
    printf 'Content-Type: application/json\r\n\r\n'
    printf '%s' '` + body + `'
    printf '` + diag + `' >&2
    exit 1`
	}
	return `#!/bin/sh
# Issue operations bypass the strict attachment probe: the probe's
# unconditional --hostname/--include fragment checks only guard gh api calls.
case "$1 $2" in
  "issue list") printf 'CALL %s\n' "$*" >> "$GHIT_LOG"; printf '[]\n'; exit 0 ;;
  "issue create") printf 'CALL %s\n' "$*" >> "$GHIT_LOG"; printf 'https://github.com/1b-coach/mr-1b/issues/101\n'; exit 0 ;;
  "issue view") printf 'CALL %s\n' "$*" >> "$GHIT_LOG"; printf '{"number":101,"title":"t","url":"https://github.com/1b-coach/mr-1b/issues/101","state":"open","body":"b"}\n'; exit 0 ;;
esac
` + attachmentFakeProbe + `
case "$*" in
  *"--method GET"*)
    req_repo_get
    printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\n\r\n{"id":42}'
    ;;
  *"--method POST"*)
    req_upload
` + postBlock + `
    ;;
esac
exit 0
`
}

// The complete mixed 422 is a definitive refusal (manual_required, promotion
// continues with exactly one successful issue creation, manual file + link
// receipt, no admin reopen); the truncated comparison of the SAME status is
// ambiguous (upload_unknown, reopen-only notice, no issue create). Both keep
// exactly one POST, single-line redacted diagnostics and no retry.
func TestOfflineMixedStructured422RefusalManualAndTruncatedComparison(t *testing.T) {
	for _, tc := range []struct {
		name      string
		truncated bool
	}{
		{name: "complete mixed 422 is manual", truncated: false},
		{name: "truncated mixed 422 stays upload_unknown", truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeFakeGH(t, offlineMixed422RefusalScript(tc.truncated))
			log := filepath.Join(dir, "args.log")
			t.Setenv("GHIT_LOG", log)
			e := realGHEnv(t, dir)
			a := e.addAttachment("om_p1", AttachmentKindImage, "shot.png", []byte("png"))
			e.addUserMessage("om_p1", "可以了")
			e.ag.results = []Result{completeResult("om_p1")}
			e.process()

			invocations := ghLog(t, log)
			if got := strings.Count(invocations, "--method POST"); got != 1 {
				t.Fatalf("POST invocations = %d, want exactly one (no blind retry):\n%s", got, invocations)
			}
			row := e.attachmentByID(a.ID)
			if !tc.truncated {
				if strings.Count(invocations, "issue create") != 1 {
					t.Fatalf("want exactly one issue create after the definitive refusal:\n%s", invocations)
				}
				if row.UploadState != store.AttachmentManualRequired || row.AssetURL != "" {
					t.Fatalf("row = %s/%q, want manual_required without url", row.UploadState, row.AssetURL)
				}
				if e.intake.State != StatePromoted {
					t.Fatalf("intake state = %s, want promoted", e.intake.State)
				}
				receipt := e.receiptText()
				for _, want := range []string{"shot.png", "issues/101"} {
					if !strings.Contains(receipt, want) {
						t.Errorf("receipt lacks %q: %s", want, receipt)
					}
				}
				// No admin reopen: no promotion-unknown notice was emitted at all.
				if notices := e.outboxTexts("intake:promotion-unknown:"); len(notices) != 0 {
					t.Errorf("admin reopen notice present for a definitive refusal: %v", notices)
				}
				for _, key := range e.outboxKeys() {
					if strings.HasSuffix(key, "issue-unknown") {
						t.Errorf("generic create-unknown card present although create ran: %s", key)
					}
				}
				return
			}
			if strings.Contains(invocations, "issue create") {
				t.Fatalf("issue create dispatched after an ambiguous upload; want none:\n%s", invocations)
			}
			if row.UploadState != store.AttachmentUploadUnknown || row.AssetURL != "" {
				t.Fatalf("row = %s/%q, want upload_unknown without url", row.UploadState, row.AssetURL)
			}
			if e.intake.State != StatePromotionUnknwn {
				t.Fatalf("intake state = %s, want promotion_unknown", e.intake.State)
			}
			notice := e.adminNotice()
			for _, want := range []string{
				"附件上传阶段", "Issue 尚未创建", "unexpected EOF", "--resolve-promotion in_promo --reopen",
			} {
				if !strings.Contains(notice, want) {
					t.Errorf("admin notice lacks %q: %s", want, notice)
				}
			}
			if strings.Contains(notice, "已创建") {
				t.Errorf("admin notice wrongly implies an issue exists: %s", notice)
			}
		})
	}
}
