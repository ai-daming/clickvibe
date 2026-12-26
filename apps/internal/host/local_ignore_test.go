package host

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	gsgit "github.com/gitsocial-org/gitsocial/library/core/git"
	gsgitmsg "github.com/gitsocial-org/gitsocial/library/core/gitmsg"
	gspm "github.com/gitsocial-org/gitsocial/library/extensions/pm"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const ignoreTestRequiredLabel = "clickvibe:demo"

// newIgnoreHost opens an isolated temporary real GitSocial repository with a
// required project label and returns it as the optional capability.
func newIgnoreHost(t *testing.T) (protocol.TemporaryIgnoreHost, protocol.Host) {
	t.Helper()
	p, dataDir := newLocalProject(t, nil)
	p.RequiredLabel = ignoreTestRequiredLabel
	h := openHost(t, p, dataDir)
	capable, ok := protocol.TemporaryIgnore(h)
	if !ok {
		t.Fatal("local host does not offer the temporary-ignore capability")
	}
	return capable, h
}

// localRepo recovers the temporary repository path behind a host.
func localRepo(h protocol.Host) string {
	return h.(*localHost).project.Path
}

// pmCommitCount counts the commits on the gitmsg/pm branch, so the tests can
// prove exactly how many repository writes an operation made.
func pmCommitCount(t *testing.T, repo string) int {
	t.Helper()
	branch := "refs/heads/" + gspm.PMBranch
	if gitRunQ(t, repo, "rev-parse", "--verify", branch) == "" {
		return 0 // no pm commit exists yet
	}
	out := gitRunT(t, repo, "rev-list", "--count", branch)
	n, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("parse commit count %q: %v", out, err)
	}
	return n
}

// hasIssueLabel reports whether the issue carries the label as the backend
// holds it.
// gitRunQ runs git and returns "" when it fails, for existence probes.
func gitRunQ(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ClickVibe Server", "GIT_AUTHOR_EMAIL=server@clickvibe.test",
		"GIT_COMMITTER_NAME=ClickVibe Server", "GIT_COMMITTER_EMAIL=server@clickvibe.test")
	if err := cmd.Run(); err != nil {
		return ""
	}
	return "ok"
}

func hasIssueLabel(i protocol.Issue, want string) bool {
	for _, label := range i.Labels {
		if label == want {
			return true
		}
	}
	return false
}

// manualSetLabels edits the issue's labels directly through the GitSocial
// library, bypassing the host, so a change stands for a human decision the
// host must observe and preserve.
func manualSetLabels(t *testing.T, repo, issueID string, labels []gspm.Label) {
	t.Helper()
	ws := gsgitmsg.ReadWorkspace(repo)
	res := gspm.UpdateIssue(ws, issueID, gspm.UpdateIssueOptions{Labels: &labels})
	if !res.Success {
		t.Fatalf("manual label edit: %s: %s", res.Error.Code, res.Error.Message)
	}
}

func TestLocalCreateWithTemporaryIgnoreCarriesAllLabelsInOneWrite(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "ignored from birth", "body", "req-1")
	if err != nil {
		t.Fatalf("CreateWithTemporaryIgnore: %v", err)
	}

	fresh, err := h.Get(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !hasIssueLabel(fresh, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("fresh issue labels %v lack %s", fresh.Labels, protocol.TemporaryIgnoreLabel)
	}
	if !hasIssueLabel(fresh, ignoreTestRequiredLabel) {
		t.Fatalf("fresh issue labels %v lack required label %s", fresh.Labels, ignoreTestRequiredLabel)
	}
	if !hasIssueLabel(fresh, "request:"+requestDigest("req-1")) {
		t.Fatalf("fresh issue labels %v lack the request marker", fresh.Labels)
	}
	if n := pmCommitCount(t, localRepo(h)); n != 1 {
		t.Fatalf("creation made %d pm commits, want exactly 1 (labels in the same write)", n)
	}

	// A replay of the same request returns the same issue and writes nothing.
	replay, err := capable.CreateWithTemporaryIgnore(ctx, "ignored from birth", "body", "req-1")
	if err != nil || replay.ID != issue.ID {
		t.Fatalf("replay = %s, %v; want issue %s", replay.ID, err, issue.ID)
	}
	if n := pmCommitCount(t, localRepo(h)); n != 1 {
		t.Fatalf("replay made extra writes: %d pm commits", n)
	}

	// Ordinary Create stays untouched: no temporary label, no replay into
	// the ignored issue.
	plain, err := h.Create(ctx, "plain issue", "body", "req-2")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if hasIssueLabel(plain, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("ordinary Create gained %s", protocol.TemporaryIgnoreLabel)
	}
	if plain.ID == issue.ID {
		t.Fatal("ordinary Create replayed the temporary-ignore issue")
	}
}

