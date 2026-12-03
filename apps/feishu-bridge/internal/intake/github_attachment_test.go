package intake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// attachmentFakeProbe is the strict probe shared by every attachment fake:
//
//   - ambient GitHub credentials/host overrides must never reach attachment
//     operations (even with an empty cfgDir) and non-interactive gates must
//     be set;
//   - every invocation is logged plus the GH_CONFIG_DIR in effect;
//   - req()/req_repo_get()/req_upload() enforce the required invocation
//     fragments BEFORE any response is emitted, so a status-emitting fake
//     refuses to fake a response for a malformed gh call (e.g. missing
//     --include);
//   - the --input file path is extracted into ATT_INPUT.
const attachmentFakeProbe = `
if [ -n "$GH_TOKEN" ] || [ -n "$GITHUB_TOKEN" ] || [ -n "$GH_HOST" ] || [ -n "$GH_REPO" ]; then
  echo "ambient github env leaked into attachment op secret=TOPSECRET" >&2
  exit 9
fi
if [ "$GIT_TERMINAL_PROMPT" != "0" ] || [ "$GH_PROMPT_DISABLED" != "1" ]; then
  echo "noninteractive gates missing secret=TOPSECRET" >&2
  exit 9
fi
printf 'CALL %s\n' "$*" >> "$GHIT_LOG"
printf 'CONFIG=%s\n' "$GH_CONFIG_DIR" >> "$GHIT_LOG"
CALLARGS="$*"
req() {
  case "$CALLARGS" in
    *"$1"*) ;;
    *) echo "missing required invocation fragment: $1 secret=TOPSECRET" >&2
       exit 22 ;;
  esac
}
req "--hostname github.com"
req "--include"
req_repo_get() {
  req "--method GET"
  req "repos/"
}
req_upload() {
  req "--method POST"
  req "--input"
  req "--header Content-Type: application/octet-stream"
  req "https://uploads.github.com/user-attachments/assets?"
}
prev=""
ATT_INPUT=""
for a in "$@"; do
  [ "$prev" = "--input" ] && ATT_INPUT="$a"
  prev="$a"
done
`

// attResp prints a `gh api --include` shaped stdout block: status line
// (LF-terminated), one header (CRLF), bare CRLF separator, then the body,
// mirroring cli/cli pkg/cmd/api/api.go processResponse/printHeaders wire
// format.
const attResp = `
resp() {
  printf '%s\n' "$1"
  printf 'Content-Type: application/json\r\n'
  printf '\r\n'
  printf '%s' "$2"
}
`

const (
	attUUID = "0123abcd-1234-5678-9abc-def012345678"
	attURL  = "https://github.com/user-attachments/assets/" + attUUID
)

func TestValidateAttachmentURL(t *testing.T) {
	ok := attURL
	if err := validateAttachmentURL(ok); err != nil {
		t.Fatalf("validateAttachmentURL(%q) = %v, want nil", ok, err)
	}
	for _, bad := range []string{
		"",
		attURL + "?",           // empty query delimiter
		attURL + "#",           // empty fragment delimiter
		attURL + " ",           // trailing space
		attURL + "?x=1",        // query
		attURL + "#frag",       // fragment
		"http://" + attURL[8:], // not https
		"ftp://github.com/user-attachments/assets/" + attUUID,                             // wrong scheme
		"https://github.com.evil/user-attachments/assets/" + attUUID,                      // host suffix
		"https://evil.github.com/user-attachments/assets/" + attUUID,                      // host prefix
		"https://user@github.com/user-attachments/assets/" + attUUID,                      // credentials
		"https://github.com:443/user-attachments/assets/" + attUUID,                       // port
		"https://github.com/user-attachments/files/" + attUUID,                            // wrong collection
		"https://github.com/attachments/assets/" + attUUID,                                // wrong first segment
		"https://github.com/user-attachments/assets/",                                     // empty id
		"https://github.com/user-attachments/assets/0123ABCD-1234-5678-9ABC-DEF012345678", // uppercase id
		"https://github.com/user-attachments/assets/12345",                                // not a uuid
		attURL + "/extra", // extra segment
		"https://github.com//user-attachments/assets/" + attUUID, // double slash
		attURL + "/", // trailing slash
		"https://github.com/user-attachments/assets/xx/../" + attUUID, // traversal
		"https://github.com/user-attachments/assets/%31%32",           // percent-encoding
		attURL + "%00", // encoded nul
		"https://github.com/user-attachments/assets/%zz", // unparseable escape
	} {
		if err := validateAttachmentURL(bad); err == nil {
			t.Errorf("validateAttachmentURL(%q) = nil, want error", bad)
		}
	}
}

func TestGHAttachmentEnvStrict(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-token-xyz")
	t.Setenv("GITHUB_TOKEN", "ambient-token-2")
	t.Setenv("GH_HOST", "evil.example.com")
	t.Setenv("GH_REPO", "evil/evil")
	t.Setenv("GH_CONFIG_DIR", "/ambient/config")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	g := &GH{}

	routed := strings.Join(g.attachmentEnv("/routes/secret"), "\n")
	for _, leak := range []string{"ambient-token", "evil.example.com", "evil/evil", "/ambient/config", "GIT_TERMINAL_PROMPT=1"} {
		if strings.Contains(routed, leak) {
			t.Fatalf("routed attachment env leaked %q:\n%s", leak, routed)
		}
	}
	for _, want := range []string{"GH_CONFIG_DIR=/routes/secret", "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1"} {
		if !strings.Contains(routed, want) {
			t.Fatalf("routed attachment env missing %q:\n%s", want, routed)
		}
	}

	// Strict isolation holds even for the empty cfgDir route: no ambient
	// token, no ambient config, no host override. (GH_TOKEN_PLACEHOLDER_
	// NEVER_SET is an inert gate, not a credential.)
	empty := strings.Join(g.attachmentEnv(""), "\n")
	for _, leak := range []string{"GH_TOKEN=", "GITHUB_TOKEN=", "GH_CONFIG_DIR=", "GH_HOST=", "GH_REPO=", "evil.example.com"} {
		if strings.Contains(empty, leak) {
			t.Fatalf("empty-cfg attachment env leaked %q:\n%s", leak, empty)
		}
	}
	if !strings.Contains(empty, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("empty-cfg attachment env missing gates:\n%s", empty)
	}

	// Pre-existing issue-operation semantics are unchanged: env("") keeps a
	// default-route ambient token.
	def := strings.Join(g.env(""), "\n")
	if !strings.Contains(def, "GH_TOKEN=ambient-token-xyz") {
		t.Fatalf("issue ops default route lost ambient token:\n%s", def)
	}
}

func TestAttachmentResponse(t *testing.T) {
	cases := []struct {
		name     string
		stdout   string
		want     int
		wantBody string
		wantOK   bool
	}{
		{
			name:     "crlf headers",
			stdout:   "HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n{\"id\":7}",
			want:     201,
			wantBody: `{"id":7}`,
			wantOK:   true,
		},
		{
			name:     "lf headers",
			stdout:   "HTTP/1.1 200 OK\nContent-Type: application/json\n\n{\"id\":8}",
			want:     200,
			wantBody: `{"id":8}`,
			wantOK:   true,
		},
		{
			name:     "no reason phrase",
			stdout:   "HTTP/2 204\nX-Trace: t\r\n\r\n",
			want:     204,
			wantBody: "",
			wantOK:   true,
		},
		{name: "status line only, no header block", stdout: "HTTP/2.0 413 Request Entity Too Large\n", wantOK: false},
		{name: "empty stdout", stdout: "", wantOK: false},
		{name: "partial status code", stdout: "HTTP/2.0 41\nContent-Type: x\r\n\r\n{}", wantOK: false},
		{name: "glued reason phrase", stdout: "HTTP/2.0 200OK\nX: y\r\n\r\n", wantOK: false},
		{name: "lowercase protocol", stdout: "http/2.0 200\nX: y\r\n\r\n", wantOK: false},
		{name: "status not at line start", stdout: "  HTTP/2.0 403\nX: y\r\n\r\n", wantOK: false},
		{name: "no header lines", stdout: "HTTP/2.0 200 OK\n\n{}", wantOK: false},
		{name: "out of range code", stdout: "HTTP/2.0 999\nX: y\r\n\r\n", wantOK: false},
		{name: "junk text", stdout: "gh: 403 upstream said so\nmore\n", wantOK: false},
		{name: "status line only on second line", stdout: "warning\nHTTP/2.0 403\nX: y\r\n\r\n", wantOK: false},
	}
	for _, c := range cases {
		got, body, ok := attachmentResponse(c.stdout)
		if ok != c.wantOK || (ok && (got != c.want || body != c.wantBody)) {
			t.Errorf("%s: attachmentResponse = (%d,%q,%v), want (%d,%q,%v)",
				c.name, got, body, ok, c.want, c.wantBody, c.wantOK)
		}
	}
}

