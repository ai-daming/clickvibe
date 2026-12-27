package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/host"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// tempIgnoreRemote extends createRemote with the temporary-ignore host
// capability, mirroring how a real backend behaves: the ignore label, the
// project's required label and the request marker land in the same write,
// the removal touches only the ignore label after a marker check, and a
// write whose response is lost still shows up in later reads.
//
// Fixture boundary: every test below that uses this type exercises the
// Server against a fake backend; the real local-backend claim path is
// covered separately in TestClaimRealLocalHostTemporaryIgnore.
type tempIgnoreRemote struct {
	*createRemote
	required string // project required label, attached like real hosts do

	// Removal injections. preflight fails before any mutation; fail
	// reports an error without mutating; lose mutates and reports an
	// error (the response was lost).
	getCalls int // total Get calls, for getFailNth

	preflightRemove     error
	preflightRemoveWith error // fails before any mutation but returns the stored issue with the error
	failRemove          error
	loseRemove          bool

	// Create injections for the temporary path.
	failCreateTI      error               // the same-write create fails without landing
	landNoLabel       bool                // the create lands but without the ignore label (broken readback)
	loseCreateMarker  bool                // the create lands with all labels but reports a lost response; the marker stays visible to the marker search
	loseCreateReadout bool                // the create lands with all labels, returns the known issue WITH a readback failure
	createTIReq       map[string]struct{} // requests that entered the temporary create

	// Identity-preservation injections (one-shot unless noted).
	getErr       error  // the Get numbered getFailNth fails with this error
	getFailNth   int    // 1-based total Get call number to fail; 0 disables
	onGet        func() // runs inside the Get numbered getHookNth, before it returns
	getHookNth   int    // 1-based total Get call number to hook; 0 disables
	duringCreate func() // runs inside CreateWithTemporaryIgnore before it returns
	duringRemove func() // runs inside RemoveTemporaryIgnore before it mutates

	removes int // actual label-removal mutations

	// recoverOnce intercepts the next FindCreate (which is what
	// host.RecoverCreate delegates to) with a canned result: the Server's
	// pre-write removal guard calls it exactly once per removal attempt,
	// after the fresh Get, so a one-shot hook targets that guard alone.
	// It is consumed on use.
	recoverOnce func() (p.Issue, bool, error)
}

func newTempIgnoreRemote(f *fixture, required string) *tempIgnoreRemote {
	return &tempIgnoreRemote{
		createRemote: newCreateRemote(f),
		required:     required,
		createTIReq:  map[string]struct{}{},
	}
}

// attachLabels rewrites the stored issue for request in one write: the
// fixture shape of "labels land with the create".
func (h *tempIgnoreRemote) attachLabels(request string, labels []string) (p.Issue, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	stored, ok := h.remote[request]
	if !ok {
		return p.Issue{}, false
	}
	stored.Labels = labels
	h.remote[request] = stored
	return stored, true
}

func (h *tempIgnoreRemote) withRequired(labels []string) []string {
	if h.required != "" && !slices.ContainsFunc(labels, func(v string) bool { return strings.EqualFold(v, h.required) }) {
		labels = append(slices.Clone(labels), h.required)
	}
	return labels
}

// Create mirrors the real backends: marker label plus the project's
// required label in the same write. Ordinary creates never gain the
// ignore label.
func (h *tempIgnoreRemote) Create(ctx context.Context, title, body, request string) (p.Issue, error) {
	issue, err := h.createRemote.Create(ctx, title, body, request)
	if err != nil {
		return p.Issue{}, err
	}
	stored, ok := h.attachLabels(request, h.withRequired(issue.Labels))
	if !ok {
		return p.Issue{}, err
	}
	issue.Labels = stored.Labels
	return issue, nil
}

