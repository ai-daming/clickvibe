package github

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The diagnosis reads the PR state, the check runs of the exact head and
// then the failure evidence of each failed required job. All commands are
// simulated through the fake gh and asserted through the call log.
func diagRules(view, runs, annotations, log string) []fakeRule {
	return []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", view + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", runs + "\\n", ""},
		{"api repos/acme/demo/check-runs/77/annotations*", "0", annotations + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "0", log + "\\n", ""},
	}
}

const diagRollup = `{"headRefOid":"aaa111","statusCheckRollup":[` +
	`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"},` +
	`{"__typename":"CheckRun","name":"ci/lint","status":"COMPLETED","conclusion":"SUCCESS"},` +
	`{"__typename":"StatusContext","context":"ci/vet","state":"FAILURE"}]}`

func TestCIDiagCollectsFailedJobs(t *testing.T) {
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", `build failed: cannot find package\nsee the step above`)...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go", "ci/vet"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Head != "aaa111" {
		t.Fatalf("diagnosis must bind the exact candidate: %+v", d)
	}
	if len(d.Failed) != 2 {
		t.Fatalf("expected the two failed required jobs, got %+v", d.Failed)
	}
	if d.Failed[0].Job != "ci/go" || !strings.Contains(d.Failed[0].Log, "cannot find package") {
		t.Fatalf("the check-run failure lost its log tail: %+v", d.Failed[0])
	}
	if d.Failed[0].Cause == "" {
		t.Fatalf("the check-run failure must carry a cause: %+v", d.Failed[0])
	}
	if d.Failed[1].Job != "ci/vet" || d.Failed[1].Log != "" || d.Failed[1].Cause == "" {
		t.Fatalf("a commit status has no log to fetch, but keeps its cause: %+v", d.Failed[1])
	}
	if d.Note != "" {
		t.Fatalf("a complete diagnosis needs no note: %+v", d)
	}
	if hasCall(t, "api repos/acme/demo/check-runs/77/annotations") {
		t.Fatal("the actions log made annotations redundant")
	}
}

func TestCIDiagRejectsEmptyHead(t *testing.T) {
	// A diagnosis without a candidate head pins nothing: it is refused
	// before any command runs.
	fakeBin(t, diagRules(diagRollup, "", "", "")...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: ""})
	if err == nil {
		t.Fatal("an empty candidate head must be refused")
	}
	if d.Head != "" {
		t.Fatalf("the caller keeps its own binding: %+v", d)
	}
	if lines := logLines(t); len(lines) != 0 {
		t.Fatalf("no command may run for an empty head: %v", lines)
	}
}

func TestCIDiagRefusesChangedHead(t *testing.T) {
	stale := strings.Replace(diagRollup, `"headRefOid":"aaa111"`, `"headRefOid":"zzz999"`, 1)
	fakeBin(t, diagRules(stale, `{"total_count":1,"check_runs":[]}`, "", "")...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err == nil {
		t.Fatal("a diagnosis of another head must be refused")
	}
	if d.Head != "aaa111" {
		t.Fatalf("the caller keeps its own candidate binding: %+v", d)
	}
	if hasCall(t, "api repos/acme/demo/commits/aaa111/check-runs") {
		t.Fatal("no evidence may be fetched for a changed candidate")
	}
}

func TestCIDiagFallsBackToAnnotationsAndKeepsKnownCause(t *testing.T) {
	// ci/go has no actions URL: annotations are the only evidence source,
	// and a failing annotations read is retried once before the diagnosis
	// keeps the known cause without a log.
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0",
			`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111"}]}` + "\\n", ""},
		{"@1:api repos/acme/demo/check-runs/77/annotations*", "1", "", "gh: HTTP 502\\n"},
		{"@2:api repos/acme/demo/check-runs/77/annotations*", "1", "", "gh: HTTP 502\\n"},
	}...)
	old := diagRetryDelay
	diagRetryDelay = time.Millisecond
	defer func() { diagRetryDelay = old }()
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("an unreadable log must not fail the diagnosis: %v", err)
	}
	if len(d.Failed) != 1 || d.Failed[0].Job != "ci/go" || d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("the known cause survives the unreadable evidence: %+v", d.Failed)
	}
	if d.Note == "" || strings.Contains(d.Note, "\n") {
		t.Fatalf("the fetch limitation must be a bounded single line: %+v", d)
	}
	full := strings.Join(logLines(t), "\n")
	if strings.Count(full, "check-runs/77/annotations") != 2 {
		t.Fatalf("the annotations read needs exactly one bounded retry: %s", full)
	}
}

func TestCIDiagBoundsLongLogAndRedactsSecrets(t *testing.T) {
	var lines []string
	for i := 0; i < 100; i++ {
		lines = append(lines, strings.Repeat("x", 300))
	}
	lines[97] = "token ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP in the middle"
	lines[98] = "push to https://bot:s3cret@github.com/acme/demo"
	lines[99] = "FINAL ROOT CAUSE: build failed"
	log := strings.ReplaceAll(strings.Join(lines, "\n"), "\n", "\\n")
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		`[{"message":"ANNOTATION-DISREGARDED"}]`, log)...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	for _, leak := range []string{"ghp_", "s3cret", strings.Repeat("x", 300)} {
		if strings.Contains(got, leak) {
			t.Fatalf("the log tail leaks or keeps an overlong line: %q", got[:100])
		}
	}
	if !strings.Contains(got, "FINAL ROOT CAUSE: build failed") {
		t.Fatalf("the tail must keep the last lines: %q", got)
	}
	if n := len([]rune(got)); n > maxDiagLines*(maxDiagCols+20)+maxDiagLogChars {
		t.Fatalf("the tail exceeds its bound: %d runes", n)
	}
	if strings.HasPrefix(got, strings.Repeat("x", 50)) && !strings.HasPrefix(got, "…") {
		t.Fatalf("a clamped line marks its cut: %q", got[:20])
	}
}

