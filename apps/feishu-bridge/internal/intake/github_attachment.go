package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// GitHubAttachments is the attachment-upload capability of the GitHub
// adapter, embedded into the GitHub interface. Orchestration code must
// depend on the interfaces, never on the concrete *GH.
//
// Each method runs exactly one gh subprocess per call; the upload write is
// never retried — uncertain outcomes are reconciliation material for
// callers, not something to replay. RepositoryID failures are plain read
// failures; ErrAttachmentRejected is produced only by definitive upload
// refusals.
type GitHubAttachments interface {
	// RepositoryID resolves the numeric GitHub database id for owner/name
	// via GET repos/{owner}/{repo}; the id must be positive.
	RepositoryID(ctx context.Context, ghConfigDir, repo string) (int64, error)
	// UploadAttachment uploads a local binary file to GitHub user
	// attachments for the given repository id and returns the trusted
	// https://github.com/user-attachments/assets/<uuid> URL.
	UploadAttachment(ctx context.Context, ghConfigDir string, repositoryID int64, name, contentType, localPath string) (string, error)
}

// ErrAttachmentRejected is returned (wrapped, match with errors.Is) when
// GitHub definitively refuses an attachment upload with exactly one of the
// known refusal statuses: 400, 403, 404, 413, 415, 422. The status is taken
// only from a typed `gh api --include` stdout status line of a normally
// exited process whose response is positively complete (refusalComplete):
// gh prints --include headers before reading the body, so a typed header
// from a failed command is insufficient evidence on its own. The refusal is
// never inferred from transport errors, stderr text, signals, timeouts,
// cancellation or partial output — any such failure keeps its own ambiguous
// cause instead.
var ErrAttachmentRejected = errors.New("github attachment upload rejected")

const (
	// apiHostname pins the authenticated host for attachment calls so no
	// ambient GH_HOST or enterprise override can redirect credentials.
	apiHostname = "github.com"
	// uploadsEndpoint is the fixed user-attachments upload endpoint. It is
	// always passed to `gh api` as an absolute URL; gh accepts it verbatim
	// (pkg/cmd/api/http.go: an endpoint containing "://" is used as-is) and
	// normalizes uploads.github.com auth onto the github.com token
	// (api/http_client.go AddAuthTokenHeader: ghauth.NormalizeHostname).
	uploadsEndpoint = "https://uploads.github.com/user-attachments/assets"
	// uploadsContentType is the wire content type of the upload body. gh's
	// --input passes the named file as raw bytes with its exact
	// Content-Length (openUserFile), so the body is never JSON-encoded.
	uploadsContentType = "application/octet-stream"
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

// ghStatusTokenRe matches the HTTP status token inside gh's api error
// diagnostics — the generic "gh: HTTP 413" form or parseErrorResponse's
// structured "gh: <message> (HTTP 413)" form. The three-digit code must not
// be followed by another digit, so "HTTP 4130" cannot match, and a version
// prefix ("HTTP/1.1 413") never matches because "HTTP" must be followed by
// whitespace. A message may mention other codes before the authoritative
// trailing token, so the last token on the line wins.
var ghStatusTokenRe = regexp.MustCompile(`HTTP[ \t]+([0-9]{3})(?:[^0-9]|$)`)

// Compile-time proof that *GH implements the attachment capability.
var _ GitHubAttachments = (*GH)(nil)

// validateAttachmentURL is the trust boundary for attachment URLs coming
// back from GitHub (or anywhere else) before they are embedded into issue
// Markdown: only the exact canonical https://github.com/
// user-attachments/assets/<lowercase-uuid> shape is trusted.
func validateAttachmentURL(raw string) error {
	if !attachmentURLRe.MatchString(raw) {
		return errors.New("not a canonical user-attachments asset url")
	}
	return nil
}

// attachmentEnv builds the child environment for attachment operations. It
// is stricter than env(): even for the default route (cfgDir == "") no
// ambient GH_TOKEN/GITHUB_TOKEN is ever preserved, so an upload can never
// silently fall back to ambient credentials. Attachment operations always
// run with an explicit route GH_CONFIG_DIR: the public entry points reject
// blank routes before any subprocess (validRouteConfigDir), so the
// empty-cfgDir branch here is purely defensive.
func (g *GH) attachmentEnv(cfgDir string) []string {
	out := make([]string, 0, 24)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); isAmbientGHEnv(name) {
			continue
		}
		out = append(out, kv)
	}
	if cfgDir != "" {
		out = append(out, "GH_CONFIG_DIR="+cfgDir)
	}
	return append(out, ghNonInteractiveEnv()...)
}