func (h *tempIgnoreRemote) CreateWithTemporaryIgnore(ctx context.Context, title, body, request string) (p.Issue, error) {
	h.mu.Lock()
	h.createTIReq[request] = struct{}{}
	fail := h.failCreateTI
	h.mu.Unlock()
	if h.duringCreate != nil {
		h.duringCreate()
	}
	if fail != nil {
		return p.Issue{}, fail
	}
	issue, err := h.Create(ctx, title, body, request)
	if err != nil {
		// A lost response still landed the same write, labels included.
		h.attachLabels(request, h.withRequired([]string{p.TemporaryIgnoreLabel}))
		return p.Issue{}, err
	}
	labels := h.withRequired(append(slices.Clone(issue.Labels), p.TemporaryIgnoreLabel))
	if h.loseCreateMarker {
		// The write landed complete, but the host's own response was lost.
		stored, ok := h.attachLabels(request, labels)
		if !ok {
			return p.Issue{}, err
		}
		_ = stored
		return p.Issue{}, errors.New("create result lost")
	}
	if h.loseCreateReadout {
		// The write landed complete, but the host's readback failed: the
		// known issue travels with the error, like the real hosts do.
		stored, ok := h.attachLabels(request, labels)
		if !ok {
			return p.Issue{}, err
		}
		issue.Labels = stored.Labels
		return issue, errors.New("readback lost")
	}
	if h.landNoLabel {
		// The backend's readback is broken: the create landed but the
		// returned issue omits the ignore label.
		labels = h.withRequired(issue.Labels)
	}
	stored, ok := h.attachLabels(request, labels)
	if !ok {
		return p.Issue{}, err
	}
	issue.Labels = stored.Labels
	return issue, nil
}

func (h *tempIgnoreRemote) RemoveTemporaryIgnore(ctx context.Context, issueID, request string) (p.Issue, error) {
	if h.duringRemove != nil {
		h.duringRemove()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.preflightRemove != nil {
		e := h.preflightRemove
		h.preflightRemove = nil
		return p.Issue{}, &p.PreflightError{Err: e}
	}
	if h.preflightRemoveWith != nil {
		// A no-write refusal whose result still carries the host's own
		// latest read of the issue (an external label change happened
		// before the refusal).
		e := h.preflightRemoveWith
		h.preflightRemoveWith = nil
		stored, ok := h.remote[issueID]
		if !ok {
			return p.Issue{}, &p.PreflightError{Err: e}
		}
		return stored, &p.PreflightError{Err: e}
	}
	// Ownership: the backend verifies the request marker before writing.
	label := "request:" + requestLabel(request)
	found := false
	for _, i := range h.remote {
		if slices.Contains(i.Labels, label) {
			found = true
		}
	}
	if !found {
		return p.Issue{}, errors.New("request marker not found on the issue; ownership fails closed")
	}
	stored, ok := h.remote[issueID]
	if !ok {
		return p.Issue{}, errors.New("issue not found")
	}
	kept := slices.DeleteFunc(slices.Clone(stored.Labels), func(v string) bool {
		return strings.EqualFold(v, p.TemporaryIgnoreLabel)
	})
	if h.loseRemove {
		// The write lands but the response is lost.
		h.loseRemove = false
		h.removes++
		stored.Labels = kept
		h.remote[issueID] = stored
		return p.Issue{}, errors.New("remove result lost")
	}
	if h.failRemove != nil {
		// The removal failed without landing anything.
		e := h.failRemove
		h.failRemove = nil
		return p.Issue{}, e
	}
	h.removes++
	stored.Labels = kept
	h.remote[issueID] = stored
	return stored, nil
}

// Get exposes the remote issues to the Server, like a real backend read.
// FindCreate serves the one-shot pre-write guard injection before
// falling back to the backend marker search.
func (h *tempIgnoreRemote) FindCreate(ctx context.Context, request string) (p.Issue, bool, error) {
	h.mu.Lock()
	hook := h.recoverOnce
	h.recoverOnce = nil
	h.mu.Unlock()
	if hook != nil {
		return hook()
	}
	return h.createRemote.FindCreate(ctx, request)
}

func (h *tempIgnoreRemote) Get(_ context.Context, id string) (p.Issue, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.getCalls++
	if h.onGet != nil && h.getHookNth == h.getCalls {
		h.onGet()
	}
	if h.getFailNth == h.getCalls {
		return p.Issue{}, h.getErr
	}
	if i, ok := h.remote[id]; ok {
		return i, nil
	}
	return h.fixture.Get(context.Background(), id)
}

// externalRemoveLabel simulates an out-of-band edit that strips one label
// (matched case-insensitively) from the backend issue.
func (h *tempIgnoreRemote) externalRemoveLabel(issueID, label string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	stored, ok := h.remote[issueID]
	if !ok {
		return
	}
	stored.Labels = slices.DeleteFunc(slices.Clone(stored.Labels), func(v string) bool {
		return strings.EqualFold(v, label)
	})
	h.remote[issueID] = stored
}

// gitRun runs one git command in dir with a fixed test identity.
func gitRun(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=ClickVibe Server", "GIT_AUTHOR_EMAIL=server@clickvibe.test",
		"GIT_COMMITTER_NAME=ClickVibe Server", "GIT_COMMITTER_EMAIL=server@clickvibe.test")
	return cmd.CombinedOutput()
}

