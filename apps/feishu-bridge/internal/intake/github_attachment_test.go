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

// attachmentFakeProbe is the strict-environment probe used by every
// attachment fake: ambient GitHub credentials/host overrides must never
// reach attachment operations (even with an empty cfgDir), non-interactive
// gates must be set, and every invocation is logged plus the GH_CONFIG_DIR
// in effect. It also extracts the --input file path into ATT_INPUT.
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
	ok := "https://github.com/user-attachments/assets/" + attUUID
	if err := validateAttachmentURL(ok); err != nil {
		t.Fatalf("validateAttachmentURL(%q) = %v, want nil", ok, err)
	}
	for _, bad := range []string{
		"",
		"http://github.com/user-attachments/assets/" + attUUID,                             // not https
		"ftp://github.com/user-attachments/assets/" + attUUID,                              // wrong scheme
		"https://github.com.evil/user-attachments/assets/" + attUUID,                       // host suffix
		"https://evil.github.com/user-attachments/assets/" + attUUID,                       // host prefix
		"https://user@github.com/user-attachments/assets/" + attUUID,                       // credentials
		"https://github.com:443/user-attachments/assets/" + attUUID,                        // port
		"https://github.com/user-attachments/assets/" + attUUID + "?x=1",                   // query
		"https://github.com/user-attachments/assets/" + attUUID + "#frag",                  // fragment
		"https://github.com/user-attachments/files/" + attUUID,                             // wrong collection
		"https://github.com/attachments/assets/" + attUUID,                                 // wrong first segment
		"https://github.com/user-attachments/assets/",                                      // empty id
		"https://github.com/user-attachments/assets/0123ABCD-1234-5678-9ABC-DEF012345678",  // uppercase id
		"https://github.com/user-attachments/assets/12345",                                 // not a uuid
		"https://github.com/user-attachments/assets/" + attUUID + "/extra",                 // extra segment
		"https://github.com//user-attachments/assets/" + attUUID,                           // double slash
		"https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678/", // trailing slash
		"https://github.com/user-attachments/assets/xx/../" + attUUID,                      // traversal
		"https://github.com/user-attachments/assets/%31%32",                                // percent-encoding
		"https://github.com/user-attachments/assets/" + attUUID + "%00",                    // encoded nul
		"https://github.com/user-attachments/assets/%zz",                                   // unparseable escape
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

func TestHTTPStatusLine(t *testing.T) {
	cases := []struct {
		stdout string
		want   int
		wantOK bool
	}{
		{"HTTP/2.0 413 Request Entity Too Large\n", 413, true},
		{"HTTP/1.1 200 OK\n", 200, true},
		{"HTTP/2 201\r\n", 201, true},
		{"HTTP/2.0 40\n", 0, false},              // partial status
		{"HTTP/2.0 41", 0, false},                // partial status
		{"", 0, false},                           // empty stdout
		{"gh: 403 upstream said so\n", 0, false}, // text only, no status line
		{"HTTP/2.0 OK\n", 0, false},              // no code
		{"status HTTP/2.0 403\n", 0, false},      // not at line start
		{"HTTP/2.0 9999\n", 0, false},            // out of range
		{"  HTTP/2.0 403\n", 0, false},           // leading junk
	}
	for _, c := range cases {
		got, ok := httpStatusLine(c.stdout)
		if got != c.want || ok != c.wantOK {
			t.Errorf("httpStatusLine(%q) = (%d,%v), want (%d,%v)", c.stdout, got, ok, c.want, c.wantOK)
		}
	}
}

func TestAPIBodyAfterHeaders(t *testing.T) {
	withCRLF := "HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n{\"id\":7}"
	if got := string(apiBodyAfterHeaders(withCRLF)); got != `{"id":7}` {
		t.Fatalf("CRLF body split wrong: %q", got)
	}
	withLF := "HTTP/1.1 200 OK\nContent-Type: application/json\n\n{\"id\":8}"
	if got := string(apiBodyAfterHeaders(withLF)); got != `{"id":8}` {
		t.Fatalf("LF body split wrong: %q", got)
	}
	if apiBodyAfterHeaders("HTTP/2.0 200 OK\n") != nil {
		t.Fatal("missing separator must yield nil body")
	}
}

func TestGHRepositoryIDFake(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
if [ "$1" = "api" ] && [ "$2 $3" = "--hostname github.com" ] && [ "$4" = "--include" ] \
   && [ "$5 $6" = "--method GET" ] && [ "$7" = "repos/o/r" ]; then
  resp "HTTP/2.0 200 OK" '{"id":987654,"name":"r"}'
  exit 0
fi
echo "unexpected args secret=TOPSECRET" >&2
exit 1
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

func TestGHRepositoryIDRefusalsAndRejects(t *testing.T) {
	mk := func(code int, stderrLine string) (*GH, string) {
		dir := writeFakeGH(t, strings.NewReplacer("GHIT_CODE", strconv.Itoa(code), "GHIT_STDERR", stderrLine).Replace(`#!/bin/sh
`+attachmentFakeProbe+attResp+`
resp "HTTP/2.0 GHIT_CODE Code" '{"message":"nope"}'
GHIT_STDERR
exit 1
`))
		t.Setenv("GHIT_LOG", filepath.Join(dir, "args.log"))
		return &GH{Bin: filepath.Join(dir, "gh")}, dir
	}
	// 404 and 403 are definitive refusals for the repository lookup.
	for _, code := range []int{400, 403, 404} {
		g, dir := mk(code, fmt.Sprintf("echo 'gh: nope (HTTP %d)' >&2", code))
		_, err := g.RepositoryID(context.Background(), dir, "o/r")
		if !errors.Is(err, ErrAttachmentRejected) {
			t.Fatalf("RepositoryID HTTP %d: err=%v, want ErrAttachmentRejected", code, err)
		}
	}
	// Other typed statuses must NOT be refusals.
	for _, code := range []int{401, 429, 500, 503} {
		g, dir := mk(code, fmt.Sprintf("echo 'gh: transient (HTTP %d)' >&2", code))
		_, err := g.RepositoryID(context.Background(), dir, "o/r")
		if err == nil || errors.Is(err, ErrAttachmentRejected) {
			t.Fatalf("RepositoryID HTTP %d: err=%v, want non-refusal error", code, err)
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
header=""
prev=""
for a in "$@"; do
  [ "$prev" = "--header" ] && header="$a"
  prev="$a"
done
endpoint="$prev"
if [ "$1" = "api" ] && [ "$2 $3" = "--hostname github.com" ] && [ "$4 $5" = "--method POST" ] \
   && [ "$6" = "--input" ] && [ -n "$ATT_INPUT" ] \
   && [ "$header" = "Content-Type: application/octet-stream" ] \
   && [ "$endpoint" = "https://uploads.github.com/user-attachments/assets?content_type=image%2Fpng&name=shot+1.png&repository_id=42" ]; then
  cat "$ATT_INPUT" > "$GHIT_BIN_OUT"
  resp "HTTP/2.0 201 Created" '{"url":"https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678"}'
  exit 0
fi
echo "unexpected upload args secret=TOPSECRET" >&2
exit 1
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

func TestGHUploadAttachmentEmptyCfgDirStrictEnv(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
resp "HTTP/2.0 201 Created" '{"url":"https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678"}'
exit 0
`)
	log := filepath.Join(dir, "args.log")
	t.Setenv("GHIT_LOG", log)
	t.Setenv("GH_TOKEN", "ambient-secret-xyz")
	t.Setenv("GH_CONFIG_DIR", "/ambient/config")
	src := filepath.Join(dir, "a.bin")
	if err := os.WriteFile(src, []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := &GH{Bin: filepath.Join(dir, "gh")}
	if _, err := g.UploadAttachment(context.Background(), "", 1, "a.bin", "application/octet-stream", src); err != nil {
		t.Fatalf("UploadAttachment(empty cfgDir): %v", err)
	}
	logged, _ := os.ReadFile(log)
	if !strings.Contains(string(logged), "CONFIG=") || strings.Contains(string(logged), "CONFIG=/ambient/config") {
		t.Fatalf("empty cfgDir env routing wrong:\n%s", logged)
	}
}

func TestGHUploadAttachmentRefusalStatuses(t *testing.T) {
	for _, code := range []int{400, 403, 404, 413, 415, 422} {
		dir := writeFakeGH(t, strings.NewReplacer("GHIT_CODE", strconv.Itoa(code)).Replace(`#!/bin/sh
`+attachmentFakeProbe+attResp+`
resp "HTTP/2.0 GHIT_CODE Refused" '{"message":"payload refused"}'
echo 'gh: upload denied by policy token=ambient-secret-xyz ref https://uploads.evil.test/x?secret=TOPSECRET' >&2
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
		if !strings.Contains(msg, fmt.Sprintf("HTTP %d", code)) || !strings.Contains(msg, "denied by policy") {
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
			// Canceled process: killed before printing anything.
			name: "killed process",
			script: `#!/bin/sh
` + attachmentFakeProbe + `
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
		"http://github.com/user-attachments/assets/" + attUUID,
		"https://evil.com/user-attachments/assets/" + attUUID,
		"https://github.com/user-attachments/files/" + attUUID,
		"https://github.com/user-attachments/assets/0123ABCD-1234-5678-9ABC-DEF012345678",
		attURL + "?x=1",
		"",
	} {
		dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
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
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
resp "HTTP/2.0 201 Created" 'not json'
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
		t.Fatalf("invalid response body err=%v", err)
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

func TestGHUploadAttachmentOneAttemptOnFailure(t *testing.T) {
	dir := writeFakeGH(t, `#!/bin/sh
`+attachmentFakeProbe+attResp+`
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
