package github

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestPRChangedPathsScopedRead(t *testing.T) {
	const wantArgs = "api --hostname github.com repos/acme/project/pulls/17/files?per_page=100 --method GET"
	fakeGH(t, `[ "$GH_CONFIG_DIR" = /isolated/pr-files ] || exit 31
[ "$*" = 'api --hostname github.com repos/acme/project/pulls/17/files?per_page=100 --method GET' ] || exit 32
printf '%s' '[{"filename":"src/new.go","status":"renamed","previous_filename":"protected/old.go"},{"filename":"obsolete","status":"removed"}]'
`)
	repo := config.Repo{Repo: "acme/project", GHConfigDir: "/isolated/pr-files"}
	got, err := New(nil).GetPRChangedPaths(t.Context(), repo, 17)
	if want := []string{"src/new.go", "protected/old.go", "obsolete"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("%s returned %v, %v, want %v", wantArgs, got, err, want)
	}
}

func TestPRChangedPathsRejectsIndeterminateResponse(t *testing.T) {
	const entry = `{"filename":"secret-payload","status":"modified"}`
	for _, tt := range []struct {
		name, response, cause string
	}{
		{"full page", "[" + strings.Repeat(entry+",", 99) + entry + "]", "100-file limit"},
		{"broken JSON", `[{"filename":"secret-payload"`, "valid JSON file list"},
		{"null", "null", "valid JSON file list"},
		{"object", `{"message":"secret-payload"}`, "valid JSON file list"},
		{"missing entry", "[null]", "filename"},
		{"missing filename", `[{"status":"added"}]`, "filename"},
		{"invalid path", `[{"filename":"safe/../secret-payload","status":"added"}]`, "filename"},
		{"invalid Unicode", `[{"filename":"\ud800","status":"added"}]`, "filename"},
		{"duplicate row", "[" + entry + "," + entry + "]", "duplicate"},
		{"missing status", `[{"filename":"secret-payload"}]`, "status"},
		{"unknown status", `[{"filename":"name","status":"secret-payload"}]`, "status"},
		{"missing rename source", `[{"filename":"secret-payload","status":"renamed"}]`, "previous filename"},
		{"invalid rename source", `[{"filename":"new","status":"renamed","previous_filename":"/secret-payload"}]`, "previous filename"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PR_FILES_RESPONSE", tt.response)
			fakeGH(t, `printf '%s' "$PR_FILES_RESPONSE"`)
			got, err := New(nil).GetPRChangedPaths(t.Context(), config.Repo{Repo: "acme/project"}, 17)
			if got != nil || err == nil || !strings.Contains(err.Error(), tt.cause) || strings.Contains(err.Error(), "secret-payload") {
				t.Fatalf("expected payload-free %q refusal, got %v, %v", tt.cause, got, err)
			}
		})
	}
	t.Run("empty array is determinate", func(t *testing.T) {
		fakeGH(t, `printf '[]'`)
		if paths, err := New(nil).GetPRChangedPaths(t.Context(), config.Repo{Repo: "acme/project"}, 17); err != nil || paths == nil || len(paths) != 0 {
			t.Fatalf("empty array returned %v, %v", paths, err)
		}
	})
}

func TestPRChangedPathsRetriesOnlyBoundedGETAndWrapsDiagnostic(t *testing.T) {
	for _, tt := range []struct {
		status string
		calls  int
	}{{"503", 3}, {"403", 1}} {
		t.Run(tt.status, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("PR_FILES_HTTP_STATUS", tt.status)
			countingGH(t, counter, `[ "$*" = 'api --hostname github.com repos/acme/project/pulls/17/files?per_page=100 --method GET' ] || exit 31
printf 'gh: cannot read changed files (HTTP %s)\nAuthorization: Bearer ghp_fixture_private\n%0300d\n' "$PR_FILES_HTTP_STATUS" 0 >&2
exit 1
`)
			c := New(nil)
			c.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
			_, err := c.GetPRChangedPaths(t.Context(), config.Repo{Repo: "acme/project"}, 17)
			var d Diagnostic
			if !errors.As(err, &d) || d.Mode() != ModeRead || d.Attempt() != tt.calls {
				t.Fatalf("expected typed read diagnostic from attempt %d, got %v", tt.calls, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "cannot read changed files (HTTP "+tt.status+")") ||
				!strings.Contains(msg, "[REDACTED]") || strings.Contains(msg, "ghp_fixture_private") ||
				strings.ContainsAny(msg, "\r\n") || len(msg) > 320 {
				t.Fatalf("unsafe or incomplete diagnostic %q", msg)
			}
			if calls := callCount(t, counter); calls != tt.calls {
				t.Fatalf("got %d GETs, want %d", calls, tt.calls)
			}
		})
	}
}

func TestPRChangedPathsRejectsInvalidRequestBeforeCLI(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "called")
	t.Setenv("PR_FILES_CALLS", calls)
	fakeGH(t, `touch "$PR_FILES_CALLS"`)
	c := New(nil)
	if _, err := c.GetPRChangedPaths(t.Context(), config.Repo{Repo: "acme/project"}, 0); err == nil {
		t.Fatal("accepted nonpositive PR number")
	}
	if _, err := c.GetPRChangedPaths(t.Context(), config.Repo{Repo: "acme/project?query"}, 17); err == nil {
		t.Fatal("accepted malformed repo name")
	}
	if _, err := os.Stat(calls); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid requests reached gh: %v", err)
	}
}
