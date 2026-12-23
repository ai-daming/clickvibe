package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Server-side regression tests for requirement versions issued to a claim
// through /exec/issue (#689): an async integration saved against the issue
// version the Team actually received stays valid after a later platform
// edit, while a digest never issued to this live claim is still refused.

func issueCall(h http.Handler, claim string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/exec/issue", nil)
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", claim)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func mustReadClaimIssue(t *testing.T, s *Server, claim string) p.Issue {
	t.Helper()
	w := issueCall(execH(s), claim)
	if w.Code != http.StatusOK {
		t.Fatalf("read claim issue: HTTP %d %q", w.Code, w.Body.String())
	}
	var iss p.Issue
	if err := json.Unmarshal(w.Body.Bytes(), &iss); err != nil {
		t.Fatalf("decode claim issue: %v", err)
	}
	return iss
}

func progressUploadForDigest(t *testing.T, pr p.Project, j p.Job, issueDigest, content, expect string) (p.ProgressUpload, []byte, string) {
	t.Helper()
	clone := progressClone(t, pr, j.Base)
	candidate := progressCommitFile(t, clone, "feature.txt", content)
	meta := p.ProgressCommitMeta{Candidate: candidate, Base: j.Base, Digest: issueDigest, Sources: []string{candidate}}
	version := progressMetaCommit(t, clone, meta, p.EmptyTreeOID)
	bundle := progressBundleBytes(t, clone, "refs/clickvibe/progress/fixture", version, j.Base)
	return progressUploadFor(t, j, meta, version, expect), bundle, version
}

func serveProgressUpload(t *testing.T, s *Server, claim string, upload p.ProgressUpload, bundle []byte) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	acc639Handler(t, s).ServeHTTP(w, progressRequest(t, claim, upload, bundle))
	return w
}

func TestProgressAcceptsRequirementVersionIssuedToClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	f.issues[0].Body = "goal B"
	read := mustReadClaimIssue(t, s, j.Claim)
	if read.ID != j.Issue.ID || read.Body != "goal B" {
		t.Fatalf("claim issue read = %+v", read)
	}
	issued := p.Digest(read)
	if issued == j.Digest {
		t.Fatal("fixture edit must change the issue digest")
	}
	upload, bundle, version := progressUploadForDigest(t, pr, j, issued, "integrated B work\n", "")
	if w := serveProgressUpload(t, s, j.Claim, upload, bundle); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("progress for issued version: HTTP %d %q", w.Code, w.Body.String())
	}
	ref, err := p.ProgressRef(j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version {
		t.Fatalf("progress ref = %s, want %s", got, version)
	}
	jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID)
	if err != nil || jp == nil || jp.Digest != issued || jp.Version != version {
		t.Fatalf("readJobProgress = %+v, %v", jp, err)
	}
	// The issued version changes only the allowed progress basis: formal
	// heads, decisions and the live lease keep their own semantics.
	if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", "refs/heads/"+j.Branch); got != "" {
		t.Fatalf("progress moved the formal task branch: %q", got)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Handoff != nil || d.Delivery != nil || d.Hold != "" || d.Ready != nil {
		t.Fatalf("progress changed formal decision state: %+v, %v", d, err)
	}
	if s.owner(pr.Name, j.Issue.ID) != j.Claim || f.merges != 0 || f.closes != 0 {
		t.Fatalf("progress touched delivery or lease: owner=%q merges=%d closes=%d", s.owner(pr.Name, j.Issue.ID), f.merges, f.closes)
	}

	// A second confirmed save against the same issued version still uses CAS.
	upload2, bundle2, version2 := progressUploadForDigest(t, pr, j, issued, "integrated B work 2\n", version)
	if w := serveProgressUpload(t, s, j.Claim, upload2, bundle2); w.Code != http.StatusOK {
		t.Fatalf("second progress for issued version: HTTP %d %q", w.Code, w.Body.String())
	}
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version2 {
		t.Fatalf("progress ref after CAS = %s, want %s", got, version2)
	}
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err != nil || jp == nil || jp.Digest != issued || jp.Version != version2 {
		t.Fatalf("readJobProgress after CAS = %+v, %v", jp, err)
	}
}