func TestCIDiagBoundsJobsAndNotesTheRest(t *testing.T) {
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/e","status":"COMPLETED","conclusion":"FAILURE"},` +
		`{"__typename":"CheckRun","name":"ci/d","status":"COMPLETED","conclusion":"FAILURE"},` +
		`{"__typename":"CheckRun","name":"ci/c","status":"COMPLETED","conclusion":"FAILURE"},` +
		`{"__typename":"CheckRun","name":"ci/b","status":"COMPLETED","conclusion":"FAILURE"},` +
		`{"__typename":"CheckRun","name":"ci/a","status":"COMPLETED","conclusion":"FAILURE"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":5,"check_runs":[` +
			`{"id":1,"name":"ci/a","status":"completed","conclusion":"failure","head_sha":"aaa111"},` +
			`{"id":2,"name":"ci/b","status":"completed","conclusion":"failure","head_sha":"aaa111"},` +
			`{"id":3,"name":"ci/c","status":"completed","conclusion":"failure","head_sha":"aaa111"},` +
			`{"id":4,"name":"ci/d","status":"completed","conclusion":"failure","head_sha":"aaa111"},` +
			`{"id":5,"name":"ci/e","status":"completed","conclusion":"failure","head_sha":"aaa111"}]}` + "\\n", ""},
		{"api repos/acme/demo/check-runs/*/annotations*", "0", `[{"message":"boom"}]` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/a", "ci/b", "ci/c", "ci/d", "ci/e"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if len(d.Failed) != 5 {
		t.Fatalf("every failed required job stays listed: %+v", d.Failed)
	}
	for i, f := range d.Failed {
		want := string(rune('a' + i))
		if f.Job != "ci/"+want {
			t.Fatalf("jobs must stay sorted: %+v", d.Failed)
		}
		if i < maxDiagJobs && f.Log == "" {
			t.Fatalf("the first %d jobs carry evidence: %+v", maxDiagJobs, d.Failed)
		}
		if i >= maxDiagJobs && f.Log != "" {
			t.Fatalf("evidence stays bounded to %d jobs: %+v", maxDiagJobs, d.Failed)
		}
	}
	if d.Note == "" || !strings.Contains(d.Note, "2") {
		t.Fatalf("the undiagnosed remainder must be noted: %+v", d)
	}
}

func TestCIDiagRecoversFromOneTransientFailure(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0",
			`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111"}]}` + "\\n", ""},
		{"@1:api repos/acme/demo/check-runs/77/annotations*", "1", "", "gh: HTTP 502\\n"},
		{"@2:api repos/acme/demo/check-runs/77/annotations*", "0", `[{"message":"boom: compile error"}]` + "\\n", ""},
	}...)
	old := diagRetryDelay
	diagRetryDelay = time.Millisecond
	defer func() { diagRetryDelay = old }()
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Log == "" || !strings.Contains(d.Failed[0].Log, "compile error") || d.Note != "" {
		t.Fatalf("one transient failure must recover: %+v", d)
	}
	full := strings.Join(logLines(t), "\n")
	if strings.Count(full, "check-runs/77/annotations") != 2 {
		t.Fatalf("exactly one bounded retry: %s", full)
	}
}

func TestCIDiagKeepsCausesWhenListingUnreadable(t *testing.T) {
	// The check-run listing of the exact head fails on both attempts: the
	// failed jobs stay listed with their known cause, no log is fetched,
	// and the limitation is noted — the diagnosis never blocks.
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"@1:api repos/acme/demo/commits/aaa111/check-runs*", "1", "", "gh: HTTP 502\\n"},
		{"@2:api repos/acme/demo/commits/aaa111/check-runs*", "1", "", "gh: HTTP 502\\n"},
	}...)
	old := diagRetryDelay
	diagRetryDelay = time.Millisecond
	defer func() { diagRetryDelay = old }()
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("an unreadable listing must not fail the diagnosis: %v", err)
	}
	if len(d.Failed) != 1 || d.Failed[0].Job != "ci/go" || d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("the known cause survives: %+v", d.Failed)
	}
	if d.Note == "" || strings.Contains(d.Note, "\n") {
		t.Fatalf("the limitation is a bounded single line: %q", d.Note)
	}
	if hasCall(t, "run view") {
		t.Fatal("no log is fetched without a listing")
	}
}