func (h *tempIgnoreRemote) removeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.removes
}

// externalUnsetLabel simulates an out-of-band edit that strips the
// temporary ignore label from the backend.
func (h *tempIgnoreRemote) externalUnsetLabel(issueID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	stored, ok := h.remote[issueID]
	if !ok {
		return
	}
	stored.Labels = slices.DeleteFunc(slices.Clone(stored.Labels), func(v string) bool {
		return strings.EqualFold(v, p.TemporaryIgnoreLabel)
	})
	h.remote[issueID] = stored
}

// externalSetLabel simulates a manual ignore decision on the backend.
func (h *tempIgnoreRemote) externalSetLabel(issueID, label string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	stored, ok := h.remote[issueID]
	if !ok {
		return
	}
	stored.Labels = append(slices.Clone(stored.Labels), label)
	h.remote[issueID] = stored
}

func withTempIgnoreServer(t *testing.T, required string) (*Server, *tempIgnoreRemote, string) {
	t.Helper()
	d := testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main", RequiredLabel: required}
	f := &fixture{base: seed.base}
	h := newTempIgnoreRemote(f, required)
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, root
}

func receiptOnDisk(t *testing.T, root, project, id string) requestReceipt {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "requests", hash(project, id)))
	if err != nil {
		t.Fatal(err)
	}
	var r requestReceipt
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestCreateWithTemporaryIgnoreCarriesLabelAndBlocksClaim proves the full
// journey through the real claim entry: the created issue carries the
// ignore label, the required label and the request marker from the same
// write and cannot be claimed; after the safe removal reads back clean the
// same issue is claimable under the unchanged project admission.
func TestCreateWithTemporaryIgnoreCarriesLabelAndBlocksClaim(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.fixture.issues = nil // only the created issue exists remotely

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("create with temporary ignore: %v", err)
	}
	if !hasTemporaryIgnore(issue) {
		t.Fatalf("created issue labels %v lack %s", issue.Labels, p.TemporaryIgnoreLabel)
	}
	if !slices.Contains(issue.Labels, "ready") {
		t.Fatalf("created issue labels %v lack the required label", issue.Labels)
	}
	if !slices.Contains(issue.Labels, "request:"+requestLabel(hash("demo", "r1"))) {
		t.Fatalf("created issue labels %v lack the request marker", issue.Labels)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("ignored issue must not be claimable, got job %q err %v", j.Claim, err)
	}

	current, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err != nil {
		t.Fatalf("remove temporary ignore: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("labels %v still carry %s after removal", current.Labels, p.TemporaryIgnoreLabel)
	}
	if !slices.Contains(current.Labels, "ready") {
		t.Fatalf("removal must keep the required label, got %v", current.Labels)
	}
	if !slices.Contains(current.Labels, "request:"+requestLabel(hash("demo", "r1"))) {
		t.Fatalf("removal must keep the request marker, got %v", current.Labels)
	}
	j, err := s.Claim(ctx)
	if err != nil || j.Issue.ID != issue.ID {
		t.Fatalf("after removal the issue must be claimable, got %q %v", j.Issue.ID, err)
	}

	// A duplicate removal reports the current state without deleting
	// again.
	before := h.removeCount()
	again, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err != nil {
		t.Fatalf("duplicate removal: %v", err)
	}
	if hasTemporaryIgnore(again) || h.removeCount() != before {
		t.Fatalf("duplicate removal re-deleted: removes=%d labels=%v", h.removeCount(), again.Labels)
	}
	rec := receiptOnDisk(t, root, "demo", "r1")
	if !rec.TemporaryIgnore || !rec.IgnoreRemoved || rec.RemovePending {
		t.Fatalf("receipt %+v must record temporary intent, confirmed removal and no pending state", rec)
	}
}