func TestLocalCreateWithTemporaryIgnoreRefusesWithoutRequestID(t *testing.T) {
	capable, h := newIgnoreHost(t)

	if _, err := capable.CreateWithTemporaryIgnore(t.Context(), "no marker", "body", ""); err == nil {
		t.Fatal("empty requestID create succeeded; want a refusal before any write")
	}
	if n := pmCommitCount(t, localRepo(h)); n != 0 {
		t.Fatalf("refused create wrote %d pm commits", n)
	}
}

func TestLocalRemoveTemporaryIgnorePreservesEveryOtherLabel(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "later claimable", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A human adds an extra label that must survive the removal.
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Value: protocol.TemporaryIgnoreLabel},
		{Value: "human:eyes"},
	})
	before := pmCommitCount(t, repo)

	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s: %v", protocol.TemporaryIgnoreLabel, after.Labels)
	}
	for _, want := range []string{ignoreTestRequiredLabel, "human:eyes", "request:" + requestDigest("req-1")} {
		if !hasIssueLabel(after, want) {
			t.Fatalf("removal lost label %s: readback %v", want, after.Labels)
		}
	}
	if n := pmCommitCount(t, repo); n != before+1 {
		t.Fatalf("removal made %d writes, want exactly 1", n-before)
	}

	// A repeat is a read-only reconcile: facts establish absence, no write.
	again, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("repeat remove: %v", err)
	}
	if hasIssueLabel(again, protocol.TemporaryIgnoreLabel) {
		t.Fatal("repeat remove saw the label again")
	}
	if n := pmCommitCount(t, repo); n != before+1 {
		t.Fatalf("repeat remove wrote %d extra commits", n-(before+1))
	}
}

func TestLocalRemoveTemporaryIgnoreFailsClosed(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "owned", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	before := pmCommitCount(t, repo)

	// A different request cannot remove what it does not own.
	if _, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-other"); err == nil {
		t.Fatal("remove with a foreign requestID succeeded; want fail closed")
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("failed ownership check wrote %d commits", n-before)
	}
	fresh, err := h.Get(ctx, issue.ID)
	if err != nil || !hasIssueLabel(fresh, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("foreign remove changed the issue: %v, %v", fresh.Labels, err)
	}

	// An unknown issue is a failure without a write.
	if _, err := capable.RemoveTemporaryIgnore(ctx, "nonexistent", "req-1"); err == nil {
		t.Fatal("remove of an unknown issue succeeded")
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("unknown-issue remove wrote %d commits", n-before)
	}

	// An empty requestID cannot prove ownership either.
	if _, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, ""); err == nil {
		t.Fatal("remove with an empty requestID succeeded")
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("empty-request remove wrote %d commits", n-before)
	}
}

func TestLocalRemoveReconcilesManualRemovalButRefusesReAdd(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "manual churn", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	// A human removed the label before the host: current facts establish
	// absence, so the host reconciles read-only and writes nothing.
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
	})
	afterManual := pmCommitCount(t, repo)
	gone, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove after manual removal: %v", err)
	}
	if hasIssueLabel(gone, protocol.TemporaryIgnoreLabel) {
		t.Fatal("readback shows the label the human removed")
	}
	if n := pmCommitCount(t, repo); n != afterManual {
		t.Fatalf("read-only reconcile wrote %d extra commits", n-afterManual)
	}

	// A human re-adds the label while the request marker still binds the
	// issue: the marker alone cannot prove this label is the one the issue
	// was born with. The pm branch history shows it was removed and added
	// back, so the removal refuses and the manual decision stands, with
	// every other label untouched and nothing written.
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Value: protocol.TemporaryIgnoreLabel},
		{Value: "human:keep"},
	})
	beforeReAdd := pmCommitCount(t, repo)
	_, err = capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err == nil {
		t.Fatal("remove after manual re-add succeeded; want a refusal that preserves the manual decision")
	}
	fresh, err := h.Get(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, want := range []string{protocol.TemporaryIgnoreLabel, ignoreTestRequiredLabel, "human:keep", "request:" + requestDigest("req-1")} {
		if !hasIssueLabel(fresh, want) {
			t.Fatalf("refused removal lost label %s: readback %v", want, fresh.Labels)
		}
	}
	if n := pmCommitCount(t, repo); n != beforeReAdd {
		t.Fatalf("refused re-add removal wrote %d commits", n-beforeReAdd)
	}
}