func TestCIDiagActionsLogFallsBackToAnnotations(t *testing.T) {
	// The actions log read fails; the annotations of the same check run
	// still deliver the root cause.
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0",
			`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "1", "", "gh: run not found\\n"},
		{"api repos/acme/demo/check-runs/77/annotations*", "0", `[{"message":"annotation cause"}]` + "\\n", ""},
	}...)
	old := diagRetryDelay
	diagRetryDelay = time.Millisecond
	defer func() { diagRetryDelay = old }()
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if !strings.Contains(d.Failed[0].Log, "annotation cause") {
		t.Fatalf("annotations must back up a failed log read: %+v", d.Failed[0])
	}
}

func TestCIDiagDetailsUrlPinsTheJudgedJob(t *testing.T) {
	// A same-name green rerun must never become the evidence source: the
	// rollup's detailsUrl pins the exact run and job the gate judged.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":2,"check_runs":[` +
			`{"id":78,"name":"ci/go","status":"completed","conclusion":"success","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/10/job/11"},` +
			`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "0", "pinned job log\\n", ""},
	}...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if !strings.Contains(d.Failed[0].Log, "pinned job log") {
		t.Fatalf("the detailsUrl job's log is the evidence: %+v", d.Failed[0])
	}
	if hasCall(t, "job 11") || hasCall(t, "annotations") {
		t.Fatalf("the green rerun and annotations must stay untouched: %v", logLines(t))
	}
	if d.Note != "" {
		t.Fatalf("a precise diagnosis needs no note: %+v", d)
	}
}

func TestCIDiagResolvesOneJobOfTheRun(t *testing.T) {
	// A detailsUrl that names only the run is resolved to the single
	// failed job of that run; the whole run's log is never fetched.
	// gh run view reports headSha only at the top level: the jobs items
	// carry databaseId, name, conclusion — never headSha.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
			`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --json jobs,headSha*", "0",
			`{"headSha":"aaa111","jobs":[{"databaseId":9,"name":"ci/lint","conclusion":"success"},` +
				`{"databaseId":8,"name":"ci/go","conclusion":"failure","url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "0", "resolved job log\\n", ""},
	}...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if !hasCall(t, "run view 9 --repo acme/demo --json jobs,headSha") {
		t.Fatalf("the jobs read must request the top-level headSha: %v", logLines(t))
	}
	if !hasCall(t, "run view 9 --repo acme/demo --json jobs") {
		t.Fatalf("the run's failed job must be resolved first: %v", logLines(t))
	}
	if !hasCall(t, "run view 9 --repo acme/demo --job 8 --log-failed") {
		t.Fatalf("the evidence must be one specific job's log: %v", logLines(t))
	}
	if hasCall(t, "run view 9 --repo acme/demo --log-failed") {
		t.Fatalf("a whole-run log is never fetched: %v", logLines(t))
	}
	if !strings.Contains(d.Failed[0].Log, "resolved job log") || d.Note != "" {
		t.Fatalf("the resolved job carries the evidence: %+v", d.Failed[0])
	}
}

func TestCIDiagAmbiguousJobIsSkippedConservatively(t *testing.T) {
	// Two failed check runs of the same required name and a run-only
	// detailsUrl cannot be told apart: no log is fetched, the known
	// cause stays, and the limitation is one bounded line.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":2,"check_runs":[` +
			`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"},` +
			`{"id":88,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/88"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --json jobs,headSha*", "0",
			`{"headSha":"aaa111","jobs":[{"databaseId":8,"name":"ci/go","conclusion":"failure"},` +
				`{"databaseId":88,"name":"ci/go","conclusion":"failure"}]}` + "\\n", ""},
	}...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Job != "ci/go" || d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("the ambiguous job keeps its name and cause only: %+v", d.Failed[0])
	}
	if hasCall(t, "run view 9 --repo acme/demo --job") || hasCall(t, "annotations") {
		t.Fatalf("no evidence is guessed for an ambiguous job: %v", logLines(t))
	}
	if d.Note == "" || !strings.Contains(d.Note, "ambiguous") || strings.Contains(d.Note, "\n") {
		t.Fatalf("the ambiguity is one bounded single-line note: %+v", d)
	}
}

func TestCIDiagVerifiesListingHeadSha(t *testing.T) {
	// A failed check run reported for another commit is never evidence:
	// the known cause stays and the limitation is noted.
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
			`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"bbb222","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
	}...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Job != "ci/go" || d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("a foreign-commit check run is no evidence: %+v", d.Failed[0])
	}
	if hasCall(t, "run view") || hasCall(t, "annotations") {
		t.Fatalf("no evidence is fetched from another commit's run: %v", logLines(t))
	}
	if d.Note == "" || !strings.Contains(d.Note, "another commit") || strings.Contains(d.Note, "\n") {
		t.Fatalf("the foreign-commit limitation is one bounded line: %+v", d)
	}
}

func TestCIDiagDoesNotRetryPermanentRefusals(t *testing.T) {
	// An HTTP 403 is a permission refusal: the annotations read is tried
	// exactly once and the diagnosis keeps the redacted cause.
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0",
			`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111"}]}` + "\\n", ""},
		{"@1:api repos/acme/demo/check-runs/77/annotations*", "1", "", "gh: HTTP 403: Forbidden\\n"},
	}...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("a permanent refusal must not fail the diagnosis: %v", err)
	}
	if d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("the known cause survives the refusal: %+v", d.Failed[0])
	}
	if d.Note == "" || !strings.Contains(d.Note, "403") || strings.Contains(d.Note, "\n") {
		t.Fatalf("the redacted cause is one bounded line: %+v", d)
	}
	if n := strings.Count(strings.Join(logLines(t), "\n"), "annotations"); n != 1 {
		t.Fatalf("a permission refusal is never retried, got %d attempts: %v", n, logLines(t))
	}
}

func TestCIDiagStopsOnCancelledContext(t *testing.T) {
	// A cancelled caller context stops the diagnosis immediately: no
	// retry, no further reads, and the caller keeps its binding.
	fakeBin(t, diagRules(diagRollup, "", "", "")...)
	h := testHost(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	d, err := h.CIDiag(ctx, protocol.PR{ID: "12", Head: "aaa111"})
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("a cancelled diagnosis must return promptly, took %s", elapsed)
	}
	if err == nil {
		t.Fatal("a cancelled diagnosis must report why it stopped")
	}
	if d.Head != "aaa111" {
		t.Fatalf("the caller keeps its candidate binding: %+v", d)
	}
	if n := strings.Count(strings.Join(logLines(t), "\n"), "pr view"); n > 1 {
		t.Fatalf("a cancelled diagnosis never retries: %d attempts", n)
	}
}

