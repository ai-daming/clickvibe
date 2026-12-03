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
	"time"
)

// GitHubAttachments is the attachment-upload capability of the GitHub
// adapter. It is intentionally a standalone interface (not embedded into
// GitHub yet, so existing GitHub fakes keep compiling): orchestration code
// must depend on GitHubAttachments, never on the concrete *GH.
//
// Both methods run exactly one gh subprocess per call. Writes (upload) are
// never retried; an upload that times out or fails after the request left
// the process must be treated by callers as reconciliation material, not
// replayed.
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
// GitHub definitively refuses an attachment operation with exactly one of
// the known refusal statuses: 400, 403, 404, 413, 415, 422. The status is
// taken only from a typed `gh api --include` stdout status line; it is
// never inferred from transport errors, stderr text, timeouts, cancellation
// or partial output.
var ErrAttachmentRejected = errors.New("github attachment rejected")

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

// assetIDRe matches exactly one canonical lowercase UUID asset id, the only
// shape GitHub returns for user-attachments/assets URLs.
var assetIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Compile-time proof that *GH implements the attachment capability.
var _ GitHubAttachments = (*GH)(nil)

// validateAttachmentURL is the trust boundary for attachment URLs that come
// back from GitHub (or anywhere else) before they are embedded into issue
// Markdown. Only https, only the github.com host, exactly
// /user-attachments/assets/<lowercase-uuid>; credentials, ports, query
// strings, fragments, opaque parts, percent-encoding and path traversal are
// all rejected.
func validateAttachmentURL(raw string) error {
	if raw == "" {
		return errors.New("empty attachment url")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("invalid attachment url")
	}
	if u.Scheme != "https" {
		return errors.New("unexpected attachment url scheme")
	}
	if u.Host != apiHostname {
		return errors.New("unexpected attachment url host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return errors.New("unexpected attachment url components")
	}
	// Reject any percent-encoding in the path (encoded slashes, spaces,
	// traversal tricks, encoded nul): real asset URLs never contain escapes.
	if u.RawPath != "" {
		return errors.New("unexpected attachment url encoding")
	}
	segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(segs) != 3 || segs[0] != "user-attachments" || segs[1] != "assets" || !assetIDRe.MatchString(segs[2]) {
		return errors.New("not a user-attachments asset url")
	}
	return nil
}

// attachmentEnv builds the child environment for attachment operations. It
// is stricter than env(): even for the default route (cfgDir == "") no
// ambient GH_TOKEN/GITHUB_TOKEN is ever preserved, so an upload can never
// silently fall back to ambient credentials. Attachments always run with an
// explicit route GH_CONFIG_DIR; the empty-cfgDir case exists only for
// isolated test semantics.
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
	out = append(out,
		"GH_PROMPT_DISABLED=1",
		"GH_NO_UPDATE_NOTIFIER=1",
		"GH_SPINNER_DISABLED=1",
		"GH_PAGER=cat",
		"GH_FORCE_TTY=0",
		"NO_COLOR=1",
		"TERM=dumb",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=echo",
		"GH_TOKEN_PLACEHOLDER_NEVER_SET=1",
	)
	return out
}

