package github

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestCreateIssueSendsLiteralFields(t *testing.T) {
	const title = `@title {owner} = "quoted"`
	const body = "@-\n## Steps\n\n- [ ] [{repo}](https://example.test/?a=b&c=d) {{branch}}\n" +
		"```sh\nprintf '%s' \"$(literal)\"\n```\n"
	const webURL = "https://github.com/Source/Project/issues/23"
	const responseTitle = "Title returned by GitHub"
	for _, tc := range []struct {
		name  string
		label string
		names []string
	}{
		{name: "without required label", names: []string{}},
		{name: "with required label", label: "@ready {repo} = yes", names: []string{"@Ready {repo} = yes", "triage"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("EXPECTED_TITLE", title)
			t.Setenv("EXPECTED_BODY", body)
			t.Setenv("EXPECTED_LABEL", tc.label)
			t.Setenv("GH_TOKEN", "ambient-fixture")
			t.Setenv("GH_CONFIG_DIR", "/cfg/ambient")
			countingGH(t, counter, `
[ "$1" = 'api' ] && [ "$2" = '--hostname' ] && [ "$3" = 'github.com' ] &&
[ "$4" = 'repos/source/project/issues' ] && [ "$5" = '--method' ] && [ "$6" = 'POST' ] &&
[ "$7" = '-f' ] && [ "$8" = "title=$EXPECTED_TITLE" ] &&
[ "$9" = '-f' ] && [ "${10}" = "body=$EXPECTED_BODY" ] || exit 31
[ "$GH_CONFIG_DIR" = '/cfg/source' ] && [ -z "$GH_TOKEN" ] &&
[ "$HTTPS_PROXY" = 'http://proxy.test:8080' ] || exit 32
if [ -n "$EXPECTED_LABEL" ]; then
  [ "$#" -eq 12 ] && [ "${11}" = '-f' ] && [ "${12}" = "labels[]=$EXPECTED_LABEL" ] || exit 33
  labels='[{"name":"@Ready {repo} = yes"},{"name":"triage"}]'
else
  [ "$#" -eq 10 ] || exit 34
  labels='[]'
fi
printf '{"number":23,"html_url":"https://github.com/Source/Project/issues/23","url":"https://api.github.com/repos/Source/Project/issues/23","title":"Title returned by GitHub","labels":%s}\n' "$labels"
`)
			client := New(nil)
			client.Proxy = config.Proxy{URL: "http://proxy.test:8080"}
			repo := config.Repo{Repo: "source/project", GHConfigDir: "/cfg/source", RequiredLabel: tc.label}
			got, err := client.CreateIssue(t.Context(), repo, title, body)
			if err != nil {
				t.Fatal(err)
			}
			if got.Number != 23 || got.URL != webURL || got.Title != responseTitle || !slices.Equal(got.Labels, tc.names) {
				t.Errorf("unexpected created issue: %+v", got)
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Errorf("gh calls = %d, want 1", calls)
			}
		})
	}
}

func TestCreateIssueRejectsUnconfirmedResponses(t *testing.T) {
	const url = "https://github.com/source/project/issues/23"
	const responseFixture = `{"number":%d,"title":"%s","html_url":"%s"%s}`
	const emptyLabels = `,"labels":[]`
	const secret = "ghp_RESPONSE_FIXTURE"
	repo := config.Repo{Repo: "source/project"}
	for _, tc := range []struct {
		name     string
		response string
	}{
		{"malformed JSON", "{\n" + secret},
		{"missing labels", fmt.Sprintf(responseFixture, 23, secret, url, "")},
		{"null labels", fmt.Sprintf(responseFixture, 23, secret, url, `,"labels":null`)},
		{"invalid label", fmt.Sprintf(responseFixture, 23, secret, url, `,"labels":[{}]`)},
		{"missing title", fmt.Sprintf(responseFixture, 23, "", url, emptyLabels)},
		{"missing web URL", fmt.Sprintf(responseFixture, 23, secret, "", emptyLabels)},
		{"nonpositive number", fmt.Sprintf(responseFixture, 0, secret, url, emptyLabels)},
		{"wrong number", fmt.Sprintf(responseFixture, 24, secret, url, emptyLabels)},
		{"wrong repository", fmt.Sprintf(responseFixture, 23, secret, "https://github.com/other/project/issues/23", emptyLabels)},
		{"wrong host", fmt.Sprintf(responseFixture, 23, secret, "https://github.com.example.test/source/project/issues/23", emptyLabels)},
		{"insecure scheme", fmt.Sprintf(responseFixture, 23, secret, "http://github.com/source/project/issues/23", emptyLabels)},
		{"unparseable URL", fmt.Sprintf(responseFixture, 23, secret, "https://github.com/source/project/issues/%ZZ", emptyLabels)},
		{"encoded path", fmt.Sprintf(responseFixture, 23, secret, "https://github.com/source%2Fproject/issues/23", emptyLabels)},
		{"pull request", fmt.Sprintf(responseFixture, 23, secret, url, emptyLabels+`,"pull_request":{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counter := filepath.Join(t.TempDir(), "calls")
			t.Setenv("ISSUE_RESPONSE", tc.response)
			countingGH(t, counter, "printf '%s\\n' \"$ISSUE_RESPONSE\"\n")
			got, err := New(nil).CreateIssue(t.Context(), repo, "Title", "Body")
			if err == nil || !strings.HasPrefix(err.Error(), "create issue: outcome uncertain: ") {
				t.Fatalf("want an uncertain creation outcome, got %+v, %v", got, err)
			}
			if strings.ContainsAny(err.Error(), "\r\n\t") || strings.Contains(err.Error(), secret) || len(err.Error()) > 120 {
				t.Fatal("uncertain outcome includes unsafe response data")
			}
			if calls := callCount(t, counter); calls != 1 {
				t.Errorf("gh calls = %d, want 1", calls)
			}
		})
	}
}

func TestCreateIssueDoesNotRetryNetworkFailure(t *testing.T) {
	repo := config.Repo{Repo: "source/project"}
	counter := filepath.Join(t.TempDir(), "calls")
	countingGH(t, counter, `
[ "$*" = 'api --hostname github.com repos/source/project/issues --method POST -f title=Title -f body=Body' ] || exit 31
printf 'gh: read tcp: connection reset by peer\n' >&2
exit 1
`)
	client := New(nil)
	client.retryDelays = &[2]time.Duration{time.Millisecond, time.Millisecond}
	_, err := client.CreateIssue(t.Context(), repo, "Title", "Body")
	var cli *commandError
	if !errors.As(err, &cli) || !cli.retryable() || cli.Mode() != ModeSingle || cli.Attempt() != 1 {
		t.Fatalf("want transient network failure from one single-mode attempt, got %v", err)
	}
	if !strings.HasPrefix(err.Error(), "create issue:") || !strings.Contains(err.Error(), "connection reset by peer") {
		t.Errorf("lost phase or bounded cause: %v", err)
	}
	if calls := callCount(t, counter); calls != 1 {
		t.Errorf("gh calls = %d, want 1", calls)
	}
}