func TestGHRepositoryIDFake(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_repo_get
req "repos/o/r"
resp "HTTP/2.0 200 OK" '{"id":987654,"name":"r"}'
exit 0
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	t.Setenv("GH_TOKEN", "ambient-secret-xyz")
	t.Setenv("GH_HOST", "evil.example.com")
	g := &GH{Bin: filepath.Join(dir, "gh")}
	id, err := g.RepositoryID(context.Background(), dir, "o/r")
	if err != nil {
		t.Fatalf("RepositoryID: %v", err)
	}
	if id != 987654 {
		t.Fatalf("id = %d, want 987654", id)
	}
	logged, _ := os.ReadFile(log)
	for _, want := range []string{"--hostname github.com", "--include", "--method GET", "repos/o/r", "CONFIG=" + dir} {
		if !strings.Contains(string(logged), want) {
			t.Fatalf("gh invocation missing %q:\n%s", want, logged)
		}
	}
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("expected exactly one gh call:\n%s", logged)
	}
}

func TestGHRepositoryIDValidatesPositiveID(t *testing.T) {
	cases := []string{
		`{"id":0}`,
		`{"id":-5}`,
		`{"id":"12"}`,
		`{"id":1.5}`,
		`{}`,
		`not json`,
		``,
	}
	for _, body := range cases {
		dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_repo_get
resp "HTTP/2.0 200 OK" '`+body+`'
exit 0
`)
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		g := &GH{Bin: filepath.Join(dir, "gh")}
		if _, err := g.RepositoryID(context.Background(), dir, "o/r"); err == nil {
			t.Errorf("RepositoryID with body %q = nil error, want error", body)
		}
	}
}

// Repository lookups are reads: no HTTP status — not even the refusal set —
// maps to ErrAttachmentRejected for them.
func TestGHRepositoryIDReadFailuresAreNotRefusals(t *testing.T) {
	for _, code := range []int{400, 403, 404, 401, 413, 422, 429, 500, 503} {
		dir := writeFakeGH(t, strings.NewReplacer("GHIT_CODE", strconv.Itoa(code)).Replace(`#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_repo_get
resp "HTTP/2.0 GHIT_CODE Code" '{"message":"nope"}'
echo 'gh: nope (HTTP GHIT_CODE)' >&2
exit 1
`))
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		g := &GH{Bin: filepath.Join(dir, "gh")}
		_, err := g.RepositoryID(context.Background(), dir, "o/r")
		if err == nil {
			t.Fatalf("RepositoryID HTTP %d: want error", code)
		}
		if errors.Is(err, ErrAttachmentRejected) {
			t.Fatalf("RepositoryID HTTP %d: read failure must not be ErrAttachmentRejected: %v", code, err)
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", code)) {
			t.Fatalf("RepositoryID HTTP %d: missing typed status in %v", code, err)
		}
	}
}

func TestGHRepositoryIDBadRepoNoGhCall(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
exit 1
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	g := &GH{Bin: filepath.Join(dir, "gh")}
	for _, bad := range []string{"o/r/x", "", "o/", "o/r extra"} {
		if _, err := g.RepositoryID(context.Background(), dir, bad); err == nil {
			t.Fatalf("RepositoryID(%q) = nil error", bad)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("gh invoked for invalid repo: %v", err)
	}
}

func TestGHRepositoryIDCanceledContextNotClassified(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_repo_get
resp "HTTP/2.0 403 Forbidden" '{"message":"forbidden"}'
exit 1
`)
	t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
	g := &GH{Bin: filepath.Join(dir, "gh")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := g.RepositoryID(ctx, dir, "o/r")
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrAttachmentRejected) {
		t.Fatalf("canceled RepositoryID err=%v, want context.Canceled without refusal", err)
	}
}

