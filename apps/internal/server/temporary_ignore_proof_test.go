package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// proofTempIgnoreRemote wraps tempIgnoreRemote with the optional
// TemporaryIgnoreProofHost capability: the create returns a bounded opaque
// credential minted from the original create response, and the removal
// verifies that exact credential before delegating to the same-write
// removal. Fixture boundary: like tempIgnoreRemote, a fake backend — no
// real GitSocial or GitHub repository, no production write.
type proofTempIgnoreRemote struct {
	*tempIgnoreRemote

	mu     sync.Mutex
	proofs map[string]string // request -> credential minted at create

	// proofPresented records every credential the Server handed to the
	// removal, in order; proofRemoves counts verified removal mutations.
	proofPresented []string
	proofRemoves   int
}

// CreateWithTemporaryIgnoreProof behaves like the plain same-write create
// and additionally mints the credential from the create response. A failed
// create returns no credential.
func (h *proofTempIgnoreRemote) CreateWithTemporaryIgnoreProof(ctx context.Context, title, body, request string) (p.Issue, string, error) {
	issue, err := h.CreateWithTemporaryIgnore(ctx, title, body, request)
	if err != nil {
		// The proof value is unspecified on failure: nothing is minted.
		return p.Issue{}, "", err
	}
	proof := "proof:" + request + ":" + issue.ID
	h.mu.Lock()
	h.proofs[request] = proof
	h.mu.Unlock()
	return issue, proof, nil
}

// RemoveTemporaryIgnoreWithProof fails closed with zero writes unless the
// presented credential matches the one minted at this request's create.
func (h *proofTempIgnoreRemote) RemoveTemporaryIgnoreWithProof(ctx context.Context, issueID, request, proof string) (p.Issue, error) {
	h.mu.Lock()
	h.proofPresented = append(h.proofPresented, proof)
	want, ok := h.proofs[request]
	h.mu.Unlock()
	if !ok || proof != want {
		return p.Issue{}, &p.PreflightError{Err: errors.New("create-response credential does not verify; no write was made")}
	}
	issue, err := h.RemoveTemporaryIgnore(ctx, issueID, request)
	if err == nil {
		h.mu.Lock()
		h.proofRemoves++
		h.mu.Unlock()
	}
	return issue, err
}

// rotateCredential replaces the credential minted at create, simulating a
// backend-side invalidation so a stored credential stops verifying.
func (h *proofTempIgnoreRemote) rotateCredential(request, proof string) {
	h.mu.Lock()
	h.proofs[request] = proof
	h.mu.Unlock()
}

// presented returns a copy of the credentials presented so far.
func (h *proofTempIgnoreRemote) presented() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.proofPresented)
}

func withProofTempIgnoreServer(t *testing.T, required string) (*Server, *proofTempIgnoreRemote, string, *tempIgnoreRemote, p.Project) {
	t.Helper()
	d := testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main", RequiredLabel: required}
	f := &fixture{base: seed.base}
	inner := newTempIgnoreRemote(f, required)
	h := &proofTempIgnoreRemote{tempIgnoreRemote: inner, proofs: map[string]string{}}
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, root, inner, project
}