func TestCIDiagStreamsLogTailWithoutLeaks(t *testing.T) {
	// The failure log is streamed through a bounded window: the discarded
	// head and a private-key block crossing the window boundary stay
	// redacted, and the tail root cause survives.
	var lines []string
	for i := 0; i < 5; i++ {
		lines = append(lines, "step "+strings.Repeat("s", 20)+" beginning")
	}
	lines[0] = "early token ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP discarded"
	for i := len(lines); i < 150; i++ {
		lines = append(lines, "step "+strings.Repeat("s", 20)+" filler")
	}
	lines = append(lines, "-----BEGIN RSA PRIVATE KEY-----")
	for i := 0; i < 19; i++ {
		lines = append(lines, "SECRETKEYBODY-"+strings.Repeat("k", 30))
	}
	lines = append(lines, "-----END RSA PRIVATE KEY-----")
	for i := 0; i < 28; i++ {
		lines = append(lines, "after "+strings.Repeat("s", 20)+" filler")
	}
	lines = append(lines, "ROOT CAUSE: build failed")
	log := strings.ReplaceAll(strings.Join(lines, "\n"), "\n", "\\n")
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", log)...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	for _, leak := range []string{"SECRETKEYBODY", "ghp_"} {
		if strings.Contains(got, leak) {
			t.Fatalf("the streamed tail leaked %q across the window: %q", leak, got[:120])
		}
	}
	if !strings.Contains(got, "ROOT CAUSE: build failed") {
		t.Fatalf("the streamed tail keeps the root cause: %q", got)
	}
	if n := len([]rune(got)); n > maxDiagLines*(maxDiagCols+20)+maxDiagLogChars {
		t.Fatalf("the streamed tail exceeds its bound: %d runes", n)
	}
}

func TestCIDiagOverlongLogLineDegradesSafely(t *testing.T) {
	// One line beyond the per-line read bound cannot be redacted
	// reliably: it degrades to a bounded marker, never leaks, and the
	// following lines keep the root cause.
	log := strings.Repeat("y", 60000) + "\\nROOT CAUSE: boom\\n"
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", log)...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	if !strings.Contains(got, "overlong") {
		t.Fatalf("an unreadable overlong line degrades to a marker: %q", got)
	}
	if strings.Contains(got, strings.Repeat("y", 500)) {
		t.Fatalf("the overlong line is not kept: %q", got[:120])
	}
	if !strings.Contains(got, "ROOT CAUSE: boom") {
		t.Fatalf("the lines after the overlong one survive: %q", got)
	}
}

func TestCIDiagBoundsMetadataReads(t *testing.T) {
	// A metadata document beyond its bound is cut off and killed, and the
	// listing degrades to a note; no job log is fetched on a listing that
	// could not be read.
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", strings.Repeat("a", 2<<20) + "\\n", ""},
	}...)
	h := testHost(t)
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("an over-bound listing must not fail the diagnosis: %v", err)
	}
	if d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("the known cause survives the bound: %+v", d.Failed[0])
	}
	if hasCall(t, "run view") {
		t.Fatalf("no log is fetched without a readable listing: %v", logLines(t))
	}
	if d.Note == "" || !strings.Contains(d.Note, "read bound") || strings.Contains(d.Note, "\n") {
		t.Fatalf("the bound is one bounded single-line note: %+v", d)
	}
}

func TestCIJobNamesTheFailedCheck(t *testing.T) {
	e := &ciStateError{job: "ci/go", state: "failed", cause: "completed unsuccessfully"}
	var cj interface{ CIJob() string }
	if !func() bool { _, ok := any(e).(interface{ CIJob() string }); return ok }() || e.CIJob() != "ci/go" {
		t.Fatalf("the known failed job must stay readable: %v", e)
	}
	_ = cj
}

func TestTailBounded(t *testing.T) {
	long := strings.Repeat("a", 500) + "TAIL"
	got := tailBounded("one\n" + long + "\n-----BEGIN RSA PRIVATE KEY-----\nAAABBBCCC\n-----END RSA PRIVATE KEY-----\nthree")
	lines := strings.Split(got, "\n")
	if len(lines) != 6 {
		t.Fatalf("all lines stay within the tail window: %q", got)
	}
	if !strings.HasSuffix(lines[1], "TAIL") || !strings.HasPrefix(lines[1], "…") {
		t.Fatalf("a clamped line keeps its end and marks the cut: %q", lines[1])
	}
	for _, leak := range []string{"AAABBBCCC", "BEGIN"} {
		if strings.Contains(got, leak) {
			t.Fatalf("the tail redacts key material: %q", got)
		}
	}
	if got := tailBounded(strings.Repeat("l\n", 100) + "last"); !strings.HasSuffix(got, "last") {
		t.Fatalf("the tail keeps the last lines: %q", got)
	}
	if got := tailBounded("secret ghp_ABCDEF0123456789ABCDEFGHIJKLMNOP end"); strings.Contains(got, "ghp_") {
		t.Fatalf("the tail redacts credentials: %q", got)
	}
	if got := tailBounded(""); got != "" {
		t.Fatalf("empty stays empty: %q", got)
	}
	// A credential split by the clamp boundary cannot survive: the line
	// is redacted before any truncation, so only the [redacted] marker
	// may be cut in two.
	split := strings.Repeat("y", 990) + "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456" +
		strings.Repeat("y", 180) + " ROOT"
	got = tailBounded(split)
	for _, leak := range []string{"ghp_", "UVWXYZ123456"} {
		if strings.Contains(got, leak) {
			t.Fatalf("the clamp boundary leaked a split credential: %q", got)
		}
	}
	if !strings.Contains(got, "ROOT") {
		t.Fatalf("the clamped line keeps its end: %q", got)
	}
	// A key block whose body crosses the window boundary is redacted
	// during the scan, so the window never holds raw key material.
	got = tailBounded("-----BEGIN RSA PRIVATE KEY-----\n" +
		strings.Repeat("SECRETKEYMATERIAL\n", 20) +
		"-----END RSA PRIVATE KEY-----\n" + strings.Repeat("pad\n", 10) + "ROOT CAUSE")
	if strings.Contains(got, "SECRETKEYMATERIAL") {
		t.Fatalf("the window leaked the body of a key block: %q", got)
	}
	if !strings.Contains(got, "ROOT CAUSE") {
		t.Fatalf("the tail keeps the root cause: %q", got)
	}
}