// The removal write runs only against a verified unchanged repository
// version: the version whose history proved birth and continuity must
// still be the latest when the removal commits. Here an outside write
// lands between the host's reads; the host reconciles by reading and
// still removes exactly once — never writing against stale facts.
func TestLocalRemoveVerifiesUnchangedRepositoryVersion(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "churning repo", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A human adds a label between the host's reads; the removal must
	// judge the newest version, where the label survives.
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Value: protocol.TemporaryIgnoreLabel},
		{Value: "human:midair"},
	})
	before := pmCommitCount(t, repo)

	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s", protocol.TemporaryIgnoreLabel)
	}
	if !hasIssueLabel(after, "human:midair") || !hasIssueLabel(after, ignoreTestRequiredLabel) {
		t.Fatalf("removal lost a concurrent label: %v", after.Labels)
	}
	if n := pmCommitCount(t, repo); n != before+1 {
		t.Fatalf("removal made %d writes, want exactly 1", n-before)
	}
}

// A label that appears only after creation — an outside tool adds the
// ignore label to an ordinary issue — is a manual decision. The creation
// commit proves the label was not there at birth, so the removal refuses
// even though the request marker matches, and writes nothing.
func TestLocalRemoveRefusesLabelAddedAfterCreation(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := h.Create(ctx, "ordinary first", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Value: protocol.TemporaryIgnoreLabel},
	})
	before := pmCommitCount(t, repo)

	if _, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1"); err == nil {
		t.Fatal("removal of a label added after creation succeeded; want a refusal")
	}
	fresh, err := h.Get(ctx, issue.ID)
	if err != nil || !hasIssueLabel(fresh, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("refused removal changed the issue: %v, %v", fresh.Labels, err)
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("refused removal wrote %d commits", n-before)
	}
}

func TestLocalIgnoreLabelsMatchServerExclusion(t *testing.T) {
	// The created label is exactly the one the Server claim admission
	// excludes, so the real claim entry cannot pick the issue up.
	if protocol.TemporaryIgnoreLabel != "clickvibe:ignore" {
		t.Fatalf("TemporaryIgnoreLabel = %q; the Server admission excludes %q", protocol.TemporaryIgnoreLabel, "clickvibe:ignore")
	}
}

// A write that lands between the host's last verified read and the ref
// update must not be clobbered: the removal commits against the verified
// tip and moves the ref with an atomic compare-and-swap, so a concurrent
// write makes the swap fail, nothing is removed, and the concurrent
// labels survive. The hook drops a real manual write at exactly that
// window, the way an outside tool would.
func TestLocalRemoveCASFailsWhenAConcurrentWriteLands(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "raced removal", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	before := pmCommitCount(t, repo)
	previous := ignoreBeforeCAS
	ignoreBeforeCAS = func(*localHost) {
		manualSetLabels(t, repo, issue.ID, []gspm.Label{
			{Scope: "request", Value: requestDigest("req-1")},
			{Value: ignoreTestRequiredLabel},
			{Value: protocol.TemporaryIgnoreLabel},
			{Value: "human:late"},
		})
	}
	defer func() { ignoreBeforeCAS = previous }()

	if _, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1"); err == nil {
		t.Fatal("removal succeeded although a concurrent write landed; want the compare-and-swap to fail closed")
	}
	if n := pmCommitCount(t, repo); n != before+1 {
		t.Fatalf("pm commits after the race = %d, want %d (only the concurrent write)", n, before+1)
	}
	fresh, err := h.Get(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, want := range []string{protocol.TemporaryIgnoreLabel, ignoreTestRequiredLabel, "human:late", "request:" + requestDigest("req-1")} {
		if !hasIssueLabel(fresh, want) {
			t.Fatalf("failed swap lost label %s: readback %v", want, fresh.Labels)
		}
	}
}