// TestProofCreateBindsCredentialAndRestartRemovalUsesIt proves the full
// proof journey through the real Server entries: the credential from the
// original create response is bound to the receipt in the same write as
// the digest and issue, a replay after a restart does not create again,
// and the removal hands exactly that stored credential back to the same
// host — once — with the real claim entry blocked before and released
// after.
func TestProofCreateBindsCredentialAndRestartRemovalUsesIt(t *testing.T) {
	t.Parallel()
	s, h, root, inner, project := withProofTempIgnoreServer(t, "ready")
	ctx := t.Context()
	inner.fixture.issues = nil // only the created issue exists remotely

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("proof create: %v", err)
	}
	rec := receiptOnDisk(t, root, "demo", "r1")
	if rec.IgnoreProof == "" || !rec.TemporaryIgnore || rec.Issue.ID != issue.ID || rec.Digest == "" {
		t.Fatalf("receipt %+v must bind digest, issue and credential in one write", rec)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("ignored issue must not be claimable, got job %q err %v", j.Claim, err)
	}

	// Restart: a fresh Server over the same root and host replays the
	// request from the persisted receipt without creating again.
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := s2.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("replay after restart: %v", err)
	}
	if replayed.ID != issue.ID {
		t.Fatalf("replay returned issue %q, want %q", replayed.ID, issue.ID)
	}
	if len(inner.createTIReq) != 1 {
		t.Fatalf("replay must not create again, temporary creates: %d", len(inner.createTIReq))
	}

	current, err := s2.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err != nil {
		t.Fatalf("removal with proof: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("labels %v still carry %s", current.Labels, p.TemporaryIgnoreLabel)
	}
	if !slices.Contains(current.Labels, "ready") || !slices.Contains(current.Labels, "request:"+requestLabel(hash("demo", "r1"))) {
		t.Fatalf("removal must keep the required label and marker, got %v", current.Labels)
	}
	minted := "proof:" + hash("demo", "r1") + ":" + issue.ID
	presented := h.presented()
	if len(presented) != 1 || presented[0] != minted || rec.IgnoreProof != minted {
		t.Fatalf("removal must present exactly the stored credential once, presented %v receipt %q", presented, rec.IgnoreProof)
	}
	if h.proofRemoves != 1 || inner.removes != 1 {
		t.Fatalf("exactly one removal write expected, proof=%d plain=%d", h.proofRemoves, inner.removes)
	}
	// The same claim entry releases the issue once the label is gone.
	if j, err := s2.Claim(ctx); err != nil || j.Issue.ID != issue.ID {
		t.Fatalf("after proof removal the issue must be claimable, got %q %v", j.Issue.ID, err)
	}

	// A duplicate removal read-only confirms; no credential is presented
	// and no write happens again.
	before := inner.removeCount()
	if _, err := s2.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1"); err != nil {
		t.Fatalf("duplicate removal: %v", err)
	}
	if len(h.presented()) != 1 || inner.removeCount() != before {
		t.Fatalf("duplicate removal must not write or present again: presented=%v removes=%d", h.presented(), inner.removeCount())
	}
	rec2 := receiptOnDisk(t, root, "demo", "r1")
	if !rec2.IgnoreRemoved || rec2.RemovePending {
		t.Fatalf("receipt %+v must record the confirmed removal with nothing pending", rec2)
	}
}

// TestProofRemovalFailsClosedOnStaleCredential proves the stored
// credential is verified by the same host: once the backend invalidates
// it, the removal fails closed — zero writes, label intact, pending
// unbound — and the credential never appears in the reported error.
func TestProofRemovalFailsClosedOnStaleCredential(t *testing.T) {
	t.Parallel()
	s, h, root, inner, _ := withProofTempIgnoreServer(t, "ready")
	ctx := t.Context()

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("proof create: %v", err)
	}
	rec := receiptOnDisk(t, root, "demo", "r1")
	stored := rec.IgnoreProof
	if stored == "" {
		t.Fatalf("receipt must carry the create credential")
	}
	h.rotateCredential(hash("demo", "r1"), "proof:rotated-elsewhere")

	_, err = s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err == nil {
		t.Fatalf("removal with a rotated credential must fail closed")
	}
	if strings.Contains(err.Error(), stored) || strings.Contains(err.Error(), "proof:") {
		t.Fatalf("the credential must never be echoed: %v", err)
	}
	if inner.removes != 0 || h.proofRemoves != 0 {
		t.Fatalf("a failed verification must not write: proof=%d plain=%d", h.proofRemoves, inner.removes)
	}
	current, e := inner.Get(ctx, issue.ID)
	if e != nil || !hasTemporaryIgnore(current) {
		t.Fatalf("the label must stay after a failed verification: %v %v", current.Labels, e)
	}
	rec2 := receiptOnDisk(t, root, "demo", "r1")
	if rec2.RemovePending {
		t.Fatalf("a preflight verification failure must unbind the pending marker: %+v", rec2)
	}
	// With the credential restored, the same call retries and succeeds.
	h.rotateCredential(hash("demo", "r1"), stored)
	current, err = s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err != nil || hasTemporaryIgnore(current) {
		t.Fatalf("retry after credential restore: %v labels %v", err, current.Labels)
	}
}