func TestCIDiagForeignActionsURLNeverFallsBackToNameMatch(t *testing.T) {
	// A cross-repo detailsUrl cannot be parsed into this repository's
	// own Actions path. Even when the listing holds exactly one failed
	// check run of the same name on this commit, the foreign pin must
	// never fall back to a name match: no run view log, no annotations.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/other/repo/actions/runs/9/job/8"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
			`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111",` +
			`"html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "0", "MISATTRIBUTED LOG\\n", ""},
		{"api repos/acme/demo/check-runs/77/annotations*", "0", `[{"message":"MISATTRIBUTED"}]` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("a foreign Actions URL never borrows a same-name run: %+v", d.Failed[0])
	}
	if hasCall(t, "run view") || hasCall(t, "annotations") {
		t.Fatalf("a foreign detailsUrl must fetch no evidence by name: %v", logLines(t))
	}
	if d.Note == "" {
		t.Fatalf("the skipped evidence is noted: %+v", d)
	}
}

func TestCIDiagRunOnlyPinPrefersTheListingJobID(t *testing.T) {
	// A run-only detailsUrl combined with a listing entry whose html_url
	// already carries the exact job id uses that job id directly, so the
	// run's jobs are never listed again and a same-named rerun cannot
	// hijack the evidence.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
			`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111",` +
			`"html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "0", "EXACT JOB LOG\\n", ""},
		{"run view 9 --repo acme/demo --json jobs*", "0", `{"jobs":[{"databaseId":99,"name":"ci/go","conclusion":"failure"}],"headSha":"aaa111"}` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if !strings.Contains(d.Failed[0].Log, "EXACT JOB LOG") {
		t.Fatalf("the listing's exact job id backs the log: %+v", d.Failed[0])
	}
	if hasCall(t, "--json jobs") {
		t.Fatalf("a known job id never re-lists the run's jobs: %v", logLines(t))
	}
}

func TestCIDiagRejectsEvidenceOutsideTheRepoActions(t *testing.T) {
	// A detailsUrl not rooted at this repository's own Actions path
	// selects no evidence at all: no log of a foreign or forged run is
	// fetched, and the known cause stays.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/other/repo/actions/runs/9/job/8"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":0,"check_runs":[]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "0", "FOREIGN RUN LOG\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Job != "ci/go" || d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("a foreign Actions URL selects no evidence: %+v", d.Failed[0])
	}
	if hasCall(t, "run view") || hasCall(t, "annotations") {
		t.Fatalf("no evidence is fetched outside this repo's Actions path: %v", logLines(t))
	}
}

func TestCIDiagAnnotationsStayOnThePinnedRun(t *testing.T) {
	// The rollup pins run 9 job 8; the listing's only failed check run of
	// the name is a different one (an old attempt). When the pinned log
	// read fails, the different check run is never used as evidence.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
			`{"id":88,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/12/job/20"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "1", "", "gh: log unavailable\\n"},
		{"api repos/acme/demo/check-runs/88/annotations*", "0", `[{"message":"WRONG-RUN-EVIDENCE"}]` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("a different check run is no evidence for the pinned job: %+v", d.Failed[0])
	}
	if hasCall(t, "check-runs/88/annotations") {
		t.Fatalf("a different check run is never used as evidence: %v", logLines(t))
	}
	if hasCall(t, "run view") {
		t.Fatalf("no log or jobs command may run before a confirmed matching check run: %v", logLines(t))
	}
	if d.Note == "" || !strings.Contains(d.Note, "log unavailable") || strings.Contains(d.Note, "\n") {
		t.Fatalf("the log limitation is the bounded note: %+v", d)
	}
}

func TestCIDiagAnnotationsMatchTheExactJob(t *testing.T) {
	// A listing run whose URL merely contains /job/8 as a prefix of
	// /job/88 is not the pinned job: only the exact run and job match.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":2,"check_runs":[` +
			`{"id":5,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/88"},` +
			`{"id":9,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "1", "", "gh: log unavailable\\n"},
		{"api repos/acme/demo/check-runs/5/annotations*", "0", `[{"message":"WRONG-JOB-EVIDENCE"}]` + "\\n", ""},
		{"api repos/acme/demo/check-runs/9/annotations*", "0", `[{"message":"RIGHT CAUSE"}]` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	if !strings.Contains(got, "RIGHT CAUSE") || strings.Contains(got, "WRONG") {
		t.Fatalf("annotations must come from the exact pinned job: %+v", d.Failed[0])
	}
	if hasCall(t, "check-runs/5/annotations") {
		t.Fatalf("/job/88 must never match a /job/8 pin: %v", logLines(t))
	}
}

func TestCIDiagRunJobResolutionVerifiesHeadAndID(t *testing.T) {
	// A run-only details URL resolves the job through the run's own jobs,
	// verified against the run's top-level headSha: a run of another
	// commit, and a job without a real database id, select no evidence.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/actions/runs/9"}]}`
	listing := `{"total_count":1,"check_runs":[` +
		`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9"}]}`
	cases := map[string]struct {
		headSha, jobs, wantNote string
	}{
		"run of another commit": {"bbb222", `[{"databaseId":8,"name":"ci/go","conclusion":"failure"}]`, "another commit"},
		"job without an id":     {"aaa111", `[{"databaseId":0,"name":"ci/go","conclusion":"failure"}]`, "no failed job"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fakeBin(t, []fakeRule{
				{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
				{"api repos/acme/demo/commits/aaa111/check-runs*", "0", listing + "\\n", ""},
				{"run view 9 --repo acme/demo --json jobs,headSha*", "0",
					`{"headSha":"` + tc.headSha + `","jobs":` + tc.jobs + `}` + "\\n", ""},
			}...)
			h := testHost(t)
			h.project.RequiredCI = []string{"ci/go"}
			d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
			if err != nil {
				t.Fatalf("CIDiag: %v", err)
			}
			if d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
				t.Fatalf("a job off this head or without an id is no evidence: %+v", d.Failed[0])
			}
			if hasCall(t, "run view 9 --repo acme/demo --job") || hasCall(t, "annotations") {
				t.Fatalf("no job log is guessed from a mismatched jobs list: %v", logLines(t))
			}
			if d.Note == "" || !strings.Contains(d.Note, tc.wantNote) || strings.Contains(d.Note, "\n") {
				t.Fatalf("the unresolvable run is one bounded note (%s): %+v", tc.wantNote, d)
			}
		})
	}
}