// TestCreateWithTemporaryIgnoreUnsupportedStops proves a backend without
// the capability stops before any binding or write: no receipt, no remote
// create, and a reason naming the label.
func TestCreateWithTemporaryIgnoreUnsupportedStops(t *testing.T) {
	t.Parallel()
	d := testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main"}
	f := &fixture{base: seed.base}
	h := newCreateRemote(f)
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateWithTemporaryIgnore(t.Context(), "demo", "t", "b", "r")
	if err == nil || !strings.Contains(err.Error(), p.TemporaryIgnoreLabel) {
		t.Fatalf("error = %v, want a reason naming %s", err, p.TemporaryIgnoreLabel)
	}
	if h.count() != 0 {
		t.Fatalf("unsupported backend created %d issues remotely", h.count())
	}
	if _, e := os.Stat(filepath.Join(root, "requests", hash("demo", "r"))); !os.IsNotExist(e) {
		t.Fatalf("unsupported backend bound a request receipt: %v", e)
	}
}

// TestTemporaryIgnoreIntentBoundToRequest proves the digest binds the
// payload AND the temporary intent to one request in both directions, so
// the same request ID can never be replayed into a different write.
func TestTemporaryIgnoreIntentBoundToRequest(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	ctx := t.Context()

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatal(err)
	}
	// Ordinary create, same payload, same ID: intent changed -> rejected.
	if _, err := s.Create(ctx, "demo", "t", "b", "r"); err == nil {
		t.Fatal("ordinary create must be rejected for a temporary request ID")
	}
	// Same intent, different payload: rejected.
	if _, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "changed", "r"); err == nil {
		t.Fatal("payload change must be rejected")
	}
	// Same everything: reused, no second create.
	same, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil || same.ID != issue.ID {
		t.Fatalf("replay = %q %v, want reuse of %q", same.ID, err, issue.ID)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}

	// And the reverse direction: an ordinary request can never become a
	// temporary one.
	if _, err := s.Create(ctx, "demo", "plain", "body", "r2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateWithTemporaryIgnore(ctx, "demo", "plain", "body", "r2"); err == nil {
		t.Fatal("temporary create must be rejected for an ordinary request ID")
	}
}

// TestCreateWithTemporaryIgnoreReplayValidatesCurrentFacts proves a
// completed replay reads the repository fresh: a label removed externally
// is reported as the actual risk with the known issue ID preserved, never
// as protected.
func TestCreateWithTemporaryIgnoreReplayValidatesCurrentFacts(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatal(err)
	}

	h.externalUnsetLabel(issue.ID)
	current, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err == nil || current.ID != issue.ID {
		t.Fatalf("replay = %q %v, want the known issue ID plus a risk error", current.ID, err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "protected") && !strings.Contains(err.Error(), "not protected") {
		t.Fatalf("error must not claim protection: %v", err)
	}

	// The external edit restores the label; the replay reports success.
	h.externalSetLabel(issue.ID, p.TemporaryIgnoreLabel)
	current, err = s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil || current.ID != issue.ID || !hasTemporaryIgnore(current) {
		t.Fatalf("replay with label present = %q %v", current.ID, err)
	}
}