// TestProofHostHistoricalReceiptWithoutCredentialKeepsLabel proves the
// compatibility boundary: a receipt recorded before the proof capability
// (or adopted from a marker search) carries no credential, the credential
// is never reconstructed, the still-present label is kept, and an already
// absent label is confirmed read-only.
func TestProofHostHistoricalReceiptWithoutCredentialKeepsLabel(t *testing.T) {
	t.Parallel()
	s, h, root, inner, project := withProofTempIgnoreServer(t, "ready")
	ctx := t.Context()

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("proof create: %v", err)
	}
	// Simulate a historical record: strip the credential from the receipt.
	rec := receiptOnDisk(t, root, "demo", "r1")
	writeReceipt(t, root, "demo", "r1", requestReceipt{Digest: rec.Digest, Issue: rec.Issue, TemporaryIgnore: true})
	s2, err := New(root, []p.Project{project}, map[string]p.Host{"demo": h}, true)
	if err != nil {
		t.Fatal(err)
	}

	_, err = s2.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("historical receipt on a proof host must refuse with a reason, got %v", err)
	}
	if len(h.presented()) != 0 || inner.removes != 0 {
		t.Fatalf("no write and no credential may be presented: presented=%v removes=%d", h.presented(), inner.removes)
	}
	current, e := inner.Get(ctx, issue.ID)
	if e != nil || !hasTemporaryIgnore(current) {
		t.Fatalf("the still-present label must be kept: %v %v", current.Labels, e)
	}
	rec2 := receiptOnDisk(t, root, "demo", "r1")
	if rec2.IgnoreRemoved || rec2.RemovePending {
		t.Fatalf("a refused removal must not bind receipt state: %+v", rec2)
	}

	// Once the label is externally gone, the same call read-only confirms
	// without any credential or write.
	inner.externalRemoveLabel(issue.ID, p.TemporaryIgnoreLabel)
	current, err = s2.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err != nil {
		t.Fatalf("read-only confirmation of an absent label: %v", err)
	}
	if hasTemporaryIgnore(current) || len(h.presented()) != 0 || inner.removes != 0 {
		t.Fatalf("absence must be confirmed read-only: labels %v presented=%v removes=%d", current.Labels, h.presented(), inner.removes)
	}
	rec3 := receiptOnDisk(t, root, "demo", "r1")
	if !rec3.IgnoreRemoved || rec3.RemovePending {
		t.Fatalf("the confirmed absence must be recorded: %+v", rec3)
	}
}

// TestProofCreateLostResponseAdoptsWithoutCredential proves a create whose
// response was lost is adopted from repository facts with NO credential:
// the credential comes only from the original create success response and
// is never rebuilt from a read-back or marker search.
func TestProofCreateLostResponseAdoptsWithoutCredential(t *testing.T) {
	t.Parallel()
	s, h, root, inner, _ := withProofTempIgnoreServer(t, "ready")
	ctx := t.Context()
	inner.loseCreateMarker = true // the write lands complete, the response is lost

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("adopting a lost-response create: %v", err)
	}
	if issue.ID == "" {
		t.Fatalf("the recovered issue must travel with the error, got %+v", issue)
	}
	rec := receiptOnDisk(t, root, "demo", "r1")
	if rec.IgnoreProof != "" {
		t.Fatalf("an adopted create must never carry a fabricated credential: %+v", rec)
	}
	if !hasTemporaryIgnore(issue) {
		t.Fatalf("the adopted issue carries the full write, labels %v", issue.Labels)
	}
	// The removal now has no credential: the present label is kept.
	_, err = s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("removal without a credential must refuse with a reason, got %v", err)
	}
	if inner.removes != 0 || len(h.presented()) != 0 {
		t.Fatalf("the refused removal must not write: presented=%v removes=%d", h.presented(), inner.removes)
	}
	if _, ok := p.TemporaryIgnoreProof(h); !ok {
		t.Fatalf("the proof fixture must satisfy the capability check")
	}
}