// A replay of a create whose temporary label a human has since removed
// must return the issue together with an error naming the lost protection,
// never a silent pass, and must not write.
func TestLocalCreateReplayReportsLostProtection(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "replayed", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
	})
	before := pmCommitCount(t, repo)

	replay, err := capable.CreateWithTemporaryIgnore(ctx, "replayed", "body", "req-1")
	if err == nil {
		t.Fatal("replay of an unprotected issue returned no error")
	}
	if replay.ID == "" {
		t.Fatal("replay lost the known issue ID alongside the error")
	}
	if hasIssueLabel(replay, protocol.TemporaryIgnoreLabel) {
		t.Fatal("replay claims the label the human removed")
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("replay wrote %d extra commits", n-before)
	}
}

// TestLocalRemoveTemporaryIgnoreImmediatelyAfterCreate pins the versioning
// contract the removal write must satisfy: the hand-built removal commit is
// recognized as the newest edit of the issue even when no other version
// exists, and after a human edit the removal still chains from the issue's
// canonical version. Both readbacks must show the label gone.
// A pm write for a different issue that lands after the ignored issue is
// created moves the pm branch tip past the ignored issue's latest version.
// The removal must still succeed: its content comes from the issue's
// proven latest version, and the compare-and-swap runs against the whole
// branch tip pinned at decision time — never against the issue's own
// latest version.
func TestLocalRemoveTemporaryIgnoreAfterUnrelatedIssueWrite(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "removed after another write", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := h.Create(ctx, "unrelated issue", "body", "req-other"); err != nil {
		t.Fatalf("unrelated create: %v", err)
	}
	other, found, err := h.FindCreate(ctx, "req-other")
	if err != nil || !found {
		t.Fatalf("unrelated issue lookup: found=%v err=%v", found, err)
	}
	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove after an unrelated issue write: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s: %v", protocol.TemporaryIgnoreLabel, after.Labels)
	}
	if !hasIssueLabel(after, ignoreTestRequiredLabel) {
		t.Fatalf("removal lost the required label: %v", after.Labels)
	}
	// The unrelated issue must survive untouched.
	other, err = h.Get(ctx, other.ID)
	if err != nil {
		t.Fatalf("unrelated issue readback: %v", err)
	}
	if !hasIssueLabel(other, "request:"+requestDigest("req-other")) {
		t.Fatalf("unrelated issue lost its marker: %v", other.Labels)
	}
}

// Human label names and values reach the removal commit's rewritten
// header verbatim: a `$` sequence must never be expanded, and a value
// that contains a `labels=` substring must not misplace the edits
// reference. The readback parses the header the way the library does.
func TestLocalRemovePreservesTrickyLabelNames(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "tricky labels", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Value: protocol.TemporaryIgnoreLabel},
		{Value: "team$1 and $x"},
		{Value: "xlabels=y"},
	})
	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove with tricky labels: %v", err)
	}
	for _, want := range []string{"team$1 and $x", "xlabels=y", ignoreTestRequiredLabel} {
		if !hasIssueLabel(after, want) {
			t.Fatalf("removal corrupted or lost label %q: %v", want, after.Labels)
		}
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s: %v", protocol.TemporaryIgnoreLabel, after.Labels)
	}
}

// A version chain longer than the provenance evidence bound must fail
// closed: the bound would hide a relevant version of this issue, and a
// removal prepared from truncated evidence could carry stale labels. The
// library writes star-shaped edits (every version names the canonical
// root), so the over-long linear chain is hand-built through git plumbing
// the way corrupt evidence would look.
func TestLocalRemoveFailsClosedOnVersionChainBeyondEvidenceBound(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "long history", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	root := issue.ID
	if i := strings.IndexByte(root, '@'); i != -1 {
		root = root[:i]
	}
	previous := root
	base := 1700000000
	for i := 0; i < 70; i++ { // more versions than the 64-step evidence bound
		msg := fmt.Sprintf("GitMsg: ext=\"pm\"; v=\"0.1.0\"; type=\"issue\"; state=\"open\"; labels=\"clickvibe:ignore\"; edits=\"#commit:%s@gitmsg/pm\"\n\nhand-built\n", short(previous))
		date := fmt.Sprintf("@%d +0000", base+i)
		hash := gitIgnoreOut(t, repo, []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}, "commit-tree", gsgit.EmptyTreeHash, "-m", msg, "-p", previous)
		gitIgnoreOut(t, repo, nil, "update-ref", "refs/heads/"+gspm.PMBranch, hash, previous)
		previous = hash
	}
	before := pmCommitCount(t, repo)
	if _, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1"); err == nil {
		t.Fatal("removal from evidence beyond the provenance bound succeeded; want a fail-closed refusal")
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("fail-closed removal wrote %d commits", n-before)
	}
	fresh, err := h.Get(ctx, issue.ID)
	if err != nil || !hasIssueLabel(fresh, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("refused removal changed the issue: %v, %v", fresh.Labels, err)
	}
}