func TestCIDiagStatusContextNeverBorrowsACheckRun(t *testing.T) {
	// A failed commit status whose name matches a failed check run of the
	// listing is still judged by the status: the check run's log and
	// annotations are never borrowed as its evidence.
	rollup := `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"StatusContext","context":"ci/vet","state":"FAILURE",` +
		`"detailsUrl":"https://github.com/acme/demo/status/aaa111"}]}`
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
			`{"id":99,"name":"ci/vet","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/3/job/4"}]}` + "\\n", ""},
		{"run view 3 --repo acme/demo --job 4 --log-failed*", "0", "WRONG CHECK-RUN LOG\\n", ""},
		{"api repos/acme/demo/check-runs/99/annotations*", "0", `[{"message":"WRONG ANNOTATION"}]` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/vet"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if d.Failed[0].Job != "ci/vet" || d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
		t.Fatalf("a status context keeps name and cause only: %+v", d.Failed[0])
	}
	if hasCall(t, "run view") || hasCall(t, "annotations") {
		t.Fatalf("a status never borrows a same-name check run's evidence: %v", logLines(t))
	}
}

func TestCIDiagStreamsWholeLogPastTwoMiB(t *testing.T) {
	// A failure log larger than any byte bound must still be read to its
	// real end: the last line — where the cause lives — is the evidence,
	// so the log streams to the command's own exit under the deadline and
	// only the kept tail is bounded.
	var lines []string
	for i := 0; i < 1000; i++ {
		lines = append(lines, "fill "+strconv.Itoa(i)+" "+strings.Repeat("x", 3000))
	}
	lines = append(lines, "FINAL ROOT CAUSE: boom")
	log := strings.Join(lines, "\\n")
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", log)...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	if !strings.Contains(got, "FINAL ROOT CAUSE: boom") {
		t.Fatalf("the real last line of a multi-megabyte log is the evidence: %q", got[max(0, len(got)-120):])
	}
	if d.Note != "" {
		t.Fatalf("a fully streamed log needs no limitation note: %+v", d)
	}
}

func TestCIDiagLogCompletesWhenAGrandchildHoldsThePipe(t *testing.T) {
	// A gh that exits while a grandchild it spawned keeps the stdout pipe
	// open must not hang the read until the grandchild exits: the command
	// streams into the tail through a writer and WaitDelay closes the
	// inherited pipes, so the diagnosis returns promptly with the cause.
	// The spawned sleeper stops at its own fixed 5s bound either way.
	old := diagWaitDelay
	diagWaitDelay = 200 * time.Millisecond
	defer func() { diagWaitDelay = old }()
	h := testHost(t)
	fakeBin(t) // fresh PATH and env; gh is replaced right below
	gh := filepath.Join(filepath.Dir(os.Getenv("FAKE_RULES")), "gh")
	script := `#!/bin/bash
case "$*" in
  "pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup"*)
    printf '%s\n' '{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE","detailsUrl":"https://github.com/acme/demo/actions/runs/9/job/8"}]}'
    exit 0;;
  "api repos/acme/demo/commits/aaa111/check-runs"*)
    printf '%s\n' '{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}'
    exit 0;;
  "run view 9 --repo acme/demo --job 8 --log-failed"*)
    printf 'ROOT CAUSE: boom\n'
    ( sleep 5 ) &
    exit 0;;
esac
echo "fake: unmatched call: $*" >&2
exit 64
`
	if err := os.WriteFile(gh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.project.RequiredCI = []string{"ci/go"}
	start := time.Now()
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("a grandchild holding the pipe must not delay the diagnosis, took %s", elapsed)
	}
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	if !strings.Contains(d.Failed[0].Log, "ROOT CAUSE: boom") {
		t.Fatalf("the streamed cause survives the held pipe: %+v", d.Failed[0])
	}
	if d.Note != "" {
		t.Fatalf("a complete log needs no note: %+v", d)
	}
}

