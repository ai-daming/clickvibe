package github

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

const intakeAssetFixture = "https://github.com/user-attachments/assets/0123abcd-1234-5678-9abc-def012345678"

func intakeAttachmentFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "attachment.png")
	if err := os.WriteFile(path, []byte{0x89, 0x50, 0x4e, 0x47, 0, 0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIntakeAttachmentUsesRepoIdentityAndProxy(t *testing.T) {
	path := intakeAttachmentFixture(t)
	t.Setenv("INTAKE_TEST_FILE", path)
	t.Setenv("INTAKE_TEST_ASSET", intakeAssetFixture)
	t.Setenv("GH_TOKEN", "ambient-token")
	t.Setenv("GH_ENTERPRISE_TOKEN", "ambient-enterprise-token")
	t.Setenv("GH_HOST", "unexpected.example.test")
	t.Setenv("GH_CONFIG_DIR", "/ambient/credential")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `
[ "$1 $2 $3 $4 $5" = 'api --hostname github.com --include --method' ] || exit 31
[ "$GH_CONFIG_DIR" = '/cfg/repo' ] && [ -z "$GH_TOKEN$GH_ENTERPRISE_TOKEN$GH_HOST" ] || exit 32
[ "$HTTPS_PROXY" = 'http://proxy.test:8080' ] && [ "$https_proxy" = "$HTTPS_PROXY" ] || exit 33
case ",$NO_PROXY," in *,allowed.example.test,*) ;; *) exit 34 ;; esac
[ "$GH_PROMPT_DISABLED" = 1 ] && [ "$GIT_TERMINAL_PROMPT" = 0 ] || exit 35
if [ "$6" = GET ]; then
  [ "$#" -eq 7 ] && [ "$7" = 'repos/example/repo' ] || exit 36
  printf 'HTTP/2.0 200 OK\nContent-Type: application/json\r\n\r\n{"id":981}'
else
  [ "$6 $7" = 'POST --input' ] && [ "$9" = '--header' ] && [ "${10}" = 'Content-Type: application/octet-stream' ] || exit 37
  cmp "$INTAKE_TEST_FILE" "$8" || exit 38
  [ "$#" -eq 11 ] && [ "${11}" = 'https://uploads.github.com/user-attachments/assets?content_type=image%2Fpng&name=diagram+%26+review.png&repository_id=981' ] || exit 39
  printf 'HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n{"url":"%s"}' "$INTAKE_TEST_ASSET"
fi
`)
	client := New(nil)
	client.Proxy = config.Proxy{URL: "http://proxy.test:8080", NoProxy: []string{"allowed.example.test"}}
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	gotID, err := client.IntakeRepositoryID(t.Context(), repo)
	if err != nil || gotID != 981 {
		t.Fatalf("lookup id = %d, %v", gotID, err)
	}
	got, err := client.UploadIntakeAttachment(t.Context(), repo, gotID, "diagram & review.png", "image/png", path)
	if err != nil || got != intakeAssetFixture {
		t.Fatalf("upload = %q, %v", got, err)
	}
	if calls := callCount(t, counter); calls != 2 {
		t.Fatalf("gh calls = %d, want one GET and one POST", calls)
	}
}

func TestIntakeAttachmentClassifiesOnlyCompletedRefusals(t *testing.T) {
	const header = "HTTP/2.0 422 Unprocessable Entity\nContent-Type: application/json\r\n"
	const body = `{"message":"Invalid image"}`
	const finished = "gh: Invalid image (HTTP 422)\n"
	for _, tc := range []struct {
		name, stdout, stderr, exit string
		definitive                 bool
	}{
		{"complete structured", header + "\r\n" + body, finished, "exit 1", true},
		{"complete generic", header + "\r\n" + body, "gh: HTTP 422\n", "exit 1", true},
		{"headers only", header, finished, "exit 1", false},
		{"no post-body marker", header + "\r\n" + body, "gh: unexpected EOF\n", "exit 1", false},
		{"contradictory length", header + "Content-Length: 99\r\n\r\n" + body, finished, "exit 1", false},
		{"duplicate length", header + "Content-Length: 1, 1\r\n\r\n" + body, finished, "exit 1", false},
		{"signaled process", header + "\r\n" + body, finished, `kill -TERM "$$"`, false},
		{"unconfirmed success", "HTTP/2.0 201 Created\nContent-Type: application/json\r\n\r\n" + `{"url":"https://user:secret@example.test"}`, "", "exit 0", false},
		{"transport error", "", "gh: connection lost with token=SECRET_SENTINEL\n", "exit 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("INTAKE_TEST_STDOUT", tc.stdout)
			t.Setenv("INTAKE_TEST_STDERR", tc.stderr)
			countingGH(t, counter, `printf '%s' "$INTAKE_TEST_STDOUT"; printf '%s' "$INTAKE_TEST_STDERR" >&2; `+tc.exit)
			client := New(nil)
			repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
			got, err := client.UploadIntakeAttachment(t.Context(), repo, 981, "image.png", "image/png", intakeAttachmentFixture(t))
			if got != "" || err == nil || errors.Is(err, ErrIntakeAttachmentRejected) != tc.definitive {
				t.Fatalf("upload = %q, %v, definitive expected %v", got, err, tc.definitive)
			}
			if strings.ContainsAny(err.Error(), "\r\n\t") || strings.Contains(err.Error(), "SECRET_SENTINEL") || strings.Contains(err.Error(), "user:secret") {
				t.Fatal("upload error contained unsafe diagnostic content")
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Fatalf("gh calls = %d, want a single POST", calls)
			}
		})
	}
}

func TestIntakeRepositoryIDDoesNotClassifyUploadRefusal(t *testing.T) {
	fakeGH(t, `printf 'HTTP/2.0 403 Forbidden\nContent-Type: application/json\r\n\r\n{"message":"Denied"}'; printf 'gh: Denied (HTTP 403)\n' >&2; exit 1`)
	client := New(nil)
	got, err := client.IntakeRepositoryID(t.Context(), config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"})
	if got != 0 || err == nil || errors.Is(err, ErrIntakeAttachmentRejected) || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("lookup id = %d, %v", got, err)
	}
}

func TestIntakeAttachmentValidatesBeforeLaunchingCLI(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	countingGH(t, counter, "exit 1")
	client := New(nil)
	repo := config.Repo{Repo: "example/repo", GHConfigDir: "/cfg/repo"}
	path := intakeAttachmentFixture(t)
	for _, tc := range []struct {
		repo                config.Repo
		id                  int64
		name, content, path string
	}{
		{config.Repo{Repo: "example/repo"}, 981, "image.png", "image/png", path},
		{repo, 0, "image.png", "image/png", path},
		{repo, 981, "image\n.png", "image/png", path},
		{repo, 981, "image.png", "image\n/png", path},
		{repo, 981, "image.png", "image/png", filepath.Dir(path)},
	} {
		got, err := client.UploadIntakeAttachment(t.Context(), tc.repo, tc.id, tc.name, tc.content, tc.path)
		if got != "" || err == nil || errors.Is(err, ErrIntakeAttachmentRejected) {
			t.Fatalf("upload input validation = %q, %v", got, err)
		}
	}
	if calls := callCount(t, counter); calls != 0 {
		t.Fatalf("gh calls = %d, want no calls", calls)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := client.IntakeRepositoryID(ctx, repo); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup = %v", err)
	}
}