// gitIgnoreOut runs git with an environment for the hand-built history.
func gitIgnoreOut(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ClickVibe Server", "GIT_AUTHOR_EMAIL=server@clickvibe.test",
		"GIT_COMMITTER_NAME=ClickVibe Server", "GIT_COMMITTER_EMAIL=server@clickvibe.test")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestLocalRemoveTemporaryIgnoreImmediatelyAfterCreate(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "removed at once", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove immediately after create: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s: %v", protocol.TemporaryIgnoreLabel, after.Labels)
	}
	if n := pmCommitCount(t, localRepo(h)); n != 2 {
		t.Fatalf("create plus removal made %d pm commits, want 2", n)
	}
}

func TestLocalRemoveTemporaryIgnoreAfterHumanEdit(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "removed after edit", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Value: protocol.TemporaryIgnoreLabel},
		{Value: "human:eyes"},
	})
	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove after human edit: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s: %v", protocol.TemporaryIgnoreLabel, after.Labels)
	}
	if !hasIssueLabel(after, "human:eyes") || !hasIssueLabel(after, ignoreTestRequiredLabel) {
		t.Fatalf("removal lost a human or required label: %v", after.Labels)
	}
}

// A scoped look-alike label (team/clickvibe:ignore) must never pass for
// the exact unscoped temporary label in the history evidence. Here the
// scoped look-alike is present from creation, a human removes the exact
// unscoped label and re-adds it later, and the scoped look-alike rides
// along in every version. The removal must refuse: the history shows a
// removal and re-add of the exact label, and the manual decision stands.
func TestLocalRemoveRefusesScopedCamouflageOfReAddedLabel(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "camouflaged churn", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A human removes the exact unscoped label; a scoped look-alike and
	// the scoped request marker remain.
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Scope: "team", Value: protocol.TemporaryIgnoreLabel},
	})
	// The human re-adds the exact unscoped label.
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Scope: "team", Value: protocol.TemporaryIgnoreLabel},
		{Value: protocol.TemporaryIgnoreLabel},
	})
	before := pmCommitCount(t, repo)

	if _, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1"); err == nil {
		t.Fatal("removal over a scoped camouflage of a re-added label succeeded; want a refusal")
	}
	fresh, err := h.Get(ctx, issue.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, want := range []string{protocol.TemporaryIgnoreLabel, ignoreTestRequiredLabel, "team:" + protocol.TemporaryIgnoreLabel, "request:" + requestDigest("req-1")} {
		if !hasIssueLabel(fresh, want) {
			t.Fatalf("refused removal lost label %s: readback %v", want, fresh.Labels)
		}
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("refused camouflage removal wrote %d commits", n-before)
	}
}

// A scoped look-alike is not the temporary label at all: when it is the
// only remaining form, the mapped readback does not show the temporary
// label and the removal reconciles read-only, preserving the scoped label
// and writing nothing.
func TestLocalRemoveReconcilesWhenOnlyScopedLookAlikeRemains(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "scoped only", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Scope: "team", Value: protocol.TemporaryIgnoreLabel},
	})
	before := pmCommitCount(t, repo)

	gone, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove with only a scoped look-alike: %v", err)
	}
	if hasIssueLabel(gone, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("the scoped look-alike %v passed for the temporary label", gone.Labels)
	}
	if !hasIssueLabel(gone, "team:"+protocol.TemporaryIgnoreLabel) {
		t.Fatalf("the scoped look-alike was dropped: %v", gone.Labels)
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("read-only reconcile wrote %d commits", n-before)
	}
}

