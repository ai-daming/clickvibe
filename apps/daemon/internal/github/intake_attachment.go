package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// ErrIntakeAttachmentRejected means GitHub definitively refused this upload.
// Transport errors, interrupted or incomplete captures, and malformed successes
// do not establish that no attachment was created.
var ErrIntakeAttachmentRejected = errors.New("GitHub intake attachment upload rejected")

const (
	intakeAttachmentsEndpoint   = "https://uploads.github.com/user-attachments/assets"
	intakeAttachmentOutputLimit = 1 << 20
)

// attachmentURLRe is the exact canonical shape of a trusted user-attachment
// URL. Matching the raw string (instead of parsing it) makes every
// deviation fail closed: wrong scheme or host, credentials, ports, query or
// fragment delimiters (including empty "?" and "#"), percent-encoding and
// traversal all cannot match.
var attachmentURLRe = regexp.MustCompile(`^https://github\.com/user-attachments/assets/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// statusLineRe matches a complete `gh api --include` status line as printed
// by cli/cli pkg/cmd/api/api.go processResponse (resp.Proto + resp.Status):
// "HTTP/2.0 413 Request Entity Too Large" / "HTTP/1.1 200 OK". The protocol
// part must be a valid HTTP version and the code exactly three digits.
var statusLineRe = regexp.MustCompile(`^HTTP/[0-9]+(?:\.[0-9]+)? ([0-9]{3})(?:[ \t]+.*)?$`)

// jsonContentTypeRe mirrors gh's jsonContentTypeRE (pkg/cmd/api/api.go):
// parseErrorResponse's structured diagnostics only apply to JSON responses.
var jsonContentTypeRe = regexp.MustCompile(`[/+]json(;|$)`)

// attachmentHead splits captured `gh api --include` stdout into its header
// block (status line plus headers, LF-joined) and its body. The blank
// header/body separator must be present before either part is trusted, so
// partial output can never ground an HTTP classification.
func attachmentHead(stdout string) (head, body string, ok bool) {
	sep, sepLen := strings.Index(stdout, "\r\n\r\n"), 4
	if sep < 0 {
		if sep = strings.Index(stdout, "\n\n"); sep < 0 {
			return "", "", false
		}
		sepLen = 2
	}
	return strings.TrimSuffix(stdout[:sep], "\r"), stdout[sep+sepLen:], true
}

// attachmentResponse strictly parses `gh api --include` stdout: a valid
// status line, at least one header line and the blank header/body separator
// must all be present before a status or body is trusted, so partial
// output can never ground an HTTP classification.
func attachmentResponse(stdout string) (status int, body string, ok bool) {
	head, body, ok := attachmentHead(stdout)
	if !ok {
		return 0, "", false
	}
	lines := strings.Split(head, "\n")
	m := statusLineRe.FindStringSubmatch(lines[0])
	if m == nil || len(lines) < 2 {
		return 0, "", false
	}
	code, err := strconv.Atoi(m[1])
	if err != nil || code < 100 || code > 599 {
		return 0, "", false
	}
	return code, body, true
}

// attachmentDeclaredLength extracts the Content-Length declared by the
// captured `gh api --include` header block (gh echoes response headers
// verbatim via printHeaders). present=false means no Content-Length header
// exists (e.g. Transfer-Encoding: chunked); valid=false means invalid
// framing that must fail closed: a non-decimal or negative value, or more
// than one Content-Length header — whether comma-joined into one line (gh
// echoes duplicates via strings.Join) or emitted as separate lines.
func attachmentDeclaredLength(stdout string) (length int64, present, valid bool) {
	head, _, ok := attachmentHead(stdout)
	if !ok {
		return 0, false, false
	}
	lines := strings.Split(head, "\n")
	var n int64
	found := false
	for _, line := range lines[1:] {
		name, value, cut := strings.Cut(line, ":")
		if !cut || !strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			continue
		}
		parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 63)
		if err != nil || found {
			return 0, true, false
		}
		n, found = int64(parsed), true
	}
	if !found {
		return 0, false, true
	}
	return n, true, true
}

// attachmentIsJSONResponse reports whether the captured `gh api --include`
// header block declares a JSON content type. gh (jsonContentTypeRE) only
// runs parseErrorResponse — the source of every structured diagnostic — on
// JSON responses; absent or non-JSON content types take the generic
// "gh: HTTP N" path only, no matter how the body decodes.
func attachmentIsJSONResponse(stdout string) bool {
	head, _, ok := attachmentHead(stdout)
	if !ok {
		return false
	}
	lines := strings.Split(head, "\n")
	for _, line := range lines[1:] {
		name, value, cut := strings.Cut(line, ":")
		if cut && strings.EqualFold(strings.TrimSpace(name), "Content-Type") &&
			jsonContentTypeRe.MatchString(strings.TrimSpace(value)) {
			return true
		}
	}
	return false
}

// ghResponseDiagnostics lists the exact final stderr diagnostics gh api
// (cli/cli v2.96.0) can print AFTER a fully read and processed response
// body for the given typed status and captured body:
//
//   - the generic fallback "HTTP N" — processResponse's serverError for
//     non-JSON responses and for error bodies without a usable message;
//   - for JSON responses only, parseErrorResponse's structured forms,
//     each derived from the safely decoded body: "<message> (HTTP N)" and
//     the documented error-only shapes "<stringError>",
//     "<stringError> (<message>)" and "<errors joined by newlines>".
//
// The errors-array shape mirrors gh v2.96.0 parseErrorResponse exactly
// (verified against real gh on loopback): one object decode destination is
// REUSED across the whole array, so an entry without a "message" key — or
// with an explicit JSON null there, which encoding/json defines as a
// no-op on a string field — keeps and repeats the previous entry's
// message; explicit empty messages are appended verbatim; entries that
// are neither objects nor strings (numbers, booleans, nested arrays,
// null) are skipped; a joined result that is empty (e.g. a single empty
// entry) falls back to the generic diagnostic, exactly as gh does.
//
// Bodies that do not decode yield only the generic candidate: gh's raw
// decode/transport failure text ("unexpected EOF", json errors, including
// its unprefixed "json: cannot unmarshal …" type-mismatch failures for
// malformed error entries) is never derivable, so it can never confirm
// completion here.
func ghResponseDiagnostics(status int, stdout, body string) []string {
	generic := fmt.Sprintf("HTTP %d", status)
	if !attachmentIsJSONResponse(stdout) {
		return []string{generic}
	}
	diags := []string{generic}
	var parsed struct {
		Message string          `json:"message"`
		Errors  json.RawMessage `json:"errors"`
	}
	if json.Unmarshal([]byte(body), &parsed) != nil {
		return diags
	}
	if len(parsed.Errors) > 0 && parsed.Errors[0] == '"' {
		var stringError string
		if json.Unmarshal(parsed.Errors, &stringError) == nil && stringError != "" {
			if parsed.Message != "" {
				return append(diags, fmt.Sprintf("%s (%s)", stringError, parsed.Message))
			}
			return append(diags, stringError)
		}
	}
	if parsed.Message != "" {
		return append(diags, fmt.Sprintf("%s (HTTP %d)", parsed.Message, status))
	}
	if len(parsed.Errors) > 0 && parsed.Errors[0] == '[' {
		var errorObjects []json.RawMessage
		if json.Unmarshal(parsed.Errors, &errorObjects) == nil {
			// gh reuses ONE decode destination across the entire array
			// (declared before the loop, both in v2.96.0 and upstream): an
			// object entry that omits "message", or carries an explicit
			// JSON null there (a no-op into a string field), repeats the
			// previous entry's message. Appends are unconditional — empty
			// messages become empty joined lines.
			var objectError struct {
				Message string `json:"message"`
			}
			var errs []string
			for _, rawErr := range errorObjects {
				if len(rawErr) == 0 {
					continue
				}
				if rawErr[0] == '{' {
					if json.Unmarshal(rawErr, &objectError) != nil {
						return diags
					}
					errs = append(errs, objectError.Message)
				} else if rawErr[0] == '"' {
					var stringError string
					if json.Unmarshal(rawErr, &stringError) != nil {
						return diags
					}
					errs = append(errs, stringError)
				}
			}
			// gh emits the joined block only when it is non-empty: a single
			// empty entry (e.g. "errors":[{}]) prints the generic "HTTP N".
			if joined := strings.Join(errs, "\n"); joined != "" {
				return append(diags, joined)
			}
		}
	}
	return diags
}

// ghHintLine matches the documented hint lines processResponse may print
// after the completion diagnostic: the OAuth scopes suggestion and the
// SSO device-flow pointer ("Authorize in your web browser: …").
func ghHintLine(line string) bool {
	return strings.HasPrefix(line, "gh: This API operation needs the ") ||
		strings.HasPrefix(line, "Authorize in your web browser: ")
}

// ghPostBodyCompletion reports whether the captured gh stderr positively
// evidences post-body completion for the typed status: the stderr must
// START with the complete diagnostic block gh prints only after the body
// has been fully read, parsed and copied — written verbatim as
// "gh: <diagnostic>\n" — either the generic "gh: HTTP N" line or an exact
// response-derived structured diagnostic confirmed against the safely
// decoded body with the matching status. stderr is never pre-trimmed: a
// diagnostic that itself ends with blank line(s) (e.g. errors joined from
// empty entries) is matched with those blank lines intact. After the block
// only gh's documented scope/SSO hint lines and blank lines may follow.
// Matching is exact per diagnostic block, never substring: transport
// stderr ("gh: unexpected EOF", "unexpected EOF"), arbitrary status
// tokens and JSON-looking bodies alone never count.
func ghPostBodyCompletion(status int, stdout, body, stderr string) bool {
	for _, diag := range ghResponseDiagnostics(status, stdout, body) {
		// Match the complete emitted block "gh: <diagnostic>" at the start
		// of stderr, keeping any blank lines that are part of the diagnostic
		// itself; pre-trimming stderr would strip those same bytes the block
		// ends with and wrongly reject a faithful capture.
		rest, hasPrefix := strings.CutPrefix(stderr, "gh: "+diag+"\n")
		if !hasPrefix {
			continue
		}
		hintsOnly := true
		for _, line := range strings.Split(rest, "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !ghHintLine(line) {
				hintsOnly = false
				break
			}
		}
		if hintsOnly {
			return true
		}
	}
	return false
}

// refusalComplete reports whether a captured typed refusal response is
// positively complete. `gh api --include` prints its status line and
// headers BEFORE reading the body (pkg/cmd/api/api.go processResponse), so
// the typed header alone proves only that the status header arrived —
// never that the body transferred or parsed. Completion evidence, in
// order:
//
//  1. framing veto: a declared Content-Length whose bytes were not (all)
//     captured, or invalid framing (non-decimal, negative, duplicated —
//     comma-joined or separate), vetoes completion unconditionally;
//  2. positive gh post-body completion: the exact generic "gh: HTTP N"
//     stderr line or an exact response-derived structured diagnostic
//     (ghResponseDiagnostics) — gh prints these only after the full body
//     read and parse, while an interrupted transfer instead surfaces bare
//     transport errors ("unexpected EOF").
//
// A matching Content-Length or a merely parseable JSON body alone is
// NEVER sufficient: HTTP/2 can still fail at frame or end-stream after all
// declared bytes were counted, and a chunked body can end on a well-formed
// JSON document with the terminating chunk omitted — both exit nonzero
// with transport stderr and no completion diagnostic. Without positive
// post-body completion the capture fails closed. Cancellations, signals,
// per-call timeouts and capture-limit truncation never reach here: they
// are terminal subprocess failures classified separately and stay
// ambiguous.
func refusalComplete(status int, stdout, body, stderr string) bool {
	if length, present, valid := attachmentDeclaredLength(stdout); present && (!valid || length != int64(len(body))) {
		return false
	}
	return ghPostBodyCompletion(status, stdout, body, stderr)
}

// isAttachmentRefusal reports whether the status is one of the exact
// statuses GitHub uses for definitive upload refusals.
func isAttachmentRefusal(status int) bool {
	switch status {
	case 400, 403, 404, 413, 415, 422:
		return true
	}
	return false
}

// validAttachmentName bounds the attachment display name. It is
// independently URL-encoded into the query string, so no byte is unsafe on
// the wire; empty names, oversized names and control characters are still
// rejected as defense in depth.
func validAttachmentName(name string) error {
	if name == "" {
		return errors.New("empty attachment name")
	}
	if len(name) > 255 {
		return errors.New("attachment name exceeds 255 bytes")
	}
	if strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return errors.New("attachment name contains control character")
	}
	return nil
}

// validAttachmentContentType bounds the declared attachment content type;
// same encoding-based safety as validAttachmentName.
func validAttachmentContentType(contentType string) error {
	if contentType == "" {
		return errors.New("empty attachment content type")
	}
	if len(contentType) > 128 {
		return errors.New("attachment content type exceeds 128 bytes")
	}
	if strings.IndexFunc(contentType, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return errors.New("attachment content type contains control character")
	}
	return nil
}

// IntakeRepositoryID resolves the repository database ID using the configured
// repository-specific gh identity. Call it only when an attachment will upload.
func (c *Client) IntakeRepositoryID(ctx context.Context, repo config.Repo) (int64, error) {
	body, err := c.intakeAttachmentAPI(ctx, repo, "repository id lookup", false,
		"--method", "GET", "repos/"+repo.Repo)
	if err != nil {
		return 0, err
	}
	var payload struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil || payload.ID <= 0 {
		return 0, errors.New("GitHub intake repository id lookup: response did not contain a positive repository ID")
	}
	return payload.ID, nil
}

// UploadIntakeAttachment performs a single write of a caller-owned local file.
// gh supplies the raw bytes and exact Content-Length when using --input.
func (c *Client) UploadIntakeAttachment(ctx context.Context, repo config.Repo, repositoryID int64, name, contentType, localPath string) (string, error) {
	if repositoryID <= 0 {
		return "", errors.New("invalid GitHub intake attachment repository ID")
	}
	if err := validAttachmentName(name); err != nil {
		return "", err
	}
	if err := validAttachmentContentType(contentType); err != nil {
		return "", err
	}
	if localPath == "" {
		return "", errors.New("empty intake attachment file path")
	}
	path, err := filepath.Abs(localPath)
	if err != nil {
		return "", errors.New("intake attachment file path unavailable")
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("intake attachment file unavailable or not regular")
	}
	query := url.Values{
		"name": {name}, "content_type": {contentType}, "repository_id": {strconv.FormatInt(repositoryID, 10)},
	}
	body, err := c.intakeAttachmentAPI(ctx, repo, "attachment upload", true,
		"--method", "POST", "--input", path, "--header", "Content-Type: application/octet-stream",
		intakeAttachmentsEndpoint+"?"+query.Encode())
	if err != nil {
		return "", err
	}
	var payload struct {
		URL string `json:"url"`
	}
	if json.Unmarshal([]byte(body), &payload) != nil || !attachmentURLRe.MatchString(payload.URL) {
		return "", errors.New("GitHub intake attachment upload: response did not contain a canonical asset URL")
	}
	return payload.URL, nil
}

// intakeAttachmentCapture combines the existing bounded capture with a positive
// EOF check: exec can report an ExitError even if a pipe hit its WaitDelay.
type intakeAttachmentCapture struct {
	ciOutput
	drained bool
}

func (c *intakeAttachmentCapture) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(&c.ciOutput, r)
	c.drained = err == nil
	return n, err
}

func (c *Client) intakeAttachmentAPI(ctx context.Context, repo config.Repo, operation string, upload bool, args ...string) (string, error) {
	if !validRepo(repo.Repo) {
		return "", errors.New("invalid GitHub intake attachment repository")
	}
	if strings.TrimSpace(repo.GHConfigDir) == "" {
		return "", errors.New("GitHub intake attachment operation requires an explicit repository gh_config_dir")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", append([]string{"api", "--hostname", "github.com", "--include"}, args...)...)
	cmd.Dir = os.TempDir()
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = c.intakeAttachmentEnv(repo)
	stdout := intakeAttachmentCapture{ciOutput: ciOutput{limit: intakeAttachmentOutputLimit}}
	stderr := intakeAttachmentCapture{ciOutput: ciOutput{limit: intakeAttachmentOutputLimit}}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()

	// Ignore incomplete diagnostics; a truncated credential is not reliably
	// redacted. The length/transport error still explains the failed phase.
	detail := ""
	if stderr.drained && !stderr.truncated {
		detail = SummarizeDiagnostic(c.Proxy.RedactURLCredentials(redactCIEvidence(stderr.buf.String(), cmd.Env)))
	}
	if detail != "" {
		detail = ": " + detail
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", fmt.Errorf("GitHub intake %s: %w%s", operation, ctxErr, detail)
	}
	var exit *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exit) && !errors.Is(runErr, exec.ErrWaitDelay) {
		return "", fmt.Errorf("GitHub intake %s: CLI process failed: %s", operation, SummarizeDiagnostic(runErr.Error()))
	}
	if stdout.truncated || stderr.truncated {
		return "", fmt.Errorf("GitHub intake %s: CLI output exceeded capture limit%s", operation, detail)
	}
	if !stdout.drained || !stderr.drained {
		return "", fmt.Errorf("GitHub intake %s: CLI output did not complete%s", operation, detail)
	}
	output := stdout.buf.String()
	status, body, framed := attachmentResponse(output)
	if runErr == nil && framed && status >= 200 && status <= 299 {
		return body, nil
	}
	if runErr != nil && (exit == nil || exit.ExitCode() < 0) {
		return "", fmt.Errorf("GitHub intake %s: CLI process failed%s", operation, detail)
	}
	if framed {
		if upload && isAttachmentRefusal(status) && refusalComplete(status, output, body, stderr.buf.String()) {
			return "", fmt.Errorf("%w (HTTP %d)%s", ErrIntakeAttachmentRejected, status, detail)
		}
		return "", fmt.Errorf("GitHub intake %s: HTTP %d%s", operation, status, detail)
	}
	return "", fmt.Errorf("GitHub intake %s: invalid or incomplete CLI response%s", operation, detail)
}

func (c *Client) intakeAttachmentEnv(repo config.Repo) []string {
	env := c.Environment(repo)
	out := make([]string, 0, len(env)+4)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		// Keep the resolved config and the daemon's proxy environment. Remove
		// other overrides that can force interactive output or route through
		// an ambient Git/GitHub configuration.
		if name != "GH_CONFIG_DIR" && (strings.HasPrefix(name, "GH_") || strings.HasPrefix(name, "GITHUB_") || strings.HasPrefix(name, "GIT_")) {
			continue
		}
		if name == "TERM" || name == "NO_COLOR" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_SPINNER_DISABLED=1",
		"GH_PAGER=cat", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=echo", "NO_COLOR=1", "TERM=dumb")
}