func TestProgressRejectsRequirementVersionNotIssuedToClaim(t *testing.T) {
	t.Parallel()
	t.Run("platform edit never read", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, err := s.Claim(t.Context())
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %+v %v", j, err)
		}
		f.issues[0].Body = "goal B"
		unissued := digest(f.issues[0])
		for _, digestValue := range []string{unissued, strings.Repeat("f", 64)} {
			upload, bundle, _ := progressUploadForDigest(t, pr, j, digestValue, "work\n", "")
			w := serveProgressUpload(t, s, j.Claim, upload, bundle)
			if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "digest does not match") {
				t.Fatalf("unissued digest %q: HTTP %d %q", digestValue, w.Code, w.Body.String())
			}
		}
		ref, _ := p.ProgressRef(j.Issue.ID)
		if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", ref); got != "" {
			t.Fatalf("rejected digest wrote progress ref: %q", got)
		}
		if s.owner(pr.Name, j.Issue.ID) != j.Claim {
			t.Fatal("rejected digest lost the live lease")
		}
	})

	t.Run("failed issue read is not an issuance", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, err := s.Claim(t.Context())
		if err != nil || j.Claim == "" {
			t.Fatalf("claim: %+v %v", j, err)
		}
		f.issues[0].Body = "goal B"
		issued := digest(f.issues[0])
		f.failGet = 1
		if w := issueCall(execH(s), j.Claim); w.Code == http.StatusOK {
			t.Fatalf("failed issue read answered success: %d %s", w.Code, w.Body.String())
		}
		upload, bundle, _ := progressUploadForDigest(t, pr, j, issued, "work\n", "")
		if w := serveProgressUpload(t, s, j.Claim, upload, bundle); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("failed read authorized progress: HTTP %d %q", w.Code, w.Body.String())
		}
		// A later successful read is the real issuance and then succeeds.
		mustReadClaimIssue(t, s, j.Claim)
		upload2, bundle2, _ := progressUploadForDigest(t, pr, j, issued, "work 2\n", "")
		if w := serveProgressUpload(t, s, j.Claim, upload2, bundle2); w.Code != http.StatusOK {
			t.Fatalf("successful read did not authorize progress: HTTP %d %q", w.Code, w.Body.String())
		}
	})
}