func TestGHUploadAttachmentFake(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
req "https://uploads.github.com/user-attachments/assets?content_type=image%2Fpng&name=shot+1.png&repository_id=42"
[ -n "$ATT_INPUT" ] && [ -f "$ATT_INPUT" ] || { echo "no readable --input file secret=TOPSECRET" >&2; exit 8; }
cat "$ATT_INPUT" > "$GHIT_BIN_OUT"
resp "HTTP/2.0 201 Created" '{"url":"https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678"}'
exit 0
`)
	log := filepath.Join(dir, "args.log")
	binOut := filepath.Join(dir, "body.bin")
	t.Setenv("GHIT_LOG", log)
	t.Setenv("GHIT_BIN_OUT", binOut)
	t.Setenv("GH_TOKEN", "ambient-secret-xyz")
	// Binary payload with NUL bytes, high bytes and CR/LF runs: gh --input
	// must pass native bytes with exact Content-Length (never JSON).
	payload := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0xFF, 0xFE, 0x0D, 0x0A, 0x0A, 0x0D, 0x00, 'x', 0xFF}
	src := filepath.Join(dir, "shot 1.bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	url, err := g.UploadAttachment(context.Background(), dir, 42, "shot 1.png", "image/png", src)
	if err != nil {
		t.Fatalf("UploadAttachment: %v", err)
	}
	if url != attURL {
		t.Fatalf("url = %q, want %q", url, attURL)
	}
	got, err := os.ReadFile(binOut)
	if err != nil {
		t.Fatalf("uploaded body file: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("binary body mangled:\n got %x\nwant %x", got, payload)
	}
	logged, _ := os.ReadFile(log)
	for _, want := range []string{
		"--hostname github.com",
		"--include",
		"--method POST",
		"--input",
		src,
		"Content-Type: application/octet-stream",
		// name, content_type and repository_id independently URL-encoded
		// against the fixed uploads endpoint.
		"https://uploads.github.com/user-attachments/assets?content_type=image%2Fpng&name=shot+1.png&repository_id=42",
		"CONFIG=" + dir,
	} {
		if !strings.Contains(string(logged), want) {
			t.Fatalf("gh invocation missing %q:\n%s", want, logged)
		}
	}
	if strings.Contains(string(logged), "application/json") {
		t.Fatalf("upload body treated as JSON:\n%s", logged)
	}
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("expected exactly one upload attempt:\n%s", logged)
	}
}

// F3: blank, missing or whitespace-only route configs are rejected before
// any gh subprocess launches for attachment operations — no default XDG
// keyring, no simulated host defaults, no ambient token fallback. Only an
// explicit route gh_config_dir may run these calls.
func TestGHAttachmentBlankRouteRejectedBeforeSubprocess(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_repo_get
req_upload
resp "HTTP/2.0 200 OK" '{"id":1,"url":"`+attURL+`"}'
exit 0
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	// Simulated host defaults: ambient credentials and host overrides are
	// present, and the ambient GH_CONFIG_DIR is blank (unset-like) so the
	// only escape hatch would be an implicit default keyring — which must
	// not exist for attachment calls.
	t.Setenv("GH_TOKEN", "ambient-secret-xyz")
	t.Setenv("GH_HOST", "evil.example.com")
	t.Setenv("GH_CONFIG_DIR", "")
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	for _, blank := range []string{"", " ", "\t\n  "} {
		_, err := g.RepositoryID(context.Background(), blank, "o/r")
		if err == nil || !strings.Contains(err.Error(), "gh_config_dir") {
			t.Errorf("RepositoryID(blank %q) err=%v, want explicit gh_config_dir route error", blank, err)
		}
		_, err = g.UploadAttachment(context.Background(), blank, 42, "a.bin", "image/png", src)
		if err == nil || !strings.Contains(err.Error(), "gh_config_dir") {
			t.Errorf("UploadAttachment(blank %q) err=%v, want explicit gh_config_dir route error", blank, err)
		} else if errors.Is(err, ErrAttachmentRejected) {
			t.Errorf("blank route config misreported as upload refusal: %v", err)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("gh subprocess launched despite blank route config: %v", err)
	}
}

func TestGHUploadAttachmentRefusalStatuses(t *testing.T) {
	for _, code := range []int{400, 403, 404, 413, 415, 422} {
		dir := writeFakeGH(t, strings.NewReplacer("GHIT_CODE", strconv.Itoa(code)).Replace(`#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
resp "HTTP/2.0 GHIT_CODE Refused" '{"message":"payload refused"}'
echo 'gh: payload refused (HTTP GHIT_CODE)' >&2
echo 'gh: This API operation needs the "repo" scope. To request it, run:  gh auth refresh -h github.com -s repo token=ambient-secret-xyz ref https://uploads.evil.test/x?secret=TOPSECRET' >&2
exit 1
`))
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		src := filepath.Join(dir, "a.bin")
		if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GH_TOKEN", "ambient-secret-xyz")
		g := &GH{Bin: filepath.Join(dir, "gh")}
		_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
		if !errors.Is(err, ErrAttachmentRejected) {
			t.Fatalf("upload HTTP %d: err=%v, want ErrAttachmentRejected", code, err)
		}
		msg := err.Error()
		if strings.Contains(msg, "\n") {
			t.Fatalf("upload HTTP %d: diagnostic must be single-line: %q", code, msg)
		}
		if !strings.Contains(msg, fmt.Sprintf("HTTP %d", code)) || !strings.Contains(msg, "payload refused") {
			t.Fatalf("upload HTTP %d: missing cause: %s", code, msg)
		}
		for _, leak := range []string{"ambient-secret-xyz", "TOPSECRET", "uploads.evil.test", "https://"} {
			if strings.Contains(msg, leak) {
				t.Fatalf("upload HTTP %d: leaked %q: %s", code, leak, msg)
			}
		}
		logged, _ := os.ReadFile(filepath.Join(dir, "args.log"))
		if strings.Count(string(logged), "CALL ") != 1 {
			t.Fatalf("upload HTTP %d: writes must not be retried:\n%s", code, logged)
		}
	}
}

func TestGHUploadAttachmentNonRefusalStatuses(t *testing.T) {
	for _, code := range []int{401, 409, 429, 500, 502, 503} {
		dir := writeFakeGH(t, strings.NewReplacer("GHIT_CODE", strconv.Itoa(code)).Replace(`#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
resp "HTTP/2.0 GHIT_CODE Status" '{"message":"server issue"}'
echo 'gh: server issue (HTTP GHIT_CODE)' >&2
exit 1
`))
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		src := filepath.Join(dir, "a.bin")
		if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		g := &GH{Bin: filepath.Join(dir, "gh")}
		_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
		if err == nil || errors.Is(err, ErrAttachmentRejected) {
			t.Fatalf("upload HTTP %d: err=%v, want non-refusal error", code, err)
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", code)) {
			t.Fatalf("upload HTTP %d: missing typed status: %v", code, err)
		}
	}
}

func TestGHUploadAttachmentNoRefusalFromDubiousSignals(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{
			// Transport error whose stderr merely contains "403".
			name: "transport error mentioning 403",
			script: `#!/bin/sh
` + attachmentFakeProbe + `
echo 'gh: dial tcp: connection refused upstream code 403 mystery' >&2
exit 1
`,
		},
		{
			// Partial status line (truncated output).
			name: "partial status line",
			script: `#!/bin/sh
` + attachmentFakeProbe + `
printf 'HTTP/2.0 41'
echo 'gh: truncated' >&2
exit 1
`,
		},
		{
			// Status-looking text on stderr only; stdout empty.
			name: "status text on stderr only",
			script: `#!/bin/sh
` + attachmentFakeProbe + `
echo 'HTTP/2.0 403 Forbidden' >&2
echo 'gh: forbidden' >&2
exit 1
`,
		},
		{
			// Killed before printing anything.
			name: "killed process",
			script: `#!/bin/sh
` + attachmentFakeProbe + `
kill -TERM $$
`,
		},
		{
			// A signal-terminated process can never classify as definitive,
			// even when a complete refusal response already reached stdout.
			name: "complete refusal output then signal kill",
			script: `#!/bin/sh
` + attachmentFakeProbe + attResp + `
req_upload
resp "HTTP/2.0 413 Refused" '{"message":"payload refused"}'
kill -TERM $$
`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFakeGH(t, c.script)
			t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
			src := filepath.Join(dir, "a.bin")
			if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
				t.Fatal(err)
			}
			g := &GH{Bin: filepath.Join(dir, "gh")}
			_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
			if err == nil {
				t.Fatal("want error")
			}
			if errors.Is(err, ErrAttachmentRejected) {
				t.Fatalf("dubious signal classified as refusal: %v", err)
			}
		})
	}
}

func TestGHUploadAttachmentInvalidReturnedURL(t *testing.T) {
	for _, bad := range []string{
		"",
		"http://github.com/user-attachments/assets/" + attUUID,
		"https://evil.com/user-attachments/assets/" + attUUID,
		"https://github.com/user-attachments/files/" + attUUID,
		"https://github.com/user-attachments/assets/0123ABCD-1234-5678-9ABC-DEF012345678",
		attURL + "?x=1",
		attURL + "#",
	} {
		dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
resp "HTTP/2.0 201 Created" '{"url":"`+bad+`"}'
exit 0
`)
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		src := filepath.Join(dir, "a.bin")
		if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		g := &GH{Bin: filepath.Join(dir, "gh")}
		_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
		if err == nil {
			t.Fatalf("returned url %q accepted", bad)
		}
		if errors.Is(err, ErrAttachmentRejected) {
			t.Fatalf("url trust-boundary failure misreported as HTTP refusal: %v", err)
		}
		if !strings.Contains(err.Error(), "refusing untrusted returned url") {
			t.Fatalf("url %q: missing trust-boundary cause: %v", bad, err)
		}
	}
}