// validRouteConfigDir enforces the attachment route contract: attachment
// operations always run with an explicit non-blank per-route gh_config_dir.
// Blank, missing or whitespace-only config dirs are rejected before any
// subprocess launches so gh can never silently fall back to a default XDG
// keyring, a default host, or ambient credentials for these calls.
func validRouteConfigDir(cfgDir string) error {
	if strings.TrimSpace(cfgDir) == "" {
		return errors.New("attachment operation requires an explicit non-blank gh_config_dir route (no default keyring or ambient token fallback)")
	}
	return nil
}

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
// exists (e.g. Transfer-Encoding: chunked); valid=false means one exists
// but is not a single non-negative decimal length — invalid framing that
// must fail closed (duplicate headers are echoed comma-joined by gh and
// therefore do not parse).
func attachmentDeclaredLength(stdout string) (length int64, present, valid bool) {
	head, _, ok := attachmentHead(stdout)
	if !ok {
		return 0, false, false
	}
	lines := strings.Split(head, "\n")
	for _, line := range lines[1:] {
		name, value, found := strings.Cut(line, ":")
		if !found || !strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 0 {
			return 0, true, false
		}
		return n, true, true
	}
	return 0, false, true
}

// ghCompletionStatus scans the captured gh stderr for its final api error
// diagnostic and returns the HTTP status it names (0 when absent).
// processResponse prints the generic "gh: HTTP N" fallback or the response-
// derived "gh: <message> (HTTP N)" only AFTER the body has been fully read
// and processed (parseErrorResponse), so a status-matched line is positive
// evidence the body transfer and parse completed. Bare transport failures
// ("unexpected EOF") carry no such line; lines without the gh diagnostic
// prefix and non-token matches ("code 413", "HTTP/1.1 413", "HTTP 4130")
// never count.
func ghCompletionStatus(stderr string) int {
	found := 0
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "gh:") {
			continue
		}
		for _, m := range ghStatusTokenRe.FindAllStringSubmatch(line, -1) {
			if code, err := strconv.Atoi(m[1]); err == nil {
				found = code // last token on the last matching line wins
			}
		}
	}
	return found
}

// ghErrorBodyDecodable reports whether the captured response body still
// decodes as a complete GitHub JSON error document: a JSON object carrying
// a non-empty message string — the shape parseErrorResponse consumes. It
// derives that structured diagnostic only after io.ReadAll of the full
// body succeeded, so a body that parses as this shape evidences a fully
// transferred response (a truncated chunked or length-delimited body
// almost never ends exactly on a well-formed object with a message).
func ghErrorBodyDecodable(body string) bool {
	var parsed struct {
		Message string `json:"message"`
	}
	return json.Unmarshal([]byte(body), &parsed) == nil && parsed.Message != ""
}