func writeReceipt(t *testing.T, root, project, id string, r requestReceipt) {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "requests", hash(project, id)), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// proofOnlyRemote exposes ONLY the proof-carrying capability over a
// proofTempIgnoreRemote. By embedding the Host as an interface value and
// declaring nothing but the two proof methods, it deliberately omits
// CreateWithTemporaryIgnore/RemoveTemporaryIgnore from its method set:
// protocol.TemporaryIgnore reports false for it and only
// TemporaryIgnoreProof holds. The Server must accept the proof capability
// standing alone — both at create and at removal.
type proofOnlyRemote struct {
	p.Host
	inner *proofTempIgnoreRemote
}

func (h *proofOnlyRemote) CreateWithTemporaryIgnoreProof(ctx context.Context, title, body, request string) (p.Issue, string, error) {
	return h.inner.CreateWithTemporaryIgnoreProof(ctx, title, body, request)
}

func (h *proofOnlyRemote) RemoveTemporaryIgnoreWithProof(ctx context.Context, issueID, request, proof string) (p.Issue, error) {
	return h.inner.RemoveTemporaryIgnoreWithProof(ctx, issueID, request, proof)
}

// TestProofOnlyHostSupportedWithoutPlainCapability proves the Server's
// capability dispatch accepts a host that offers only the proof-carrying
// capability: the protected create runs, the credential is bound to the
// receipt, the claim entry is blocked, and the removal presents exactly
// the stored credential to the same host. A host implementing only the
// plain capability was already covered by the original tests; this pins
// the other half of the unified Create/Remove probe.
func TestProofOnlyHostSupportedWithoutPlainCapability(t *testing.T) {
	t.Parallel()
	s0, _, _, inner, project := withProofTempIgnoreServer(t, "ready")
	pt := s0.hosts["demo"].(*proofTempIgnoreRemote)
	only := &proofOnlyRemote{Host: pt, inner: pt}
	if _, ok := p.TemporaryIgnore(only); ok {
		t.Fatalf("proofOnlyRemote must not satisfy TemporaryIgnoreHost")
	}
	if _, ok := p.TemporaryIgnoreProof(only); !ok {
		t.Fatalf("proofOnlyRemote must satisfy TemporaryIgnoreProofHost")
	}
	root := t.TempDir()
	s, err := New(root, []p.Project{project}, map[string]p.Host{"demo": only}, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = s0
	ctx := t.Context()
	inner.fixture.issues = nil // only the created issue exists remotely

	issue, err := s.CreateWithTemporaryIgnore(ctx, "demo", "held work", "do it", "r1")
	if err != nil {
		t.Fatalf("proof-only create: %v", err)
	}
	rec := receiptOnDisk(t, root, "demo", "r1")
	if rec.IgnoreProof == "" || !rec.TemporaryIgnore || rec.Issue.ID != issue.ID {
		t.Fatalf("receipt %+v must bind credential, issue and intent in one write", rec)
	}
	if !hasTemporaryIgnore(issue) {
		t.Fatalf("proof-only create must carry %s, labels %v", p.TemporaryIgnoreLabel, issue.Labels)
	}
	if j, err := s.Claim(ctx); err != nil || j.Claim != "" {
		t.Fatalf("ignored issue must not be claimable, got job %q err %v", j.Claim, err)
	}

	// Removal on a proof-only host must go through the proof method.
	current, err := s.RemoveTemporaryIgnore(ctx, "demo", issue.ID, "r1")
	if err != nil {
		t.Fatalf("proof-only removal: %v", err)
	}
	if hasTemporaryIgnore(current) {
		t.Fatalf("labels %v still carry %s", current.Labels, p.TemporaryIgnoreLabel)
	}
	minted := "proof:" + hash("demo", "r1") + ":" + issue.ID
	presented := only.inner.presented()
	if len(presented) != 1 || presented[0] != minted {
		t.Fatalf("removal must present exactly the stored credential once, presented %v", presented)
	}
	if only.inner.proofRemoves != 1 || inner.removes != 1 {
		t.Fatalf("exactly one removal write expected, proof=%d plain=%d", only.inner.proofRemoves, inner.removes)
	}
	if j, err := s.Claim(ctx); err != nil || j.Issue.ID != issue.ID {
		t.Fatalf("after removal the issue must be claimable, got %q %v", j.Issue.ID, err)
	}
}