func TestProgressIssuedVersionScopedToLiveClaim(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	j1, err := s.Claim(ctx)
	if err != nil || j1.Claim == "" {
		t.Fatalf("claim 1: %+v %v", j1, err)
	}
	f.issues[0].Body = "goal B"
	issuedB := p.Digest(mustReadClaimIssue(t, s, j1.Claim))
	uploadB, bundleB, _ := progressUploadForDigest(t, pr, j1, issuedB, "j1 work on B\n", "")

	now := s.now
	s.now = func() time.Time { return now().Add(ttl + time.Second) }
	t.Cleanup(func() { s.now = now })
	// The old claim's issued version is no authority once its lease expired.
	if w := serveProgressUpload(t, s, j1.Claim, uploadB, bundleB); w.Code != http.StatusConflict || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatalf("expired claim used issued version: HTTP %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	ref, _ := p.ProgressRef(j1.Issue.ID)
	if got := gitTest(t, pr.Path, "for-each-ref", "--format=%(objectname)", ref); got != "" {
		t.Fatalf("expired claim wrote progress ref: %q", got)
	}

	// A new claim on a later edit gets a fresh authority; the old claim's
	// issued digest is not inherited, and the old claim token stays stale.
	f.issues[0].Body = "goal C"
	j2, err := s.Claim(ctx)
	if err != nil || j2.Claim == "" || j2.Claim == j1.Claim {
		t.Fatalf("claim 2: %+v %v", j2, err)
	}
	if j2.Digest == issuedB {
		t.Fatal("new claim must bind the edited issue version")
	}
	uploadOld, bundleOld, _ := progressUploadForDigest(t, pr, j2, issuedB, "j2 work credited to old issue\n", "")
	if w := serveProgressUpload(t, s, j2.Claim, uploadOld, bundleOld); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "digest does not match") {
		t.Fatalf("new claim inherited old issued digest: HTTP %d %q", w.Code, w.Body.String())
	}
	if w := serveProgressUpload(t, s, j1.Claim, uploadB, bundleB); w.Code != http.StatusConflict || w.Header().Get("X-ClickVibe-Lease-Expired") != "1" {
		t.Fatalf("replaced old claim: HTTP %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	// The new claim's own issued version still saves normally.
	uploadC, bundleC, _ := progressUploadForDigest(t, pr, j2, j2.Digest, "j2 work on C\n", "")
	if w := serveProgressUpload(t, s, j2.Claim, uploadC, bundleC); w.Code != http.StatusOK {
		t.Fatalf("new claim progress: HTTP %d %q", w.Code, w.Body.String())
	}
}

func TestProgressIssuedVersionsSurviveLaterEditAndCAS(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	f.issues[0].Body = "goal B"
	issuedB := p.Digest(mustReadClaimIssue(t, s, j.Claim))
	f.issues[0].Body = "goal C"
	issuedC := p.Digest(mustReadClaimIssue(t, s, j.Claim))
	if issuedB == issuedC || issuedC == j.Digest {
		t.Fatalf("fixture versions must differ: %q %q %q", j.Digest, issuedB, issuedC)
	}
	// An async save for the earlier issued version lands after the later
	// edit was already issued and read.
	uploadB, bundleB, versionB := progressUploadForDigest(t, pr, j, issuedB, "work on B\n", "")
	if w := serveProgressUpload(t, s, j.Claim, uploadB, bundleB); w.Code != http.StatusOK {
		t.Fatalf("older issued version after later edit: HTTP %d %q", w.Code, w.Body.String())
	}
	// The later issued version still saves through the normal CAS.
	uploadC, bundleC, versionC := progressUploadForDigest(t, pr, j, issuedC, "work on C\n", versionB)
	if w := serveProgressUpload(t, s, j.Claim, uploadC, bundleC); w.Code != http.StatusOK {
		t.Fatalf("later issued version after CAS: HTTP %d %q", w.Code, w.Body.String())
	}
	ref, _ := p.ProgressRef(j.Issue.ID)
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != versionC {
		t.Fatalf("progress ref = %s, want %s", got, versionC)
	}
	if jp, err := readJobProgress(ctx, pr.Path, j.Issue.ID); err != nil || jp == nil || jp.Digest != issuedC {
		t.Fatalf("readJobProgress = %+v, %v", jp, err)
	}
}

// gatedIssueHost can hold one Get after it has read the issue, simulating
// an in-flight issue response that returns after a later edit was read.
type gatedIssueHost struct {
	*fixture
	mu      sync.Mutex
	hold    bool
	entered chan struct{}
	release chan struct{}
}

func (h *gatedIssueHost) arm() (entered, release chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hold = true
	h.entered = make(chan struct{})
	h.release = make(chan struct{})
	return h.entered, h.release
}

func (h *gatedIssueHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.mu.Lock()
	hold := h.hold
	h.hold = false
	entered, release := h.entered, h.release
	h.mu.Unlock()
	iss, err := h.fixture.Get(ctx, id)
	if hold {
		close(entered)
		<-release
	}
	return iss, err
}

func TestProgressInFlightIssueReadDoesNotDisplaceLaterVersion(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	host := &gatedIssueHost{fixture: f}
	s.hosts[pr.Name] = host
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	f.issues[0].Body = "goal B"
	entered, release := host.arm()
	h := execH(s)
	type issueResult struct {
		code int
		body []byte
	}
	first := make(chan issueResult, 1)
	go func() {
		w := issueCall(h, j.Claim)
		first <- issueResult{code: w.Code, body: append([]byte(nil), w.Body.Bytes()...)}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight issue read did not reach the host")
	}
	f.issues[0].Body = "goal C"
	readC := mustReadClaimIssue(t, s, j.Claim)
	issuedC := p.Digest(readC)
	close(release)
	var r1 issueResult
	select {
	case r1 = <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight issue read did not finish")
	}
	if r1.code != http.StatusOK {
		t.Fatalf("in-flight issue read: HTTP %d %q", r1.code, r1.body)
	}
	var readB p.Issue
	if err := json.Unmarshal(r1.body, &readB); err != nil {
		t.Fatal(err)
	}
	issuedB := p.Digest(readB)
	if issuedB == issuedC || readB.Body != "goal B" || readC.Body != "goal C" {
		t.Fatalf("in-flight response/read mismatch: B=%+v C=%+v", readB, readC)
	}
	// Both actually issued versions remain valid in either arrival order,
	// and the late B response never displaced the already issued C.
	uploadC, bundleC, versionC := progressUploadForDigest(t, pr, j, issuedC, "work on C\n", "")
	if w := serveProgressUpload(t, s, j.Claim, uploadC, bundleC); w.Code != http.StatusOK {
		t.Fatalf("issued C after late B response: HTTP %d %q", w.Code, w.Body.String())
	}
	uploadB, bundleB, versionB := progressUploadForDigest(t, pr, j, issuedB, "work on B\n", versionC)
	if w := serveProgressUpload(t, s, j.Claim, uploadB, bundleB); w.Code != http.StatusOK {
		t.Fatalf("late issued B after C: HTTP %d %q", w.Code, w.Body.String())
	}
	ref, _ := p.ProgressRef(j.Issue.ID)
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != versionB {
		t.Fatalf("progress ref = %s, want %s", got, versionB)
	}
}

// blockingIssueHost holds a Get until released, without touching any
// server lock while it waits.
type blockingIssueHost struct {
	*fixture
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (h *blockingIssueHost) Get(ctx context.Context, id string) (p.Issue, error) {
	iss, err := h.fixture.Get(ctx, id)
	h.once.Do(func() { close(h.entered) })
	<-h.release
	return iss, err
}

func TestProgressIssueReadKeepsLeaseRenewalIndependent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	f.issues[0].Body = "goal B"
	issuedB := digest(f.issues[0])
	host := &blockingIssueHost{fixture: f, entered: make(chan struct{}), release: make(chan struct{})}
	s.hosts[pr.Name] = host
	t.Cleanup(func() {
		select {
		case <-host.release:
		default:
			close(host.release)
		}
	})
	h := execH(s)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- issueCall(h, j.Claim) }()
	select {
	case <-host.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("issue read did not enter the host")
	}
	before := leaseUntil(s, j.Claim)
	ticks := make(chan error, 1)
	go func() { ticks <- s.tick(ctx, j.Claim, runnerIdentity{}) }()
	select {
	case err := <-ticks:
		if err != nil {
			t.Fatalf("renewal during issue read: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("issue read blocked lease renewal")
	}
	if after := leaseUntil(s, j.Claim); !after.After(before) {
		t.Fatalf("renewal did not extend the lease: %v -> %v", before, after)
	}
	close(host.release)
	select {
	case w := <-done:
		if w.Code != http.StatusOK {
			t.Fatalf("issue read after release: HTTP %d %q", w.Code, w.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("issue read did not finish after release")
	}
	upload, bundle, _ := progressUploadForDigest(t, pr, j, issuedB, "work after renewal\n", "")
	if w := serveProgressUpload(t, s, j.Claim, upload, bundle); w.Code != http.StatusOK {
		t.Fatalf("progress after concurrent renewal: HTTP %d %q", w.Code, w.Body.String())
	}
}

func TestProgressIssuedVersionPersistsAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	f.issues[0].Body = "goal B"
	issuedB := p.Digest(mustReadClaimIssue(t, s, j.Claim))
	upload, bundle, version := progressUploadForDigest(t, pr, j, issuedB, "work before restart\n", "")
	s = restart(t, s, pr)
	if w := serveProgressUpload(t, s, j.Claim, upload, bundle); w.Code != http.StatusOK {
		t.Fatalf("issued version after restart: HTTP %d %q", w.Code, w.Body.String())
	}
	ref, _ := p.ProgressRef(j.Issue.ID)
	if got := gitTest(t, pr.Path, "rev-parse", "--verify", ref); got != version {
		t.Fatalf("progress ref after restart = %s, want %s", got, version)
	}
}