// The mapped equivalent (Scope=clickvibe, Value=ignore) is the same
// temporary label as the Server sees it: when a human re-encodes the
// label in that scoped form, the removal still removes it and preserves
// every other label, in exactly one write.
func TestLocalRemoveRemovesMappedEquivalentScopedForm(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "mapped equivalent", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	name, value, _ := strings.Cut(protocol.TemporaryIgnoreLabel, ":")
	manualSetLabels(t, repo, issue.ID, []gspm.Label{
		{Scope: "request", Value: requestDigest("req-1")},
		{Value: ignoreTestRequiredLabel},
		{Scope: name, Value: value},
	})
	before := pmCommitCount(t, repo)

	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove of the mapped equivalent: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows the mapped equivalent: %v", after.Labels)
	}
	if !hasIssueLabel(after, ignoreTestRequiredLabel) || !hasIssueLabel(after, "request:"+requestDigest("req-1")) {
		t.Fatalf("removal lost a preserved label: %v", after.Labels)
	}
	if n := pmCommitCount(t, repo); n != before+1 {
		t.Fatalf("removal made %d writes, want exactly 1", n-before)
	}
}

// A real concurrent repository update lands inside the decision loop —
// while the host is reading versions and deciding, before the compare-
// and-swap. The host must re-read the repository, base the removal on the
// newest verified version, and keep the human label the concurrent write
// added: never the stale label set read before the update landed.
func TestLocalRemoveKeepsConcurrentHumanLabelAddedDuringDecision(t *testing.T) {
	capable, h := newIgnoreHost(t)
	ctx := t.Context()
	repo := localRepo(h)

	issue, err := capable.CreateWithTemporaryIgnore(ctx, "decision-window write", "body", "req-1")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	before := pmCommitCount(t, repo)
	previous := ignoreDuringDecision
	ignoreDuringDecision = func(*localHost) {
		manualSetLabels(t, repo, issue.ID, []gspm.Label{
			{Scope: "request", Value: requestDigest("req-1")},
			{Value: ignoreTestRequiredLabel},
			{Value: protocol.TemporaryIgnoreLabel},
			{Value: "human:midair"},
		})
	}
	defer func() { ignoreDuringDecision = previous }()

	after, err := capable.RemoveTemporaryIgnore(ctx, issue.ID, "req-1")
	if err != nil {
		t.Fatalf("remove with a concurrent decision-window write: %v", err)
	}
	if hasIssueLabel(after, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("readback still shows %s: %v", protocol.TemporaryIgnoreLabel, after.Labels)
	}
	if !hasIssueLabel(after, "human:midair") || !hasIssueLabel(after, ignoreTestRequiredLabel) {
		t.Fatalf("removal lost the concurrent human or required label: %v", after.Labels)
	}
	if n := pmCommitCount(t, repo); n != before+2 {
		t.Fatalf("pm commits = %d, want %d (the concurrent write plus exactly 1 removal)", n, before+2)
	}
}

// A project whose required label IS the temporary ignore label can never
// have the label removed without stripping its own admission requirement,
// and a temporary create of it could never be undone. Both operations are
// refused before any write.
func TestLocalRequiredLabelConflictsWithTemporaryIgnoreRefused(t *testing.T) {
	p, dataDir := newLocalProject(t, nil)
	p.RequiredLabel = protocol.TemporaryIgnoreLabel
	h := openHost(t, p, dataDir)
	capable, ok := protocol.TemporaryIgnore(h)
	if !ok {
		t.Fatal("local host does not offer the temporary-ignore capability")
	}
	ctx := t.Context()
	repo := localRepo(h)

	if _, err := capable.CreateWithTemporaryIgnore(ctx, "conflict", "body", "req-1"); err == nil {
		t.Fatal("temporary create with a conflicting required label succeeded; want a refusal before any write")
	}
	if n := pmCommitCount(t, repo); n != 0 {
		t.Fatalf("refused create wrote %d pm commits", n)
	}

	// The remove path refuses too, whatever the repository shows.
	plain, err := h.Create(ctx, "ordinary", "body", "req-2")
	if err != nil {
		t.Fatalf("ordinary create: %v", err)
	}
	before := pmCommitCount(t, repo)
	if _, err := capable.RemoveTemporaryIgnore(ctx, plain.ID, "req-2"); err == nil {
		t.Fatal("temporary remove with a conflicting required label succeeded; want a refusal before any write")
	}
	fresh, err := h.Get(ctx, plain.ID)
	if err != nil || !hasIssueLabel(fresh, protocol.TemporaryIgnoreLabel) {
		t.Fatalf("refused removal changed the issue: %v, %v", fresh.Labels, err)
	}
	if n := pmCommitCount(t, repo); n != before {
		t.Fatalf("refused removal wrote %d commits", n-before)
	}
}