// TestCreateWithTemporaryIgnoreLostReceiptRecovers proves the armed
// (response-lost) create adopts the landed result from repository facts
// and judges the protection on the readback, in one call and across a
// later replay.
func TestCreateWithTemporaryIgnoreLostReceiptRecovers(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.armed = true // create lands remotely but reports a lost response

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err == nil || issue.ID != "" {
		t.Fatalf("armed create must report the lost response, got %q %v", issue.ID, err)
	}
	// The receipt stays digest-only; a replay verifies facts before any
	// further write and adopts the landed, protected issue.
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.Issue.ID != "" || !rec.TemporaryIgnore {
		t.Fatalf("receipt after lost response = %+v, want digest-only with temporary intent", rec)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
	current, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("recovery replay: %v", err)
	}
	remote, ok := h.remote[hash("demo", "r")]
	if !ok || current.ID != remote.ID || !hasTemporaryIgnore(current) {
		t.Fatalf("recovered issue %q labels %v", current.ID, current.Labels)
	}
	if h.count() != 1 {
		t.Fatalf("recovery must not create again, creates = %d", h.count())
	}
}

// TestCreateWithTemporaryIgnoreMissingProtectionReports proves a landed
// create whose readback lacks the label is persisted as a known issue and
// returned together with the risk, so the caller never claims protection
// and the request never re-creates.
func TestCreateWithTemporaryIgnoreMissingProtectionReports(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.landNoLabel = true

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err == nil || issue.ID == "" {
		t.Fatalf("want the issue plus a risk error, got %q %v", issue.ID, err)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.Issue.ID != issue.ID {
		t.Fatalf("known result must persist, receipt issue %q", rec.Issue.ID)
	}
	// A replay reads the facts again and keeps reporting the risk, with
	// no second create.
	if _, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r"); err == nil {
		t.Fatal("replay must keep reporting the missing protection")
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
}

// TestRemoveTemporaryIgnoreFailClosed proves removal never runs without
// verifiable ownership: no receipt, an ordinary request receipt with a
// manual ignore label, and a mismatched issue ID all leave the label in
// place without any write.
func TestRemoveTemporaryIgnoreFailClosed(t *testing.T) {
	t.Parallel()
	s, h, _ := withTempIgnoreServer(t, "ready")
	ctx := t.Context()

	// Unknown request.
	if _, err := s.RemoveTemporaryIgnore(ctx, "demo", "opaque", "ghost"); err == nil {
		t.Fatal("removal without a create record must fail closed")
	}
	if h.removeCount() != 0 {
		t.Fatalf("fail-closed removal attempted %d writes", h.removeCount())
	}

	// Ordinary request receipt; the ignore label on its issue is manual.
	plain, err := s.Create(ctx, "demo", "plain", "body", "r2")
	if err != nil {
		t.Fatal(err)
	}
	h.externalSetLabel(plain.ID, p.TemporaryIgnoreLabel)
	if _, err := s.RemoveTemporaryIgnore(ctx, "demo", plain.ID, "r2"); err == nil {
		t.Fatal("removal for an ordinary request must fail closed")
	}
	h.mu.Lock()
	still := hasTemporaryIgnore(h.remote[plain.ID])
	h.mu.Unlock()
	if !still {
		t.Fatal("manual ignore label must stay in place")
	}

	// Temporary receipt for a different issue ID.
	temp, err := s.CreateWithTemporaryIgnore(ctx, "demo", "temp", "body", "r3")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveTemporaryIgnore(ctx, "demo", plain.ID, "r3"); err == nil {
		t.Fatal("removal against a different issue must fail closed")
	}
	if !hasTemporaryIgnore(temp) {
		t.Fatal("the temporary issue must stay untouched")
	}
	if h.removeCount() != 0 {
		t.Fatalf("fail-closed paths attempted %d writes", h.removeCount())
	}
}

// TestRemoveTemporaryIgnorePendingReconcilesReadOnly proves an ambiguous
// removal persists its pending state and a later call reconciles
// read-only: the uncertain deletion is never repeated, even though the
// marker ownership still verifies.
func TestRemoveTemporaryIgnorePendingReconcilesReadOnly(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatal(err)
	}

	h.failRemove = errors.New("remove failed ambiguously")
	if _, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r"); err == nil {
		t.Fatal("an ambiguous removal must report an error")
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if !rec.RemovePending {
		t.Fatal("the removal intent must persist before the mutation")
	}
	if hasTemporaryIgnore(issue) {
		h.mu.Lock()
		stored := h.remote[issue.ID]
		h.mu.Unlock()
		if !hasTemporaryIgnore(stored) {
			t.Fatal("fixture inconsistency: the failed removal must not have landed")
		}
	}

	// The retry is read-only: no second removal over a possible manual
	// decision, and the actual risk is reported.
	before := h.removeCount()
	current, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	if err == nil {
		t.Fatal("the pending reconciliation must report the present label as a risk")
	}
	if current.ID != issue.ID || !hasTemporaryIgnore(current) {
		t.Fatalf("reconciliation = %q labels %v, want the issue and the present label", current.ID, current.Labels)
	}
	if h.removeCount() != before {
		t.Fatalf("pending reconciliation wrote %d times, want 0", h.removeCount()-before)
	}

	// Once an external reader confirms the label was removed by hand, the
	// facts establish absence and the state is recorded without writing.
	h.externalUnsetLabel(issue.ID)
	current, err = s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	if err != nil || hasTemporaryIgnore(current) {
		t.Fatalf("confirmed absence = %q %v", current.ID, err)
	}
	if h.removeCount() != before {
		t.Fatal("reconciling confirmed absence must not write")
	}
	rec = receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending || !rec.IgnoreRemoved {
		t.Fatalf("receipt = %+v, want confirmed removal without pending state", rec)
	}
}