func TestGHUploadAttachmentInvalidResponseBody(t *testing.T) {
	for _, body := range []string{"not json", ""} {
		dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
resp "HTTP/2.0 201 Created" '`+body+`'
exit 0
`)
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		src := filepath.Join(dir, "a.bin")
		if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
			t.Fatal(err)
		}
		g := &GH{Bin: filepath.Join(dir, "gh")}
		_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
		if err == nil || errors.Is(err, ErrAttachmentRejected) || !strings.Contains(err.Error(), "invalid response") {
			t.Fatalf("invalid response body %q err=%v", body, err)
		}
	}
}

func TestGHUploadAttachmentTimeoutOneAttempt(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
sleep 5
exit 0
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh"), Timeout: 150 * time.Millisecond}
	_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want timeout error, got %v", err)
	}
	if errors.Is(err, ErrAttachmentRejected) {
		t.Fatalf("timeout classified as refusal: %v", err)
	}
	logged, _ := os.ReadFile(log)
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("timeout must not retry the write:\n%s", logged)
	}
}

func TestGHUploadAttachmentDiagnosticFallsBackToResponseBody(t *testing.T) {
	// Typed failure with empty stderr: the response body gh copied to stdout
	// must surface as the redacted diagnostic instead of vanishing.
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
resp "HTTP/2.0 502 Bad Gateway" '{"message":"upstream blip secret=TOPSECRET"}'
exit 1
`)
	t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
	if err == nil || errors.Is(err, ErrAttachmentRejected) {
		t.Fatalf("upload HTTP 502 empty stderr: err=%v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "upstream blip") || strings.Contains(msg, "TOPSECRET") || strings.Contains(msg, "\n") {
		t.Fatalf("body fallback diagnostic wrong: %q", msg)
	}
}

func TestGHUploadAttachmentValidatesInputsBeforeGh(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
exit 1
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(dir, "subdir")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	cases := []struct {
		name         string
		repositoryID int64
		n, ct, path  string
	}{
		{"zero repository id", 0, "a.bin", "image/png", src},
		{"negative repository id", -1, "a.bin", "image/png", src},
		{"empty name", 42, "", "image/png", src},
		{"oversized name", 42, strings.Repeat("a", 256), "image/png", src},
		{"control char in name", 42, "a\x01b", "image/png", src},
		{"empty content type", 42, "a.bin", "", src},
		{"control char in content type", 42, "a.bin", "image/png\n", src},
		{"missing file", 42, "a.bin", "image/png", filepath.Join(dir, "missing.bin")},
		{"directory as file", 42, "a.bin", "image/png", subdir},
		{"empty file path", 42, "a.bin", "image/png", ""},
	}
	for _, c := range cases {
		if _, err := g.UploadAttachment(context.Background(), dir, c.repositoryID, c.n, c.ct, c.path); err == nil {
			t.Errorf("%s: want error", c.name)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("gh invoked despite invalid inputs: %v", err)
	}
}

// F4: a gh process killed by a signal after writing a secret-bearing
// stderr keeps both the terminal reason and the retained redacted stderr
// diagnostic (single-line, bounded); the failure is never classified as a
// definitive HTTP refusal and the POST is never retried.
func TestGHUploadAttachmentSignalKillKeepsRedactedStderr(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
req_upload
echo 'gh: transport died mid-post token=ambient-secret-xyz url=https://uploads.evil.test/x?secret=TOPSECRET' >&2
kill -TERM $$
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	t.Setenv("GH_TOKEN", "ambient-secret-xyz")
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
	if err == nil {
		t.Fatal("want error")
	}
	if errors.Is(err, ErrAttachmentRejected) {
		t.Fatalf("signal kill classified as refusal: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "killed") {
		t.Fatalf("missing terminal signal reason: %s", msg)
	}
	if !strings.Contains(msg, "transport died mid-post") {
		t.Fatalf("retained stderr diagnostic lost: %s", msg)
	}
	for _, leak := range []string{"ambient-secret-xyz", "TOPSECRET", "uploads.evil.test", "https://", "\n"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("leaked %q: %s", leak, msg)
		}
	}
	logged, _ := os.ReadFile(log)
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("signal failure must not retry the write:\n%s", logged)
	}
}

// F4: parent-context cancellation during the upload keeps errors.Is
// (context.Canceled), surfaces the retained redacted stderr, is never
// classified as a refusal, and never retries the POST.
func TestGHUploadAttachmentParentCancelKeepsReasonAndStderr(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
req_upload
echo 'gh: parent went away while streaming secret=TOPSECRET' >&2
sleep 5
exit 0
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh"), Timeout: 2 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	_, err := g.UploadAttachment(ctx, dir, 42, "a.bin", "image/png", src)
	cancel()
	if err == nil {
		t.Fatal("want error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not retained: %v", err)
	}
	if errors.Is(err, ErrAttachmentRejected) {
		t.Fatalf("cancellation classified as refusal: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "context canceled") || !strings.Contains(msg, "parent went away while streaming") {
		t.Fatalf("terminal reason and retained stderr missing: %s", msg)
	}
	if strings.Contains(msg, "TOPSECRET") || strings.Contains(msg, "\n") {
		t.Fatalf("diagnostic leaked or multi-line: %s", msg)
	}
	logged, _ := os.ReadFile(log)
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("cancellation must not retry the write:\n%s", logged)
	}
}

// F4: exceeding the bounded capture limit keeps the output-limit terminal
// reason plus a SAFE stderr prefix: the complete first line (redacted)
// survives, while the incomplete trailing line — whose secret is cut
// exactly at the limit boundary — is omitted entirely so no partial
// unredacted secret can be rendered. The failure is never a refusal and
// the POST is never retried.
func TestGHUploadAttachmentOutputLimitKeepsSafePrefixOnly(t *testing.T) {
	// Stream layout with MaxOutput=512: the first diagnostic line is 44
	// bytes (complete, ends in '\n'), then 460 filler bytes, then a secret
	// starting at byte 504 — so the limit cut lands mid-secret ("SECRETPA…")
	// inside the final unterminated line.
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
req_upload
printf 'gh: flood-then-cut token=ambient-secret-xyz\n' >&2
printf '%0460d' 0 | tr '0' 'x' >&2
printf 'SECRETPARTIAL-tail-abcdef' >&2
exit 1
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	t.Setenv("GH_TOKEN", "ambient-secret-xyz")
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh"), MaxOutput: 512}
	_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
	if err == nil {
		t.Fatal("want error")
	}
	if errors.Is(err, ErrAttachmentRejected) {
		t.Fatalf("output limit classified as refusal: %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "output exceeded") {
		t.Fatalf("missing output-limit terminal reason: %s", msg)
	}
	if !strings.Contains(msg, "flood-then-cut") {
		t.Fatalf("safe complete-line stderr prefix lost: %s", msg)
	}
	for _, leak := range []string{"ambient-secret-xyz", "SECRETPA", "xxxxx", "\n"} {
		if strings.Contains(msg, leak) {
			t.Fatalf("truncated diagnostic leaked %q: %s", leak, msg)
		}
	}
	logged, _ := os.ReadFile(log)
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("output-limit failure must not retry the write:\n%s", logged)
	}
}

func TestGHUploadAttachmentStdoutLimitKeepsStderr(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+`
req_upload
printf 'upstream disconnected token=ghp_synthetic_secret_value' >&2
printf '%0513d' 0
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh"), MaxOutput: 512}
	_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
	if err == nil || errors.Is(err, ErrAttachmentRejected) ||
		!strings.Contains(err.Error(), "output exceeded") ||
		!strings.Contains(err.Error(), "upstream disconnected") ||
		strings.Contains(err.Error(), "ghp_synthetic_secret_value") {
		t.Fatalf("want output limit and redacted stderr: %v", err)
	}
	if logged, err := os.ReadFile(log); err != nil || strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("want one upload invocation: %s (%v)", logged, err)
	}
}

func TestGHUploadAttachmentOneAttemptOnFailure(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
req_upload
resp "HTTP/2.0 503 Unavailable" '{"message":"unavailable"}'
echo 'gh: unavailable (HTTP 503)' >&2
exit 1
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	if _, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src); err == nil {
		t.Fatal("want error")
	}
	logged, _ := os.ReadFile(log)
	if strings.Count(string(logged), "CALL ") != 1 {
		t.Fatalf("failed upload must not be retried:\n%s", logged)
	}
}

// ---------------------------------------------------------------------------
// F6: 2xx validation evidence. A successful process with a typed 2xx reply
// whose body fails JSON decoding or field/URL validation keeps the captured
// stderr available until validation completes and cites its redacted,
// single-line, bounded diagnostic; the specific local validator reason is
// preserved even when stderr is empty. Validation failures are never
// reclassified as definitive HTTP refusals, never retried, and never expose
// the raw success body or the invalid returned URL.
// ---------------------------------------------------------------------------

// attStderrEvidence is stderr attached to an otherwise-successful process;
// its token and url must be redacted, its prose must survive.
const attStderrEvidence = "echo 'gh: retained cause url=https://uploads.evil.test/x token=ghp_synthetic_secret_value' >&2"

// attGetValidationScript answers a typed 2xx GET with the given body and
// optional extra stderr line, exiting successfully.
func attGetValidationScript(body, stderr string) string {
	return `#!/bin/sh
` + attachmentFakeProbe + attResp + `
req_repo_get
resp "HTTP/2.0 200 OK" '` + body + `'
` + stderr + `
exit 0
`
}

// attPostValidationScript answers a typed 2xx POST with the given body and
// optional extra stderr line, exiting successfully.
func attPostValidationScript(body, stderr string) string {
	return `#!/bin/sh
` + attachmentFakeProbe + attResp + `
req_upload
resp "HTTP/2.0 201 Created" '` + body + `'
` + stderr + `
exit 0
`
}

// POST 2xx replies with an invalid payload keep the local validator reason
// and cite the retained redacted stderr, without reclassification, retry,
// raw-body or invalid-URL exposure.
func TestGHUploadValidationRetainsRedactedEvidence(t *testing.T) {
	for _, c := range []struct {
		name       string
		body       string
		wantReason string
	}{
		{name: "truncated json", body: `{"url":`, wantReason: "invalid response (missing url)"},
		{name: "empty body", body: ``, wantReason: "invalid response (missing url)"},
		{name: "json without url", body: `{"id":7}`, wantReason: "refusing untrusted returned url"},
		{name: "invalid url", body: `{"url":"https://evil.example/att"}`, wantReason: "refusing untrusted returned url"},
		{name: "empty url", body: `{"url":""}`, wantReason: "refusing untrusted returned url"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFakeGH(t, attPostValidationScript(c.body, attStderrEvidence))
			log := filepath.Join(dir, "args.log")
			t.Setenv("GHIT_LOG", log)
			src := filepath.Join(dir, "a.bin")
			if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
				t.Fatal(err)
			}
			g := &GH{Bin: filepath.Join(dir, "gh")}
			_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
			if err == nil || errors.Is(err, ErrAttachmentRejected) {
				t.Fatalf("2xx validation failure err=%v, want non-refusal error", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, c.wantReason) || !strings.Contains(msg, "retained cause") {
				t.Fatalf("missing local reason %q or retained stderr evidence: %s", c.wantReason, msg)
			}
			for _, leak := range []string{"ghp_synthetic_secret_value", "evil.test", "https://", "\n"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("leaked or multi-line %q: %s", leak, msg)
				}
			}
			if c.name == "invalid url" && strings.Contains(msg, "/att") {
				t.Fatalf("invalid returned url exposed: %s", msg)
			}
			logged, _ := os.ReadFile(log)
			if strings.Count(string(logged), "CALL ") != 1 {
				t.Fatalf("validation failure must not retry the write:\n%s", logged)
			}
		})
	}
}

// GET 2xx replies with an invalid repository-id payload keep the local
// validator reason and cite the retained redacted stderr; a read failure is
// never a refusal and never retried.
func TestGHRepositoryIDValidationRetainsRedactedEvidence(t *testing.T) {
	for _, c := range []struct {
		name string
		body string
	}{
		{name: "truncated json", body: `{"id":`},
		{name: "empty body", body: ``},
		{name: "zero id", body: `{"id":0}`},
		{name: "negative id", body: `{"id":-3}`},
		{name: "string id", body: `{"id":"12"}`},
		{name: "missing id", body: `{"full_name":"o/r"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFakeGH(t, attGetValidationScript(c.body, attStderrEvidence))
			log := filepath.Join(dir, "args.log")
			t.Setenv("GHIT_LOG", log)
			g := &GH{Bin: filepath.Join(dir, "gh")}
			_, err := g.RepositoryID(context.Background(), dir, "o/r")
			if err == nil || errors.Is(err, ErrAttachmentRejected) {
				t.Fatalf("2xx validation failure err=%v, want non-refusal read error", err)
			}
			msg := err.Error()
			const wantReason = "invalid response (missing positive numeric id)"
			if !strings.Contains(msg, wantReason) || !strings.Contains(msg, "retained cause") {
				t.Fatalf("missing local reason %q or retained stderr evidence: %s", wantReason, msg)
			}
			for _, leak := range []string{"ghp_synthetic_secret_value", "evil.test", "https://", "\n"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("leaked or multi-line %q: %s", leak, msg)
				}
			}
			logged, _ := os.ReadFile(log)
			if strings.Count(string(logged), "CALL ") != 1 {
				t.Fatalf("read failure must not be retried:\n%s", logged)
			}
		})
	}
}