func TestCIDiagRedactsBroadCredentialsInLogTail(t *testing.T) {
	// The whole-line redaction covers the credential wordings the gh
	// token patterns miss — token=…, Bearer …, password=…, sk- keys —
	// before any truncation, and the tail keeps the cause.
	log := "deploy uses token=abc123 in the env\\n" +
		"Bearer xyzsecret sent to the api\\n" +
		"password=hunter2 rejected\\n" +
		"key sk-live-abcdef0123456789 revoked\\n" +
		"ROOT CAUSE: build failed"
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", log)...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	for _, leak := range []string{"abc123", "xyzsecret", "hunter2", "sk-live-abcdef0123456789"} {
		if strings.Contains(got, leak) {
			t.Fatalf("the log tail leaked a broad credential: %q", got)
		}
	}
	if !strings.Contains(got, "ROOT CAUSE: build failed") {
		t.Fatalf("the tail keeps the cause: %q", got)
	}
}

func TestCIDiagStderrKeepsTheLastRedactedCause(t *testing.T) {
	// stderr is kept as a redacted tail, not a raw head: a long failure
	// report still surfaces its last line — the real cause — with any
	// credential in it redacted.
	var noise []string
	for i := 0; i < 200; i++ {
		noise = append(noise, "noise "+strconv.Itoa(i)+" "+strings.Repeat("n", 80))
	}
	stderr := "FIRST NOISE alpha\\n" + strings.Join(noise, "\\n") +
		"\\nFINAL: auth failed token=abc123 retry later\\n"
	fakeBin(t, []fakeRule{
		{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0",
			`{"headRefOid":"aaa111","statusCheckRollup":[{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE"}]}` + "\\n", ""},
		{"api repos/acme/demo/commits/aaa111/check-runs*", "0",
			`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}` + "\\n", ""},
		{"run view 9 --repo acme/demo --job 8 --log-failed*", "1", "", stderr},
		{"api repos/acme/demo/check-runs/77/annotations*", "0", `[]` + "\\n", ""},
	}...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("an unreadable log must not fail the diagnosis: %v", err)
	}
	note := d.Note
	if note == "" || strings.Contains(note, "\n") {
		t.Fatalf("the limitation is one bounded line: %q", note)
	}
	if !strings.Contains(note, "auth failed") || !strings.Contains(note, "retry later") {
		t.Fatalf("the stderr tail keeps the last cause, not the head noise: %q", note)
	}
	if strings.Contains(note, "abc123") {
		t.Fatalf("the stderr tail redacts the credential: %q", note)
	}
}

func TestCIDiagOverlongLineKeepsTheKeyState(t *testing.T) {
	// A line beyond the per-line bound that carries a private-key marker
	// keeps the key-block state across the dropped middle: the body after
	// an overlong BEGIN stays redacted, and the tail keeps the cause.
	log := strings.Repeat("y", 60000) + "-----BEGIN RSA PRIVATE KEY-----\\n" +
		"SECRETKEYBODY-one\\nSECRETKEYBODY-two\\n" +
		"-----END RSA PRIVATE KEY-----\\n" +
		"-----BEGIN RSA PRIVATE KEY-----" + strings.Repeat("z", 60000) + "\\n" +
		"SECRETKEYBODY-three\\n" +
		"-----END RSA PRIVATE KEY-----\\n" +
		"ROOT CAUSE: boom"
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", log)...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	for _, leak := range []string{"SECRETKEYBODY", strings.Repeat("y", 500), strings.Repeat("z", 500)} {
		if strings.Contains(got, leak) {
			t.Fatalf("an overlong key line leaked: %q", got[:120])
		}
	}
	if !strings.Contains(got, "ROOT CAUSE: boom") {
		t.Fatalf("the tail keeps the cause: %q", got)
	}
}

func TestCIDiagOverlongMidlineBeginKeepsTheKeyState(t *testing.T) {
	// A private-key marker in the dropped middle of an overlong line —
	// invisible to any kept head or tail window — must still turn the key
	// state on: the following line's body stays redacted.
	log := strings.Repeat("y", 30000) + "-----BEGIN RSA PRIVATE KEY-----" + strings.Repeat("y", 30000) +
		"\\nSECRETKEYBODY-after\\n-----END RSA PRIVATE KEY-----\\nROOT CAUSE: boom\\n"
	fakeBin(t, diagRules(diagRollup,
		`{"total_count":1,"check_runs":[{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111","html_url":"https://github.com/acme/demo/actions/runs/9/job/8"}]}`,
		"", log)...)
	h := testHost(t)
	h.project.RequiredCI = []string{"ci/go"}
	d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
	if err != nil {
		t.Fatalf("CIDiag: %v", err)
	}
	got := d.Failed[0].Log
	for _, leak := range []string{"SECRETKEYBODY", strings.Repeat("y", 500)} {
		if strings.Contains(got, leak) {
			t.Fatalf("a mid-line marker in an overlong line leaked: %q", got[:min(120, len(got))])
		}
	}
	if !strings.Contains(got, "ROOT CAUSE: boom") {
		t.Fatalf("the tail keeps the cause: %q", got)
	}
}