// TestRemoveTemporaryIgnoreLostResponseConfirms proves a removal whose
// response was lost is reconciled to confirmed removal in the same call,
// and later replays report state instead of deleting again — including an
// external re-add that must survive as a manual decision.
func TestRemoveTemporaryIgnoreLostResponseConfirms(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatal(err)
	}

	h.loseRemove = true
	current, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	if err != nil {
		t.Fatalf("lost-response removal must reconcile to confirmed removal: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("labels %v still carry the ignore after the landed removal", current.Labels)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if !rec.IgnoreRemoved || rec.RemovePending {
		t.Fatalf("receipt = %+v, want confirmed removal", rec)
	}
	if h.removeCount() != 1 {
		t.Fatalf("removals = %d, want 1", h.removeCount())
	}

	// A replay reports the confirmed state without writing.
	if _, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r"); err != nil {
		t.Fatalf("replay after confirmed removal: %v", err)
	}
	if h.removeCount() != 1 {
		t.Fatalf("replay re-deleted: removals = %d", h.removeCount())
	}

	// An external re-add is a manual decision: it survives, and the
	// caller hears the actual risk.
	h.externalSetLabel(issue.ID, p.TemporaryIgnoreLabel)
	current, err = s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	if err == nil {
		t.Fatal("a re-added label after confirmed removal must be reported, not deleted")
	}
	if !hasTemporaryIgnore(current) || current.ID != issue.ID {
		t.Fatalf("re-added label = %q labels %v, want the label kept in place", current.ID, current.Labels)
	}
	if h.removeCount() != 1 {
		t.Fatalf("manual re-add was deleted: removals = %d", h.removeCount())
	}
}

// TestRemoveTemporaryIgnorePreflightAllowsRetry proves a definite
// preflight removal failure unbinds the pending marker, so the next call
// may run the removal again — only after ownership re-verifies.
func TestRemoveTemporaryIgnorePreflightAllowsRetry(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatal(err)
	}

	h.preflightRemove = errors.New("backend read failed before any mutation")
	if _, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r"); err == nil {
		t.Fatal("the preflight failure must surface")
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending {
		t.Fatal("a definite no-write failure must unbind the pending marker")
	}
	current, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r")
	if err != nil {
		t.Fatalf("retry after preflight: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("labels %v still carry the ignore after the retry", current.Labels)
	}
	if h.removeCount() != 1 {
		t.Fatalf("removals = %d, want 1", h.removeCount())
	}
}