// With EMPTY stderr the specific local validator reason still stands alone:
// the whole error is exactly the local reason (no evidence suffix, no raw
// body) for both the repository-id GET and the upload POST.
func TestGHValidationKeepsLocalReasonWithoutStderr(t *testing.T) {
	for _, c := range []struct {
		name, script, want string
	}{
		{
			name: "get malformed json",
			want: "gh repository id lookup: invalid response (missing positive numeric id)",
		},
		{
			name:   "get nonpositive id",
			script: attGetValidationScript(`{"id":0}`, ""),
			want:   "gh repository id lookup: invalid response (missing positive numeric id)",
		},
		{
			name:   "post truncated json",
			script: attPostValidationScript(`{"url":`, ""),
			want:   "gh attachment upload: invalid response (missing url)",
		},
		{
			name:   "post invalid url",
			script: attPostValidationScript(`{"url":"https://evil.example/att"}`, ""),
			want:   "gh attachment upload: refusing untrusted returned url: not a canonical user-attachments asset url",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.script == "" { // get malformed json
				c.script = attGetValidationScript(`{"id":`, "")
			}
			dir := writeFakeGH(t, c.script)
			// The fake probe writes its invocation log to $GHIT_LOG; set it so
			// the subprocess stays genuinely silent on stderr in this test.
			t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
			if strings.HasPrefix(c.name, "post ") {
				if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("b"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			g := &GH{Bin: filepath.Join(dir, "gh")}
			var err error
			if strings.HasPrefix(c.name, "get ") {
				_, err = g.RepositoryID(context.Background(), dir, "o/r")
			} else {
				_, err = g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", filepath.Join(dir, "a.bin"))
			}
			if err == nil || errors.Is(err, ErrAttachmentRejected) {
				t.Fatalf("err=%v, want the exact local reason %q", err, c.want)
			}
			if got := err.Error(); got != c.want {
				t.Fatalf("err = %q, want exactly %q (empty stderr must keep the bare local reason)", got, c.want)
			}
		})
	}
}

// A successful process whose typed status is absent or malformed keeps its
// own "no typed status" cause plus the retained redacted stderr; the POST
// is never reclassified as a refusal and never retried.
func TestGHAttachmentExitZeroWithoutTypedStatus(t *testing.T) {
	shapes := []struct {
		name         string
		stdoutLine   string
		stderrLine   string
		wantEvidence string
	}{
		{name: "no status, stderr only", stdoutLine: `printf ''`, stderrLine: `echo 'gh: dispatch interrupted token=ghp_synthetic_secret_value' >&2`, wantEvidence: "dispatch interrupted"},
		{name: "partial status code", stdoutLine: `printf 'HTTP/2.0 20'`, stderrLine: `echo 'gh: cut mid-response token=ghp_synthetic_secret_value' >&2`, wantEvidence: "cut mid-response"},
	}
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			for _, op := range []string{"get", "post"} {
				var script string
				if op == "get" {
					script = `#!/bin/sh
` + attachmentFakeProbe + `
req_repo_get
` + sh.stdoutLine + `
` + sh.stderrLine + `
exit 0
`
				} else {
					script = `#!/bin/sh
` + attachmentFakeProbe + `
req_upload
` + sh.stdoutLine + `
` + sh.stderrLine + `
exit 0
`
				}
				dir := writeFakeGH(t, script)
				log := filepath.Join(dir, "args.log")
				t.Setenv("GHIT_LOG", log)
				src := filepath.Join(dir, "a.bin")
				if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
					t.Fatal(err)
				}
				g := &GH{Bin: filepath.Join(dir, "gh")}
				var err error
				if op == "get" {
					_, err = g.RepositoryID(context.Background(), dir, "o/r")
				} else {
					_, err = g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
				}
				if err == nil || errors.Is(err, ErrAttachmentRejected) {
					t.Fatalf("%s: err=%v, want typed-status failure without refusal", op, err)
				}
				msg := err.Error()
				if !strings.Contains(msg, "failed without a typed HTTP status") {
					t.Fatalf("%s: missing no-typed-status cause: %s", op, msg)
				}
				if !strings.Contains(msg, sh.wantEvidence) {
					t.Fatalf("%s: retained stderr evidence lost: %s", op, msg)
				}
				for _, leak := range []string{"ghp_synthetic_secret_value", "\n"} {
					if strings.Contains(msg, leak) {
						t.Fatalf("%s: leaked or multi-line %q: %s", op, leak, msg)
					}
				}
				logged, _ := os.ReadFile(log)
				if strings.Count(string(logged), "CALL ") != 1 {
					t.Fatalf("%s: failure must not retry:\n%s", op, logged)
				}
			}
		})
	}
}

// stderr captured on a clean 2xx reply never surfaces when validation
// succeeds: the stderr is inlined only on failures.
func TestGHAttachmentStderrNeverSurfacesOnSuccess(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
case "$*" in
  *"--method GET"*) req_repo_get ;;
  *"--method POST"*) req_upload ;;
esac
echo 'gh: chatty warning token=ghp_synthetic_secret_value url=https://uploads.evil.test/x' >&2
if printf '%s' "$*" | grep -q -- '--method POST'; then
  resp "HTTP/2.0 201 Created" '{"url":"`+attURL+`"}'
else
  resp "HTTP/2.0 200 OK" '{"id":4242}'