func TestCIDiagExternalAnnotationsExactURL(t *testing.T) {
	// A required check judged by an external CI carries a rollup
	// detailsUrl outside this repository's Actions. When exactly one
	// failed REST check run of the same name on this head reports the
	// very same details_url, only that check run's annotations are read;
	// gh run view never runs, and a differing details_url fetches
	// nothing.
	const rollup = `{"headRefOid":"aaa111","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"ci/go","status":"COMPLETED","conclusion":"FAILURE",` +
		`"detailsUrl":"https://ci.example.org/build/10"}]}`
	t.Run("exact same details_url", func(t *testing.T) {
		fakeBin(t, []fakeRule{
			{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
			{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
				`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111",` +
				`"details_url":"https://ci.example.org/build/10"}]}` + "\\n", ""},
			{"api repos/acme/demo/check-runs/77/annotations*", "0", `[{"message":"external build failed: lint"}]` + "\\n", ""},
		}...)
		h := testHost(t)
		h.project.RequiredCI = []string{"ci/go"}
		d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
		if err != nil {
			t.Fatalf("CIDiag: %v", err)
		}
		if !strings.Contains(d.Failed[0].Log, "external build failed: lint") {
			t.Fatalf("the matching external check run's annotations are the evidence: %+v", d.Failed[0])
		}
		if d.Note != "" {
			t.Fatalf("a precise diagnosis needs no note: %+v", d)
		}
		if hasCall(t, "run view") {
			t.Fatalf("an external CI pin never runs gh run view: %v", logLines(t))
		}
		if !hasCall(t, "api repos/acme/demo/check-runs/77/annotations") {
			t.Fatalf("the exact check run's annotations must be read: %v", logLines(t))
		}
	})
	t.Run("differing details_url fetches nothing", func(t *testing.T) {
		fakeBin(t, []fakeRule{
			{"pr view 12 --repo acme/demo --json headRefOid,statusCheckRollup*", "0", rollup + "\\n", ""},
			{"api repos/acme/demo/commits/aaa111/check-runs*", "0", `{"total_count":1,"check_runs":[` +
				`{"id":77,"name":"ci/go","status":"completed","conclusion":"failure","head_sha":"aaa111",` +
				`"details_url":"https://ci.example.org/build/99"}]}` + "\\n", ""},
			{"api repos/acme/demo/check-runs/77/annotations*", "0", `[{"message":"WRONG-RUN-EVIDENCE"}]` + "\\n", ""},
		}...)
		h := testHost(t)
		h.project.RequiredCI = []string{"ci/go"}
		d, err := h.CIDiag(t.Context(), protocol.PR{ID: "12", Head: "aaa111"})
		if err != nil {
			t.Fatalf("CIDiag: %v", err)
		}
		if d.Failed[0].Log != "" || d.Failed[0].Cause == "" {
			t.Fatalf("a mismatched external details_url is no evidence: %+v", d.Failed[0])
		}
		if hasCall(t, "run view") || hasCall(t, "annotations") {
			t.Fatalf("a mismatching external pin fetches no evidence: %v", logLines(t))
		}
		if d.Note == "" || strings.Contains(d.Note, "\n") {
			t.Fatalf("the skipped evidence is one bounded note: %+v", d)
		}
	})
}

func TestDiagBoundWriterStopsOnOveralignedChunk(t *testing.T) {
	// One chunk larger than the remaining bound must fail with the bound
	// error in a single call — no short write, no silent partial accept.
	var stopped bool
	b := &boundWriter{w: io.Discard, left: 1000, stop: func() { stopped = true }}
	if n, err := b.Write(make([]byte, 600)); err != nil || n != 600 {
		t.Fatalf("a chunk within the bound passes through: %d %v", n, err)
	}
	n, err := b.Write(make([]byte, 600))
	if !errors.Is(err, errDiagBound) {
		t.Fatalf("a chunk beyond the remaining bound fails with the bound error, got %v", err)
	}
	if n != 0 {
		t.Fatalf("no partial byte may be accepted, got %d", n)
	}
	if !b.hit || !stopped {
		t.Fatalf("the over-bound chunk must mark the hit and cancel: %v %v", b.hit, stopped)
	}
}

// A pending gate verdict renders its user-facing wait cause in Chinese: the
// check names still owed, or GitHub's own merge readiness for the
// merge-state pseudo-job — never the internal English fault wording.
func TestCIWaitTextNamesPendingChecksInChinese(t *testing.T) {
	t.Parallel()
	missing := &ciStateError{job: "apps", jobs: []string{"apps", "apps-e2e"},
		state: "pending", cause: "is not reported by GitHub"}
	got := missing.CIWaitText()
	if !strings.Contains(got, "“apps”") || !strings.Contains(got, "“apps-e2e”") {
		t.Fatalf("the wait text names every owed check: %q", got)
	}
	if strings.Contains(got, "not reported") || strings.Contains(got, "github verify") {
		t.Fatalf("the internal English verdict never reaches the user: %q", got)
	}
	running := &ciStateError{job: "apps", state: "pending", cause: "is still running"}
	if !strings.Contains(running.CIWaitText(), "apps") {
		t.Fatalf("a running check keeps its name: %q", running.CIWaitText())
	}
	merge := &ciStateError{job: "merge state", state: "pending", cause: "blocked by GitHub"}
	if !strings.Contains(merge.CIWaitText(), "合并状态") {
		t.Fatalf("the merge-state pseudo-job names GitHub's readiness: %q", merge.CIWaitText())
	}
}

// The repository's own refusal reads as the Chinese cause with its action;
// the English verdict stays only in the diagnosis and the audit trail.
func TestCIRefusalTextNamesDraftAndConflictInChinese(t *testing.T) {
	t.Parallel()
	draft := &ciStateError{job: "merge state", state: "failed", cause: "PR is a draft"}
	if !strings.Contains(draft.CIRefusalText(), "草稿") || strings.Contains(draft.CIRefusalText(), "自动合入") {
		t.Fatalf("the draft refusal names its cause and the human action: %q", draft.CIRefusalText())
	}
	conflict := &ciStateError{job: "merge state", state: "failed", cause: "PR has conflicts with the base branch"}
	if !strings.Contains(conflict.CIRefusalText(), "冲突") {
		t.Fatalf("the conflict refusal names its cause and the human action: %q", conflict.CIRefusalText())
	}
	other := &ciStateError{job: "merge state", state: "failed", cause: "PR is closed, not open"}
	if other.CIRefusalText() == "" {
		t.Fatal("an untyped refusal still carries a readable fallback")
	}
}