// TestClaimRealLocalHostTemporaryIgnore exercises the real local backend
// (host.Open on a plain Git repository) through the real claim entry:
// the ignored issue is never claimable, and after the safe removal the
// unchanged admission — required label present, dependencies unresolved —
// decides. Fixture boundary: no fake host involved; no network or gh.
func TestClaimRealLocalHostTemporaryIgnore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	run := func(dir string, args ...string) {
		t.Helper()
		out, err := gitRun(dir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(root, "init", "-b", "main", repo)
	run(repo, "config", "user.email", "server@clickvibe.test")
	run(repo, "config", "user.name", "ClickVibe Server")
	run(repo, "commit", "--allow-empty", "-m", "init")
	project := p.Project{Name: "real", Kind: "local", Path: repo, Base: "main", RequiredLabel: "ready"}
	dataDir := filepath.Join(root, "data")
	h, err := host.Open(project, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.TemporaryIgnore(h); !ok {
		t.Fatal("the local backend does not offer the temporary-ignore capability; the real claim path cannot be verified")
	}
	s, err := New(t.TempDir(), []p.Project{project}, map[string]p.Host{project.Name: h}, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	// An ordinary open issue the ignored work depends on, so the claim
	// admission blocks on a real unresolved dependency.
	blocker, err := s.Create(ctx, project.Name, "blocker", "", "b-req")
	if err != nil {
		t.Fatalf("ordinary blocker create: %v", err)
	}
	issue, err := s.CreateWithTemporaryIgnore(ctx, project.Name, "real work", "Depends-on: "+project.Name+"#"+blocker.ID, "r")
	if err != nil {
		t.Fatalf("real local create with temporary ignore: %v", err)
	}
	readback, err := h.Get(ctx, issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !hasTemporaryIgnore(readback) {
		t.Fatalf("real local readback labels %v lack %s", readback.Labels, p.TemporaryIgnoreLabel)
	}
	// The ignored issue is not claimable: the claim hands out only the
	// ordinary blocker, never the protected issue.
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != blocker.ID {
		t.Fatalf("claim must hand out only the blocker, got issue %q err %v", j.Issue.ID, err)
	}

	current, err := s.RemoveTemporaryIgnore(ctx, project.Name, issue.ID, "r")
	if err != nil {
		t.Fatalf("real local removal: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("real local labels %v still carry the ignore after removal", current.Labels)
	}
	// With the blocker leased, the released issue stays unclaimed: the
	// unresolved dependency decides, admission must not hand it out.
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("dependent issue must stay unclaimed, got job %q err %v", j.Claim, err)
	}
	// Resolve the real dependency, and the released issue becomes claimable
	// through the same entry.
	if err := h.Close(ctx, blocker.ID); err != nil {
		t.Fatalf("closing the blocker: %v", err)
	}
	j, err := s.Claim(ctx)
	if err != nil {
		t.Fatalf("claim after the dependency resolved: %v", err)
	}
	if j.Claim == "" || j.Issue.ID != issue.ID {
		t.Fatalf("claim after removal must hand out the released issue %s, got %q (job %q)", issue.ID, j.Issue.ID, j.Claim)
	}
}

// TestCreateWithTemporaryIgnoreRecoveryAdoptsPersistedDigest proves that
// an ambiguous temporary create which the marker search confirms in the
// SAME call adopts the landed issue into a receipt that still carries the
// payload digest: a replay — including after a reopen of the request
// state — must succeed, never fail with "request ID was used for
// different issue".
func TestCreateWithTemporaryIgnoreRecoveryAdoptsPersistedDigest(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.loseCreateMarker = true

	// The same call that loses the response also confirms the landed issue
	// by its marker, so it adopts the issue and replays to success; the
	// point of the test is the persisted digest.
	adopted, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil || adopted.ID == "" || !hasTemporaryIgnore(adopted) {
		t.Fatalf("same-call adoption = %q %v labels %v", adopted.ID, err, adopted.Labels)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.Digest != temporaryIgnoreIntent("t", "b") {
		t.Fatalf("adopted receipt digest = %q, want the payload+intent digest", rec.Digest)
	}
	if rec.Issue.ID == "" || !rec.TemporaryIgnore {
		t.Fatalf("adopted receipt = %+v, want the recovered issue and temporary intent", rec)
	}
	// A replay (the same facts a reopened server reads from disk) binds to
	// the recovered issue with no second create.
	current, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil || current.ID != rec.Issue.ID || !hasTemporaryIgnore(current) {
		t.Fatalf("replay after adoption = %q %v labels %v", current.ID, err, current.Labels)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
}

// TestCreateWithTemporaryIgnoreKnownIssueSurvivesSearchMiss proves that a
// host which lands the create and returns the known issue TOGETHER with a
// readback failure keeps that identity even when the marker search cannot
// see the issue: the receipt is persisted with the issue and the digest,
// the risk travels with the returned issue, and a later replay reads the
// facts instead of re-creating.
func TestCreateWithTemporaryIgnoreKnownIssueSurvivesSearchMiss(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()
	h.loseCreateReadout = true
	h.laggy = true // the marker search cannot see landed writes at all

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err == nil || issue.ID == "" {
		t.Fatalf("want the known issue plus the readback failure, got %q %v", issue.ID, err)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.Issue.ID != issue.ID {
		t.Fatalf("known issue must persist without the search, receipt issue %q", rec.Issue.ID)
	}
	if rec.Digest != temporaryIgnoreIntent("t", "b") {
		t.Fatalf("persisted digest = %q, want the payload+intent digest", rec.Digest)
	}
	// A replay verifies the repository facts; the protection is there, so
	// it succeeds without a second create.
	current, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil || current.ID != issue.ID || !hasTemporaryIgnore(current) {
		t.Fatalf("replay after a search-miss persistence = %q %v labels %v", current.ID, err, current.Labels)
	}
	if h.count() != 1 {
		t.Fatalf("remote creates = %d, want 1", h.count())
	}
}

// TestRemoveTemporaryIgnoreKeepsKnownIssueOnFailure proves the removal
// fail paths return the known issue instead of a zero record: a preflight
// refusal (nothing written) and an ordinary receipt with a manual ignore
// label both leave the issue untouched and report it.
func TestRemoveTemporaryIgnoreKeepsKnownIssueOnFailure(t *testing.T) {
	t.Parallel()
	s, h, root := withTempIgnoreServer(t, "ready")
	ctx := t.Context()

	created, err := s.CreateWithTemporaryIgnore(ctx, "demo", "t", "b", "r")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	h.preflightRemove = errors.New("guarded removal unavailable")
	kept, err := s.RemoveTemporaryIgnore(ctx, "demo", created.ID, "r")
	if err == nil || kept.ID != created.ID {
		t.Fatalf("preflight removal = %q %v, want the unchanged issue with the error", kept.ID, err)
	}
	if !hasTemporaryIgnore(kept) {
		t.Fatalf("the issue reported on a preflight refusal lost the label: %v", kept.Labels)
	}
	rec := receiptOnDisk(t, root, "demo", "r")
	if rec.RemovePending {
		t.Fatal("a preflight refusal must unbind the pending removal marker")
	}

	// An ordinary receipt whose issue carries a manual ignore label: the
	// refusal reports the receipt's own issue, not a zero record.
	plain, err := s.Create(ctx, "demo", "ordinary", "b", "r2")
	if err != nil {
		t.Fatalf("ordinary create: %v", err)
	}
	h.externalSetLabel(plain.ID, p.TemporaryIgnoreLabel)
	kept, err = s.RemoveTemporaryIgnore(ctx, "demo", plain.ID, "r2")
	if err == nil || kept.ID != plain.ID {
		t.Fatalf("ordinary-receipt removal = %q %v, want the receipt's issue with the error", kept.ID, err)
	}
	// The label itself stays on the backend whatever the receipt records.
	now, gerr := h.Get(ctx, plain.ID)
	if gerr != nil || !hasTemporaryIgnore(now) {
		t.Fatalf("the manual ignore was touched: %v, %v", now.Labels, gerr)
	}
}

// IssueHasRequestMarker mirrors the real backends' fresh-read marker
// convention: the local backend carries the request marker as a label.
func (h *tempIgnoreRemote) IssueHasRequestMarker(issue p.Issue, requestID string) bool {
	return slices.Contains(issue.Labels, "request:"+requestLabel(requestID))
}