fi
exit 0
`)
	t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	id, err := g.RepositoryID(context.Background(), dir, "o/r")
	if err != nil || id != 4242 {
		t.Fatalf("RepositoryID = %d, %v; want 4242, nil", id, err)
	}
	url, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
	if err != nil || url != attURL {
		t.Fatalf("UploadAttachment = %q, %v; want %q, nil", url, err, attURL)
	}
}

// ---------------------------------------------------------------------------
// PR #230 F8: positive gh post-body completion evidence for typed upload
// refusals. gh --include prints its status line and headers BEFORE reading
// the body (cli/cli pkg/cmd/api/api.go processResponse), and its final
// diagnostic — the exact generic "gh: HTTP N" line or an exact
// response-derived structured diagnostic — is emitted only after the body
// has been fully read/processed. A typed refusal header is therefore
// insufficient when the body transfer or parse failed: a matching
// Content-Length can still precede an HTTP/2 frame or end-stream failure,
// and a chunked body can end on a well-formed JSON document with the
// terminating chunk omitted. Classification requires positive post-body
// completion evidence and fails closed otherwise, never misreporting an
// interrupted response as a definitive ErrAttachmentRejected.
// ---------------------------------------------------------------------------

func TestAttachmentDeclaredLength(t *testing.T) {
	cases := []struct {
		name                 string
		stdout               string
		wantLen              int64
		wantPresent, wantVal bool
	}{
		{"crlf block", "HTTP/1.1 200 OK\r\nContent-Length: 23\r\nX-Trace: y\r\n\r\nb", 23, true, true},
		{"lf block", "HTTP/1.1 413 Truncated\nContent-Length: 500\nContent-Type: text/plain\n\n", 500, true, true},
		{"absent chunked", "HTTP/1.1 200 OK\nTransfer-Encoding: chunked\n\n", 0, false, true},
		{"non-decimal value", "HTTP/1.1 200 OK\nContent-Length: abc\n\n", 0, true, false},
		{"negative value", "HTTP/1.1 200 OK\nContent-Length: -3\n\n", 0, true, false},
		{"signed value", "HTTP/1.1 200 OK\nContent-Length: +3\n\n", 0, true, false},
		{"comma-joined duplicate", "HTTP/1.1 200 OK\nContent-Length: 5, 5\n\n", 0, true, false},
		{"separate duplicate headers", "HTTP/1.1 200 OK\nContent-Length: 5\nContent-Length: 5\n\n", 0, true, false},
		{"case-insensitive name", "HTTP/1.1 200 OK\ncontent-length: 7\n\n", 7, true, true},
		{"no separator", "HTTP/1.1 200 OK\nContent-Length: 5\n", 0, false, false},
		{"empty stdout", "", 0, false, false},
	}
	for _, c := range cases {
		gotLen, present, valid := attachmentDeclaredLength(c.stdout)
		if gotLen != c.wantLen || present != c.wantPresent || valid != c.wantVal {
			t.Errorf("%s: attachmentDeclaredLength = (%d,%v,%v), want (%d,%v,%v)",
				c.name, gotLen, present, valid, c.wantLen, c.wantPresent, c.wantVal)
		}
	}
}

// ghResponseDiagnostics must derive exactly the diagnostics gh api
// (v2.96.0) prints after a fully processed body: the generic fallback plus
// parseErrorResponse's structured forms for JSON responses only.
func TestGHResponseDiagnostics(t *testing.T) {
	cases := []struct {
		name   string
		status int
		stdout string
		body   string
		want   []string
	}{
		{
			name:   "non-json content type takes the generic path only",
			status: 413,
			stdout: "HTTP/1.1 413 Truncated\nContent-Type: text/plain\n\npayload",
			body:   `{"message":"denied"}`,
			want:   []string{"HTTP 413"},
		},
		{
			name:   "absent content type takes the generic path only",
			status: 413,
			stdout: "HTTP/1.1 413 Truncated\nX-Trace: y\n\n",
			body:   `{"message":"denied"}`,
			want:   []string{"HTTP 413"},
		},
		{
			name:   "json message",
			status: 413,
			stdout: "HTTP/1.1 413 Too Large\nContent-Type: application/json; charset=utf-8\n\n",
			body:   `{"message":"payload refused"}`,
			want:   []string{"HTTP 413", "payload refused (HTTP 413)"},
		},
		{
			name:   "quoted error only",
			status: 403,
			stdout: "HTTP/2.0 403 Forbidden\nContent-Type: application/json\n\n",
			body:   `{"errors":"quota exceeded"}`,
			want:   []string{"HTTP 403", "quota exceeded"},
		},
		{
			name:   "quoted error with message",
			status: 403,
			stdout: "HTTP/2.0 403 Forbidden\nContent-Type: application/json\n\n",
			body:   `{"errors":"quota exceeded","message":"billing"}`,
			want:   []string{"HTTP 403", "quota exceeded (billing)"},
		},
		{
			name:   "error objects joined by newlines without status suffix",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"field a"},{"message":"field b"}]}`,
			want:   []string{"HTTP 422", "field a\nfield b"},
		},
		{
			// gh v2.96.0 parseErrorResponse reuses ONE object decode
			// destination across the array: the message-less second entry
			// keeps and repeats the first entry's message (real-gh loopback:
			// "gh: invalid attachment\ninvalid attachment\n").
			name:   "mixed objects repeat prior message via reused destination",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"invalid attachment"},{"resource":"Asset","field":"name","code":"invalid"}]}`,
			want:   []string{"HTTP 422", "invalid attachment\ninvalid attachment"},
		},
		{
			// Strings decode in their own branch; the trailing message-less
			// object still repeats the previous destination value
			// (real gh: "gh: a\nplain string\na\n").
			name:   "mixed objects and strings",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"a"},"plain string",{"resource":"X"}]}`,
			want:   []string{"HTTP 422", "a\nplain string\na"},
		},
		{
			// Entries that are neither objects nor strings are skipped by
			// gh's first-byte dispatch, including a bare null tail
			// (real gh: "gh: a\n").
			name:   "unrecognized entries and null tail are skipped",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"a"},42,true,[1,2],null]}`,
			want:   []string{"HTTP 422", "a"},
		},
		{
			// encoding/json defines null into a string field as a no-op, so
			// an explicit null message repeats the prior value while a later
			// explicit value overwrites it (real gh: "gh: a\na\nb\n").
			name:   "explicit null message repeats prior message",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"a"},{"message":null},{"message":"b"}]}`,
			want:   []string{"HTTP 422", "a\na\nb"},
		},
		{
			// Explicit empty messages are appended verbatim, empty or not
			// (real gh: "gh: a\n\nb\n").
			name:   "explicit empty message appended verbatim",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"a"},{"message":""},{"message":"b"}]}`,
			want:   []string{"HTTP 422", "a\n\nb"},
		},
		{
			// Both the null message and the empty tail repeat "a"
			// (real gh: "gh: a\na\na\n").
			name:   "null mid and empty tail both repeat prior message",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"a"},{"message":null},{}]}`,
			want:   []string{"HTTP 422", "a\na\na"},
		},
		{
			name:   "array with empty tail repeats prior message",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":"a"},{}]}`,
			want:   []string{"HTTP 422", "a\na"},
		},
		{
			// A joined result that is empty falls back to the generic
			// diagnostic (real gh: "gh: HTTP 422\n").
			name:   "single empty object falls back to generic",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{}]}`,
			want:   []string{"HTTP 422"},
		},
		{
			name:   "empty objects joined with blank lines",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{},{},{}]}`,
			want:   []string{"HTTP 422", "\n\n"},
		},
		{
			// Empty string entries are appended too; the joined diagnostic
			// then ends with a blank line, which gh emits verbatim before
			// its final line terminator (real gh: "gh: x\n\n\n" =
			// "gh: " + "x\n" + "\n").
			name:   "empty string entries yield trailing blank diagnostic",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":["x",""]}`,
			want:   []string{"HTTP 422", "x\n"},
		},
		{
			name:   "multiline array entries preserved verbatim",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":["p1\np2\n\n",{"message":"q\n"}]}`,
			want:   []string{"HTTP 422", "p1\np2\n\n\nq\n"},
		},
		{
			// A non-empty top-level message takes priority over the whole
			// array (real gh: "gh: top (HTTP 422)\n").
			name:   "top message ignores array errors",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"message":"top","errors":[{"message":"a"},{}]}`,
			want:   []string{"HTTP 422", "top (HTTP 422)"},
		},
		{
			// encoding/json: null into a string field is a no-op, so a null
			// top message behaves as absent (real gh: "gh: s1\n").
			name:   "null top message treated as absent",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"message":null,"errors":["s1"]}`,
			want:   []string{"HTTP 422", "s1"},
		},
		{
			name:   "empty top message treated as absent",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"message":"","errors":[{"message":"a"}]}`,
			want:   []string{"HTTP 422", "a"},
		},
		{
			name:   "bare null entry only falls back to generic",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[null]}`,
			want:   []string{"HTTP 422"},
		},
		{
			// An empty string error falls through to the message branch
			// (real gh: "gh: top (HTTP 422)\n").
			name:   "empty string error falls to message branch",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":"","message":"top"}`,
			want:   []string{"HTTP 422", "top (HTTP 422)"},
		},
		{
			// gh surfaces the raw json type error WITHOUT the "gh: " prefix
			// and aborts the structured path; the text is never derivable
			// from the body, so only the generic candidate stays.
			name:   "object entry with typed message field aborts structured path",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":[{"message":42},{"message":"b"}]}`,
			want:   []string{"HTTP 422"},
		},
		{
			name:   "error strings joined by newlines without status suffix",
			status: 422,
			stdout: "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\n\n",
			body:   `{"errors":["a","b"]}`,
			want:   []string{"HTTP 422", "a\nb"},
		},
		{
			name:   "empty json error body keeps the generic fallback",
			status: 413,
			stdout: "HTTP/1.1 413 Too Large\nContent-Type: application/json\n\n",
			body:   `{}`,
			want:   []string{"HTTP 413"},
		},
		{
			name:   "undecodable json body keeps the generic fallback",
			status: 413,
			stdout: "HTTP/1.1 413 Too Large\nContent-Type: application/json\n\n",
			body:   `{"message":`,
			want:   []string{"HTTP 413"},
		},
	}
	for _, c := range cases {
		got := ghResponseDiagnostics(c.status, c.stdout, c.body)
		if len(got) != len(c.want) {
			t.Errorf("%s: ghResponseDiagnostics = %q, want %q", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: ghResponseDiagnostics[%d] = %q, want %q", c.name, i, got[i], c.want[i])
			}
		}
	}
}