// runAPI runs exactly one `gh api ...` invocation with the strict attachment
// environment and bounded capture, and returns raw stdout, stderr and the
// process error (nil on success). Unlike runStdin it keeps stdout even when
// the command fails, because `gh api --include` prints the typed HTTP
// status line to stdout before the body regardless of the exit code
// (cli/cli pkg/cmd/api/api.go processResponse); classification is the
// caller's job.
func (g *GH) runAPI(ctx context.Context, cfgDir string, args ...string) (string, string, error) {
	bin := g.runBin()
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	max := g.MaxOutput
	if max <= 0 {
		max = 1 << 20
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Env = g.attachmentEnv(cfgDir)
	cmd.Dir = safeDir()
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr limitedBuffer
	stdout.limit = max
	stderr.limit = max
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Stdin = nil // bodies are passed via --input files, never stdin
	err := cmd.Run()
	if stdout.limitExceeded || stderr.limitExceeded {
		return "", "", fmt.Errorf("gh api: output exceeded %d bytes", max)
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	if cctx.Err() == context.DeadlineExceeded {
		detail := ghDiagnostic(stderr.String())
		if detail == "" {
			detail = "no diagnostic on stderr"
		}
		return "", "", fmt.Errorf("gh api: timeout after %s: %s", timeout, detail)
	}
	return stdout.String(), stderr.String(), err
}

// httpStatusLine extracts the typed HTTP status from the first stdout line
// of `gh api --include` (wire format "HTTP/2.0 413 Request Entity Too
// Large" / "HTTP/1.1 200 OK"). ok is false unless stdout genuinely starts
// with a well-formed status line, so transport errors, cancellation, stderr
// noise and partial output can never be misread as an HTTP status.
func httpStatusLine(stdout string) (status int, ok bool) {
	line := stdout
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimRight(line, "\r")
	if !strings.HasPrefix(line, "HTTP/") {
		return 0, false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, false
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil || code < 100 || code > 599 {
		return 0, false
	}
	return code, true
}

// apiBodyAfterHeaders strips the `--include` header block from gh api
// stdout. gh prints the status line, header lines each terminated by CRLF
// and a bare CRLF before the body (cli/cli pkg/cmd/api/api.go
// processResponse + printHeaders).
func apiBodyAfterHeaders(stdout string) []byte {
	if i := strings.Index(stdout, "\r\n\r\n"); i >= 0 {
		return []byte(stdout[i+4:])
	}
	if i := strings.Index(stdout, "\n\n"); i >= 0 {
		return []byte(stdout[i+2:])
	}
	return nil
}

// isAttachmentRefusal reports whether the status is one of the exact
// statuses GitHub uses for definitive attachment refusals.
func isAttachmentRefusal(status int) bool {
	switch status {
	case 400, 403, 404, 413, 415, 422:
		return true
	}
	return false
}

// attachmentStatusErr converts a typed HTTP status into a failure error.
// Exactly 400/403/404/413/415/422 map to ErrAttachmentRejected; any other
// typed status (401, 409, 429, 5xx, ...) is a generic failure. When no
// status line was observed (ok is false) the failure is reported without
// inventing one. detail must already be redacted and bounded via
// ghDiagnostic.
func attachmentStatusErr(op string, status int, ok bool, detail string) error {
	if ok && isAttachmentRefusal(status) {
		return fmt.Errorf("%w: gh %s failed (HTTP %d): %s", ErrAttachmentRejected, op, status, detail)
	}
	if ok {
		return fmt.Errorf("gh %s failed (HTTP %d): %s", op, status, detail)
	}
	if detail == "" {
		detail = "no diagnostic on stderr and no typed status line"
	}
	return fmt.Errorf("gh %s failed without a typed HTTP status: %s", op, detail)
}

// apiFailure classifies a failed gh api invocation. The parent context is
// checked first so cancellation and deadlines are never reinterpreted. A
// refusal is only recognized from a typed HTTP status line that --include
// genuinely printed to stdout; an exit code alone, text in stderr, or
// partial stdout never map to ErrAttachmentRejected.
func (g *GH) apiFailure(ctx context.Context, op, stdout, stderr string, runErr error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		detail := ghDiagnostic(stderr)
		if status, ok := httpStatusLine(stdout); ok {
			return attachmentStatusErr(op, status, true, detail)
		}
		if detail == "" {
			detail = "no diagnostic on stderr"
		}
		return fmt.Errorf("gh %s: command failed (exit %d): %s", op, ee.ExitCode(), detail)
	}
	return fmt.Errorf("gh %s: %s", op, ghDiagnostic(runErr.Error()))
}

// ghBodyDiagnostic returns the preferred single-line redacted diagnostic for
// a failed gh api call: stderr first, then the response body gh copied to
// stdout (both pass through ghDiagnostic for redaction and bounding).
func ghBodyDiagnostic(stderr, body []byte) string {
	if s := ghDiagnostic(string(stderr)); s != "" {
		return s
	}
	return ghDiagnostic(string(body))
}

// RepositoryID resolves the numeric database id for owner/name with a
// single GET repos/{owner}/{repo} call. The id must be a positive integer;
// anything else is rejected before callers can use it for an upload.
func (g *GH) RepositoryID(ctx context.Context, cfgDir, repo string) (int64, error) {
	if err := validRepo(repo); err != nil {
		return 0, err
	}
	stdout, stderr, runErr := g.runAPI(ctx, cfgDir,
		"api", "--hostname", apiHostname, "--include", "--method", "GET", "repos/"+repo)
	if runErr != nil {
		return 0, g.apiFailure(ctx, "repository id lookup", stdout, stderr, runErr)
	}
	status, ok := httpStatusLine(stdout)
	if !ok || status < 200 || status > 299 {
		detail := ghBodyDiagnostic([]byte(stderr), apiBodyAfterHeaders(stdout))
		return 0, attachmentStatusErr("repository id lookup", status, ok, detail)
	}
	var payload struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(apiBodyAfterHeaders(stdout), &payload); err != nil || payload.ID <= 0 {
		return 0, errors.New("gh repository id lookup: invalid response (missing positive numeric id)")
	}
	return payload.ID, nil
}

// UploadAttachment performs exactly one POST of the local file's raw bytes:
//
//	gh api --hostname github.com --method POST --input <localPath>
//	  --header "Content-Type: application/octet-stream"
//	  "https://uploads.github.com/user-attachments/assets?name=…&content_type=…&repository_id=…"
//
// name, content_type and repository_id are URL-encoded independently into
// the query string; gh passes the named file as the request body with its
// exact Content-Length (native binary bytes, never JSON). The response
// {"url":"https://github.com/user-attachments/assets/<uuid>"} is accepted
// only after validateAttachmentURL. The write is never retried.
func (g *GH) UploadAttachment(ctx context.Context, cfgDir string, repositoryID int64, name, contentType, localPath string) (string, error) {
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
	stdout, stderr, runErr := g.runAPI(ctx, cfgDir,
		"api", "--hostname", apiHostname, "--method", "POST",
		"--input", localPath,
		"--header", "Content-Type: "+uploadsContentType,
		endpoint)
	if runErr != nil {
		return "", g.apiFailure(ctx, "attachment upload", stdout, stderr, runErr)
	}
	status, ok := httpStatusLine(stdout)
	if !ok || status < 200 || status > 299 {
		detail := ghBodyDiagnostic([]byte(stderr), apiBodyAfterHeaders(stdout))
		return "", attachmentStatusErr("attachment upload", status, ok, detail)
	}
	var payload struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(apiBodyAfterHeaders(stdout), &payload); err != nil {
		return "", errors.New("gh attachment upload: invalid response (missing url)")
	}
	if err := validateAttachmentURL(payload.URL); err != nil {
		return "", fmt.Errorf("gh attachment upload: refusing untrusted returned url: %w", err)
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