// refusalComplete reports whether a captured typed refusal response is
// positively complete. `gh api --include` prints its status line and
// headers BEFORE reading the body (pkg/cmd/api/api.go processResponse), so
// the typed header alone proves only that the status header arrived —
// never that the body transferred or parsed; the final diagnostic, generic
// ("gh: HTTP N") or response-derived ("gh: <message> (HTTP N)"), is
// emitted only after the body has been fully processed and copied.
// Completion evidence, in order:
//
//  1. framing: a declared Content-Length equal to the captured body byte
//     length proves the transfer byte-exactly; a declared length whose
//     bytes were not (all) captured, or invalid framing, vetoes completion
//     unconditionally — even against a matching stderr diagnostic;
//  2. gh's final stderr diagnostic naming the same status: only printed
//     after the full body read and parse, while an interrupted transfer
//     instead surfaces bare transport errors ("unexpected EOF");
//  3. consistency with a safely decoded GitHub error body (above).
//
// Without any of these — chunked or unknown framing with no completion
// line and an undecodable body — the capture is treated as incomplete and
// the refusal fails closed. Cancellations, signals, per-call timeouts and
// capture-limit truncation never reach here: they are terminal subprocess
// failures classified separately and stay ambiguous.
func refusalComplete(status int, stdout, body, stderr string) bool {
	if length, present, valid := attachmentDeclaredLength(stdout); present {
		return valid && length == int64(len(body))
	}
	if ghCompletionStatus(stderr) == status {
		return true
	}
	return ghErrorBodyDecodable(body)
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

// typedStatusErr maps a typed HTTP status to the caller-facing failure.
// ErrAttachmentRejected is upload-only scope: repository lookups report the
// same statuses as plain read failures. detail must already be redacted and
// bounded via ghDiagnostic.
func typedStatusErr(op string, status int, upload bool, detail string) error {
	if upload && isAttachmentRefusal(status) {
		return fmt.Errorf("%w: gh %s failed (HTTP %d): %s", ErrAttachmentRejected, op, status, detail)
	}
	return fmt.Errorf("gh %s failed (HTTP %d): %s", op, status, detail)
}

// ghBodyDiagnostic is the single-line redacted bounded diagnostic for a gh
// api failure: stderr first, then the response body gh copied to stdout.
func ghBodyDiagnostic(stderr, body string) string {
	if s := ghDiagnostic(stderr); s != "" {
		return s
	}
	return ghDiagnostic(body)
}

// refusalFailure renders the outcome of a captured typed non-2xx response.
// A positively complete refusal (refusalComplete) maps to the definitive
// ErrAttachmentRejected under upload scope; an incomplete capture —
// truncated body transfer, invalid framing, or absent completion evidence —
// fails closed to a plain non-rejection error that keeps the typed status
// and the redacted underlying cause single-line and bounded, so callers
// treat the upload as ambiguous: never replayed, never settled as refused.
// Repository lookups (upload=false) are never rejection-classified.
func refusalFailure(op string, upload bool, status int, stdout, body, stderr string) error {
	detail := ghBodyDiagnostic(stderr, body)
	if upload && isAttachmentRefusal(status) && !refusalComplete(status, stdout, body, stderr) {
		if detail == "" {
			detail = "no completion evidence for the response body"
		}
		return fmt.Errorf("gh %s failed: HTTP %d response incomplete; refusal not classified: %s", op, status, detail)
	}
	return typedStatusErr(op, status, upload, detail)
}

// apiFailure classifies a failed gh api invocation. Cancellation and other
// terminal subprocess failures are returned as-is. A definitive refusal
// requires a typed HTTP status from a normally exited process whose full
// response is positively complete (refusalFailure); signal-terminated
// processes, exec failures and partial output keep their own causes via
// ghProcessError.
func (g *GH) apiFailure(ctx context.Context, op string, upload bool, stdout, stderr string, runErr error) error {
	if ctx.Err() != nil {
		// Cancellation must never replace the captured error with a bare
		// ctx.Err(): the terminal subprocess error already embeds the
		// retained, redacted, single-line stderr diagnostic and still
		// satisfies errors.Is for the underlying context error.
		if runErr != nil && (ghTerminal(runErr) || errors.Is(runErr, ctx.Err())) {
			return runErr
		}
		detail := ghDiagnostic(stderr)
		if detail == "" {
			detail = "no diagnostic on stderr"
		}
		return fmt.Errorf("gh %s: %w: %s", op, ctx.Err(), detail)
	}
	if ghTerminal(runErr) {
		return runErr
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) && ee.ExitCode() < 0 {
		// Signal-terminated: even complete-looking stdout is partial output.
		return ghProcessError(op, stderr, runErr)
	}
	if status, body, ok := attachmentResponse(stdout); ok {
		return refusalFailure(op, upload, status, stdout, body, stderr)
	}
	return ghProcessError(op, stderr, runErr)
}

// attachmentOK is the small result of a clean 2xx attachment API call. It
// carries the typed response body together with the captured stderr, so the
// stderr stays available until the caller's JSON decode and field/URL
// validation are complete: validation errors can then cite the retained gh
// evidence even though the process itself exited successfully. stderr is
// only ever rendered through validationErr (redacted, single-line, bounded)
// and only on failure; a successful validation never surfaces it, and the
// raw success body is never inlined into any error.
type attachmentOK struct {
	body   string
	stderr string
}

// validationErr renders the failure of a 2xx attachment response whose body
// failed JSON decoding or field/URL validation. The specific local
// validator reason is always preserved verbatim — even when gh captured no
// stderr — and when gh did capture stderr its redacted, single-line,
// bounded diagnostic is appended as evidence. The raw success body and any
// invalid returned URL are never exposed.
func validationErr(op, reason, stderr string) error {
	if detail := ghDiagnostic(stderr); detail != "" {
		return fmt.Errorf("gh %s: %s: %s", op, reason, detail)
	}
	return fmt.Errorf("gh %s: %s", op, reason)
}

// attachmentAPI runs exactly one `gh api --include` call for the attachment
// flow under the strict attachment environment, and returns the response
// body of a clean, complete, typed 2xx response (with the captured stderr
// kept available for validation evidence). upload scopes refusal
// classification: only the POST maps definitive HTTP refusals to
// ErrAttachmentRejected; repository lookups are plain read failures.
func (g *GH) attachmentAPI(ctx context.Context, cfgDir, op string, upload bool, args ...string) (attachmentOK, error) {
	if err := validRouteConfigDir(cfgDir); err != nil {
		return attachmentOK{}, err
	}
	stdout, stderr, runErr := g.runCapture(ctx, g.attachmentEnv(cfgDir), nil, args...)
	if runErr != nil {
		return attachmentOK{}, g.apiFailure(ctx, op, upload, stdout, stderr, runErr)
	}
	status, body, ok := attachmentResponse(stdout)
	if ok && status >= 200 && status <= 299 {
		return attachmentOK{body: body, stderr: stderr}, nil
	}
	if ok {
		return attachmentOK{}, refusalFailure(op, upload, status, stdout, body, stderr)
	}
	detail := ghBodyDiagnostic(stderr, body)
	if detail == "" {
		detail = "no diagnostic on stderr and no typed status line"
	}
	return attachmentOK{}, fmt.Errorf("gh %s failed without a typed HTTP status: %s", op, detail)
}

// RepositoryID resolves the numeric database id for owner/name with a
// single GET repos/{owner}/{repo} call. The id must be a positive integer;
// anything else is rejected before callers can use it for an upload.
func (g *GH) RepositoryID(ctx context.Context, cfgDir, repo string) (int64, error) {
	if err := validRouteConfigDir(cfgDir); err != nil {
		return 0, err
	}
	if err := validRepo(repo); err != nil {
		return 0, err
	}
	res, err := g.attachmentAPI(ctx, cfgDir, "repository id lookup", false,
		"api", "--hostname", apiHostname, "--include", "--method", "GET", "repos/"+repo)
	if err != nil {
		return 0, err
	}
	var payload struct {
		ID int64 `json:"id"`
	}
	if jsonErr := json.Unmarshal([]byte(res.body), &payload); jsonErr != nil || payload.ID <= 0 {
		return 0, validationErr("repository id lookup", "invalid response (missing positive numeric id)", res.stderr)
	}
	return payload.ID, nil
}

// UploadAttachment performs exactly one POST of the local file's raw bytes:
//
//	gh api --hostname github.com --include --method POST --input <localPath>
//	  --header "Content-Type: application/octet-stream"
//	  "https://uploads.github.com/user-attachments/assets?name=…&content_type=…&repository_id=…"
//
// name, content_type and repository_id are URL-encoded independently into
// the query string; gh passes the named file as the request body with its
// exact Content-Length (native binary bytes, never JSON). The response
// {"url":"https://github.com/user-attachments/assets/<uuid>"} is accepted
// only after validateAttachmentURL; a decode or trust-boundary failure
// keeps the specific local reason and cites the retained redacted gh
// stderr (see validationErr) without exposing the raw body or the invalid
// URL. The write is never retried.
func (g *GH) UploadAttachment(ctx context.Context, cfgDir string, repositoryID int64, name, contentType, localPath string) (string, error) {
	if err := validRouteConfigDir(cfgDir); err != nil {
		return "", err
	}
	if repositoryID <= 0 {
		return "", fmt.Errorf("invalid repository id %d", repositoryID)
	}
	if err := validAttachmentName(name); err != nil {
		return "", err
	}
	if err := validAttachmentContentType(contentType); err != nil {
		return "", err
	}
	if err := validAttachmentFile(localPath); err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("name", name)
	q.Set("content_type", contentType)
	q.Set("repository_id", strconv.FormatInt(repositoryID, 10))
	endpoint := uploadsEndpoint + "?" + q.Encode()
	res, err := g.attachmentAPI(ctx, cfgDir, "attachment upload", true,
		"api", "--hostname", apiHostname, "--include", "--method", "POST",
		"--input", localPath,
		"--header", "Content-Type: "+uploadsContentType,
		endpoint)
	if err != nil {
		return "", err
	}
	var payload struct {
		URL string `json:"url"`
	}
	if jsonErr := json.Unmarshal([]byte(res.body), &payload); jsonErr != nil {
		return "", validationErr("attachment upload", "invalid response (missing url)", res.stderr)
	}
	if err := validateAttachmentURL(payload.URL); err != nil {
		return "", validationErr("attachment upload", "refusing untrusted returned url: "+err.Error(), res.stderr)
	}
	return payload.URL, nil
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

// validAttachmentFile requires an existing regular file. gh reads the file
// itself via --input, so directories and missing paths must fail before any
// write is attempted.
func validAttachmentFile(localPath string) error {
	if localPath == "" {
		return errors.New("empty attachment file path")
	}
	fi, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("attachment file unavailable: %s", ghDiagnostic(err.Error()))
	}
	if !fi.Mode().IsRegular() {
		return errors.New("attachment file is not a regular file")
	}
	return nil
}