func TestGHPostBodyCompletion(t *testing.T) {
	const jsonCT = "HTTP/2.0 413 Request Entity Too Large\nContent-Type: application/json\r\n\r\n"
	const plainCT = "HTTP/2.0 413 Request Entity Too Large\nContent-Type: text/plain\r\n\r\n"
	cases := []struct {
		name   string
		stdout string
		body   string
		stderr string
		want   bool
	}{
		{"generic exact line", plainCT, "payload refused", "gh: HTTP 413\n", true},
		{"generic with scope hint", plainCT, "payload refused", "gh: HTTP 413\ngh: This API operation needs the \"repo\" scope. To request it, run:  gh auth refresh -h github.com -s repo\n", true},
		{"generic with trailing transport failure", plainCT, "payload refused", "gh: HTTP 413\ngh: unexpected EOF\n", false},
		{"generic with sso hint", plainCT, "payload refused", "gh: HTTP 413\nAuthorize in your web browser: https://github.com/login/device\n", true},
		{"structured exact", jsonCT, `{"message":"payload refused"}`, "gh: payload refused (HTTP 413)\n", true},
		{"structured with hints", jsonCT, `{"message":"payload refused"}`,
			"gh: payload refused (HTTP 413)\ngh: This API operation needs the \"repo\" scope. To request it, run:  gh auth refresh -h github.com -s repo\nAuthorize in your web browser: https://github.com/login/device\n", true},
		{"quoted error only", jsonCT, `{"errors":"quota exceeded"}`, "gh: quota exceeded\n", true},
		{"error objects multiline", jsonCT, `{"errors":[{"message":"field a"},{"message":"field b"}]}`, "gh: field a\nfield b\n", true},
		{"trailing newline only tolerated", plainCT, "payload refused", "gh: HTTP 413\n\n", true},
		{"bare transport error", jsonCT, `{"message":"payload refused"}`, "unexpected EOF\n", false},
		{"gh-prefixed transport error", jsonCT, `{"message":"payload refused"}`, "gh: unexpected EOF\n", false},
		{"different status on stderr", plainCT, "payload refused", "gh: HTTP 503\n", false},
		{"weak status mention", plainCT, "payload refused", "gh: dial tcp: connection refused upstream code 413 mystery\n", false},
		{"substring extension rejected", jsonCT, `{"message":"payload refused"}`, "gh: payload refused (HTTP 413) and junk\n", false},
		{"forged structured line on non-json response", plainCT, "payload refused", "gh: payload refused (HTTP 413)\n", false},
		{"four digit status", plainCT, "payload refused", "gh: HTTP 4130\n", false},
		{"non-hint line after diagnostic", jsonCT, `{"message":"payload refused"}`, "gh: payload refused (HTTP 413)\nsomething unexplained\n", false},
		{"empty stderr", jsonCT, `{"message":"payload refused"}`, "", false},
	}
	for _, c := range cases {
		if got := ghPostBodyCompletion(413, c.stdout, c.body, c.stderr); got != c.want {
			t.Errorf("%s: ghPostBodyCompletion = %v, want %v", c.name, got, c.want)
		}
	}
}

// F9: gh writes "gh: <diagnostic>\n" verbatim, so a multiline diagnostic
// that itself ends with blank line(s) — joined from empty error entries —
// must be matched with those trailing blanks intact; trimming them from
// stderr before matching would wrongly reject a faithful capture. Only
// scope/SSO hints and blanks may follow the block; anything else (extra
// diagnostics, substring extensions, a stderr shorter than the emitted
// block) still fails closed. All shapes below were observed from real gh
// v2.96.0 on loopback.
func TestGHPostBodyCompletionMultilineTrailingBlanks(t *testing.T) {
	const jsonCT422 = "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\r\n\r\n"
	const scopeHint = "gh: This API operation needs the \"repo\" scope. To request it, run:  gh auth refresh -h github.com -s repo\n"
	const reviewBody = `{"errors":[{"message":"invalid attachment"},{"resource":"Asset","field":"name","code":"invalid"}]}`
	const reviewStderr = "gh: invalid attachment\ninvalid attachment\n"
	cases := []struct {
		name   string
		body   string
		stderr string
		want   bool
	}{
		// The review-loopback mixed 422 block: two joined lines, no suffix.
		{"mixed objects exact block", reviewBody, reviewStderr, true},
		{"mixed objects with scope hint", reviewBody, reviewStderr + scopeHint, true},
		{"mixed objects with sso hint", reviewBody, reviewStderr + "Authorize in your web browser: https://github.com/login/device\n", true},
		{"mixed objects extra trailing blanks", reviewBody, reviewStderr + "\n\n", true},
		{"mixed objects substring extension", reviewBody, "gh: invalid attachment\ninvalid attachment and junk\n", false},
		{"mixed objects followed by transport failure", reviewBody, reviewStderr + "gh: unexpected EOF\n", false},
		{"mixed objects with non-hint line", reviewBody, reviewStderr + "something unexplained\n", false},
		// Diagnostic ending in a blank line from empty string entries
		// (real gh: "gh: x\n\n\n" — block is "gh: " + "x\n" + "\n").
		{"trailing blank diagnostic exact", `{"errors":["x",""]}`, "gh: x\n\n", true},
		{"trailing blank diagnostic with extra blanks", `{"errors":["x",""]}`, "gh: x\n\n\n\n", true},
		{"trailing blank diagnostic with hint", `{"errors":["x",""]}`, "gh: x\n\n\n" + scopeHint, true},
		// stderr shorter than the emitted block: the block is cut mid-line
		// ("gh: " + "x\n\n" truncated to "gh: x") — substring semantics fail
		// closed.
		{"trailing blank diagnostic cut mid-block", `{"errors":["x",""]}`, "gh: x", false},
		// stderr ending exactly at the diagnostic text (only gh's final line
		// terminator absent) still carries the complete block.
		{"trailing blank diagnostic without final terminator", `{"errors":["x",""]}`, "gh: x\n", true},
		{"trailing blank diagnostic followed by transport failure", `{"errors":["x",""]}`, "gh: x\n\ngh: unexpected EOF\n", false},
		// Multiline message with internal blank lines and status suffix
		// (real gh: "gh: line1\nline2\n\n (HTTP 422)\n").
		{"multiline message with internal blanks", `{"message":"line1\nline2\n\n"}`, "gh: line1\nline2\n\n (HTTP 422)\n", true},
		{"multiline message with hints", `{"message":"line1\nline2\n\n"}`, "gh: line1\nline2\n\n (HTTP 422)\n" + scopeHint, true},
		// Empty joined block (real gh: "gh: \n\n" for two empty objects).
		{"empty objects joined blank lines", `{"errors":[{},{}]}`, "gh: \n\n", true},
		{"empty objects with non-hint tail", `{"errors":[{},{}]}`, "gh: \n\njunk\n", false},
	}
	for _, c := range cases {
		if got := ghPostBodyCompletion(422, jsonCT422, c.body, c.stderr); got != c.want {
			t.Errorf("%s: ghPostBodyCompletion = %v, want %v", c.name, got, c.want)
		}
	}
}

// attRefusalScript builds an upload fake that answers the POST with the
// given raw stdout (a `gh api --include` shaped block), stderr text and
// exit code, after enforcing the strict invocation probe.
func attRefusalScript(stdout, stderr string, exitCode int) string {
	return `#!/bin/sh
` + attachmentFakeProbe + `
req_upload
printf '%s' '` + stdout + `'
printf '%s' '` + stderr + `' >&2
exit ` + strconv.Itoa(exitCode) + `
`
}

func TestGHUploadRefusalRequiresPositiveCompletion(t *testing.T) {
	const body23 = "incomplete fixture body"                 // exactly 23 bytes
	const body29 = `{"message":"payload refused"}`           // exactly 29 bytes
	const jsonCT = "Content-Type: application/json\r\n\r\n"  // gh structured path
	const plainCT = "Content-Type: text/plain\r\n\r\n"       // gh generic path
	const status = "HTTP/2.0 413 Request Entity Too Large\n" // typed refusal header
	const structured = "gh: payload refused (HTTP 413)\n"    // response-derived completion
	const transport = "unexpected EOF\n"                     // bare interrupted-transfer stderr
	cases := []struct {
		name       string
		stdout     string
		stderr     string
		exitCode   int
		wantReject bool
		wantCause  string
	}{
		{
			// The review loopback shape: typed 413 header declared
			// Content-Length: 500 but the transfer broke after 23 bytes.
			name:       "declared length not captured",
			stdout:     status + "Content-Length: 500\n" + plainCT + body23,
			stderr:     transport,
			exitCode:   1,
			wantReject: false,
			wantCause:  "unexpected EOF",
		},
		{
			// A declared length whose bytes were not captured vetoes the
			// refusal unconditionally — even against a matching gh line.
			name:       "length veto beats matching stderr line",
			stdout:     status + "Content-Length: 500\n" + plainCT + body23,
			stderr:     structured,
			exitCode:   1,
			wantReject: false,
			wantCause:  "incomplete",
		},
		{
			// Invalid framing (unparsable declared length) fails closed.
			name:       "invalid framing",
			stdout:     status + "Content-Length: abc\n" + plainCT + body23,
			stderr:     structured,
			exitCode:   1,
			wantReject: false,
			wantCause:  "incomplete",
		},
		{
			// Duplicate Content-Length headers (comma-joined or separate) are
			// invalid framing: fail closed.
			name:       "duplicate separate length headers",
			stdout:     status + "Content-Length: 23\nContent-Length: 23\n" + plainCT + body23,
			stderr:     structured,
			exitCode:   1,
			wantReject: false,
			wantCause:  "incomplete",
		},
		{
			// A matching byte count is NOT completion proof: HTTP/2 can fail
			// at frame or end-stream after all declared bytes were counted.
			// Transport stderr plus matching length stays ambiguous.
			name:       "matching declared length with transport failure",
			stdout:     status + "Content-Length: 23\n" + plainCT + body23,
			stderr:     transport,
			exitCode:   1,
			wantReject: false,
			wantCause:  "unexpected EOF",
		},
		{
			// Matching length plus the faithful completion diagnostic is the
			// definitive refusal.
			name:       "matching length with completion diagnostic",
			stdout:     status + "Content-Length: 29\n" + jsonCT + body29,
			stderr:     structured,
			exitCode:   1,
			wantReject: true,
			wantCause:  "payload refused",
		},
		{
			// No-length complete status control: chunked transfer, no
			// Content-Length at all, exact response-derived diagnostic.
			name:       "no length with completion diagnostic",
			stdout:     status + jsonCT + body29,
			stderr:     structured,
			exitCode:   1,
			wantReject: true,
			wantCause:  "payload refused",
		},
		{
			// The reviewer's chunked shape: the body ends on a well-formed
			// JSON document but the terminating chunk was omitted — gh exits
			// with a bare transport failure and NO completion diagnostic,
			// so the merely decodable body alone can never confirm.
			name:       "chunked fully decodable json with unexpected eof",
			stdout:     status + jsonCT + `{"message":"denied"}`,
			stderr:     transport,
			exitCode:   1,
			wantReject: false,
			wantCause:  "unexpected EOF",
		},
		{
			// Same shape with a gh-prefixed transport error: still not the
			// response-derived diagnostic, never a substring match.
			name:       "chunked decodable json with gh-prefixed transport error",
			stdout:     status + jsonCT + `{"message":"denied"}`,
			stderr:     "gh: unexpected EOF\n",
			exitCode:   1,
			wantReject: false,
			wantCause:  "unexpected EOF",
		},
		{
			// Chunked incomplete: no framing, no completion line, partial
			// body — fail closed.
			name:       "chunked incomplete statusless stderr",
			stdout:     status + jsonCT + `{"mess`,
			stderr:     "gh: unexpected EOF\n",
			exitCode:   1,
			wantReject: false,
			wantCause:  "unexpected EOF",
		},
		{
			// Chunked complete but plain-text body with silent stderr: no
			// completion evidence — fail closed.
			name:       "chunked complete plain body silent stderr",
			stdout:     status + plainCT + "payload refused",
			stderr:     "",
			exitCode:   1,
			wantReject: false,
			wantCause:  "payload refused",
		},
		{
			// A stderr diagnostic naming a DIFFERENT status is not
			// completion evidence for the typed status.
			name:       "stderr names a different status",
			stdout:     status + plainCT + "payload refused",
			stderr:     "gh: HTTP 503\n",
			exitCode:   1,
			wantReject: false,
			wantCause:  "incomplete",
		},
		{
			// Weak transport mentions ("code 413") are not status tokens.
			name:       "weak transport status mention",
			stdout:     status + plainCT + "payload refused",
			stderr:     "gh: dial tcp: connection refused upstream code 413 mystery\n",
			exitCode:   1,
			wantReject: false,
			wantCause:  "incomplete",
		},
		{
			// A clean exit never upgrades an incomplete capture either.
			name:       "exit zero with incomplete capture",
			stdout:     status + "Content-Length: 500\n" + plainCT + body23,
			stderr:     "",
			exitCode:   0,
			wantReject: false,
			wantCause:  "incomplete",
		},
		{
			name:       "exit zero with completion diagnostic",
			stdout:     status + "Content-Length: 29\n" + jsonCT + body29,
			stderr:     structured,
			exitCode:   0,
			wantReject: true,
			wantCause:  "payload refused",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := writeFakeGH(t, attRefusalScript(c.stdout, c.stderr, c.exitCode))
			t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
			src := filepath.Join(dir, "a.bin")
			if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
				t.Fatal(err)
			}
			g := &GH{Bin: filepath.Join(dir, "gh")}
			_, err := g.UploadAttachment(context.Background(), dir, 42, "a.bin", "image/png", src)
			if err == nil {
				t.Fatal("want error")
			}
			if got := errors.Is(err, ErrAttachmentRejected); got != c.wantReject {
				t.Fatalf("errors.Is(err, ErrAttachmentRejected) = %v, want %v: %v", got, c.wantReject, err)
			}
			msg := err.Error()
			if strings.Contains(msg, "\n") {
				t.Fatalf("diagnostic must stay single-line: %q", msg)
			}
			if !strings.Contains(msg, c.wantCause) {
				t.Fatalf("diagnostic lost the underlying cause %q: %s", c.wantCause, msg)
			}
			logged, readErr := os.ReadFile(filepath.Join(dir, "args.log"))
			if readErr != nil || strings.Count(string(logged), "CALL ") != 1 {
				t.Fatalf("want exactly one upload attempt (%v):\n%s", readErr, logged)
			}
		})
	}
}
