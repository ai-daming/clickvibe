package protocol

// Contract tests for the #828 cross-platform verification protocol skeleton:
// endpoint/header constants, binding an uploaded progress candidate to the
// original claim/project/issue/head/baseline/requirement, target matching,
// idempotency and late isolation, bounded wait, real execution facts and
// explicit untested status.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	verifyTestHead    = "1111111111111111111111111111111111111111"
	verifyTestStart   = "2222222222222222222222222222222222222222"
	verifyTestBase    = "3333333333333333333333333333333333333333"
	verifyTestVersion = "4444444444444444444444444444444444444444"
	verifyTestDigest  = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	verifyTestClaim   = "abababababababababababababababababababababababababab"
	verifyTestRequest = "verify-828-1"
	verifyTestScope   = "macOS candidate acceptance and archive recovery"
)

func verifyTestProgress(t *testing.T) JobProgress {
	t.Helper()
	ref, err := ProgressRef("828")
	if err != nil {
		t.Fatal(err)
	}
	return JobProgress{
		Ref:       ref,
		Start:     verifyTestStart,
		Candidate: verifyTestHead,
		Base:      verifyTestBase,
		Digest:    verifyTestDigest,
		Version:   verifyTestVersion,
	}
}

func verifyTestJob() Job {
	return Job{
		Claim:   verifyTestClaim,
		Project: Project{Name: "demo"},
		Issue:   Issue{ID: "828"},
		Digest:  verifyTestDigest,
	}
}

func verifyTestBinding(t *testing.T) PlatformVerifyBinding {
	t.Helper()
	b, err := PlatformVerifyBindingFor(verifyTestJob(), verifyTestProgress(t))
	if err != nil {
		t.Fatalf("binding fixture: %v", err)
	}
	return b
}

func verifyTestRequestFixture(t *testing.T) PlatformVerifyRequest {
	t.Helper()
	return PlatformVerifyRequest{
		RequestID: verifyTestRequest,
		Binding:   verifyTestBinding(t),
		Target:    PlatformTarget{HostOS: "darwin", HostArch: "arm64"},
		Scope:     verifyTestScope,
		Commands: []PlatformVerifyCommand{
			{Name: "build", Argv: []string{"go", "build", "./..."}},
			{Name: "acceptance", Argv: []string{"go", "test", "./internal/protocol"}},
		},
	}
}

func verifyIntPtr(v int) *int { return &v }

func verifyTestTime() time.Time {
	return time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
}

func verifyTestReceipt(t *testing.T, req PlatformVerifyRequest) PlatformVerifyReceipt {
	t.Helper()
	base := verifyTestTime()
	results := make([]PlatformVerifyCommandResult, 0, len(req.Commands))
	for i, cmd := range req.Commands {
		start := base.Add(time.Duration(i) * time.Minute)
		end := start.Add(10 * time.Second)
		results = append(results, PlatformVerifyCommandResult{
			Name:      cmd.Name,
			Argv:      slices.Clone(cmd.Argv),
			Outcome:   PlatformVerifyPassed,
			StartedAt: start,
			EndedAt:   end,
			ExitCode:  verifyIntPtr(0),
		})
	}
	arch := req.Target.HostArch
	if arch == "" {
		arch = "amd64"
	}
	return PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   1,
		Actual:    PlatformTarget{HostOS: req.Target.HostOS, HostArch: arch},
		Entry:     PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   PlatformVerifyPassed,
		StartedAt: base,
		EndedAt:   base.Add(time.Duration(len(results)-1)*time.Minute + 10*time.Second),
		Commands:  results,
	}
}

func cloneVerifyReceipt(r PlatformVerifyReceipt) PlatformVerifyReceipt {
	out := r
	out.Gaps = slices.Clone(r.Gaps)
	out.Commands = make([]PlatformVerifyCommandResult, len(r.Commands))
	for i, c := range r.Commands {
		out.Commands[i] = c
		out.Commands[i].Argv = slices.Clone(c.Argv)
		if c.ExitCode != nil {
			out.Commands[i].ExitCode = verifyIntPtr(*c.ExitCode)
		}
	}
	return out
}

func cloneVerifyRequest(r PlatformVerifyRequest) PlatformVerifyRequest {
	out := r
	out.Commands = make([]PlatformVerifyCommand, len(r.Commands))
	for i, c := range r.Commands {
		out.Commands[i] = c
		out.Commands[i].Argv = slices.Clone(c.Argv)
		out.Commands[i].Required = slices.Clone(c.Required)
	}
	return out
}

func TestPlatformVerifyContractSurface(t *testing.T) {
	if PlatformVerifyRequestPath != "platform-verify/request" ||
		PlatformVerifyQueryPath != "platform-verify/query" ||
		PlatformVerifyClaimPath != "platform-verify/claim" ||
		PlatformVerifyReceiptPath != "platform-verify/receipt" {
		t.Fatalf("verification HTTP operation names changed: %q %q %q %q",
			PlatformVerifyRequestPath, PlatformVerifyQueryPath, PlatformVerifyClaimPath, PlatformVerifyReceiptPath)
	}
	if PlatformVerifyLeaseHeader != "X-ClickVibe-Verify" {
		t.Fatalf("verification lease header = %q", PlatformVerifyLeaseHeader)
	}
	if PlatformVerifyEntry != "platform-verify" {
		t.Fatalf("verification entry word = %q", PlatformVerifyEntry)
	}
	states := []string{PlatformVerifyPending, PlatformVerifyClaimed, PlatformVerifyPassed, PlatformVerifyFailed, PlatformVerifyUntested}
	seen := map[string]bool{}
	for _, s := range states {
		if s == "" || seen[s] {
			t.Fatalf("duplicate or empty state %q", s)
		}
		seen[s] = true
	}
	acks := []string{PlatformVerifyReceiptAccepted, PlatformVerifyReceiptDuplicate, PlatformVerifyReceiptStale, PlatformVerifyReceiptConflict}
	seen = map[string]bool{}
	for _, a := range acks {
		if a == "" || seen[a] {
			t.Fatalf("duplicate or empty ack %q", a)
		}
		seen[a] = true
	}
	if PlatformVerifyDefaultWaitSeconds <= 0 || PlatformVerifyMaxWaitSeconds < PlatformVerifyDefaultWaitSeconds {
		t.Fatalf("wait bounds wrong: default=%d max=%d", PlatformVerifyDefaultWaitSeconds, PlatformVerifyMaxWaitSeconds)
	}
	if PlatformVerifyLeaseTTL <= 0 || PlatformVerifyLeaseTTL >= time.Duration(PlatformVerifyDefaultWaitSeconds)*time.Second {
		t.Fatalf("lease TTL must be short relative to the wait bound: %v", PlatformVerifyLeaseTTL)
	}
}

func TestPlatformVerifyBindingContract(t *testing.T) {
	t.Run("builds from uploaded progress without exposing the raw claim", func(t *testing.T) {
		job := verifyTestJob()
		progress := verifyTestProgress(t)
		b, err := PlatformVerifyBindingFor(job, progress)
		if err != nil {
			t.Fatalf("binding: %v", err)
		}
		if b.Project != "demo" || b.Issue != "828" || b.Head != verifyTestHead ||
			b.Base != verifyTestBase || b.Digest != verifyTestDigest ||
			b.ProgressRef != progress.Ref || b.ProgressVersion != verifyTestVersion {
			t.Fatalf("binding fields wrong: %+v", b)
		}
		if b.OriginSession != RunSession(job.Claim) || b.OriginSession == job.Claim {
			t.Fatalf("origin session = %q, want RunSession(claim)", b.OriginSession)
		}
		if err := b.Validate(); err != nil {
			t.Fatalf("valid binding rejected: %v", err)
		}
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), job.Claim) {
			t.Fatalf("binding leaked the raw claim key: %s", data)
		}
		if !strings.Contains(string(data), `"origin_session":"`+b.OriginSession+`"`) {
			t.Fatalf("binding wire missing origin_session: %s", data)
		}
	})

	t.Run("v2 progress with no integrated candidate binds the start head", func(t *testing.T) {
		progress := verifyTestProgress(t)
		progress.Candidate = ""
		progress.Start = verifyTestStart
		b, err := PlatformVerifyBindingFor(verifyTestJob(), progress)
		if err != nil {
			t.Fatalf("binding without candidate: %v", err)
		}
		if b.Head != verifyTestStart {
			t.Fatalf("head = %q, want start %q", b.Head, verifyTestStart)
		}
	})

	t.Run("rejects missing or mismatched origin facts", func(t *testing.T) {
		job := verifyTestJob()
		progress := verifyTestProgress(t)
		noClaim := job
		noClaim.Claim = ""
		if _, err := PlatformVerifyBindingFor(noClaim, progress); err == nil {
			t.Fatal("missing origin claim must be rejected")
		}
		otherDigest := job
		otherDigest.Digest = strings.Repeat("e", 64)
		if _, err := PlatformVerifyBindingFor(otherDigest, progress); err == nil {
			t.Fatal("progress from another requirement version must be rejected")
		}
		otherRef, err := ProgressRef("999")
		if err != nil {
			t.Fatal(err)
		}
		wrongRef := progress
		wrongRef.Ref = otherRef
		if _, err := PlatformVerifyBindingFor(job, wrongRef); err == nil {
			t.Fatal("progress ref for another issue must be rejected")
		}
	})

	t.Run("binding validation rejects unsafe or incomplete fields", func(t *testing.T) {
		base := verifyTestBinding(t)
		mutate := func(f func(*PlatformVerifyBinding)) error {
			b := base
			f(&b)
			return b.Validate()
		}
		cases := map[string]func(*PlatformVerifyBinding){
			"empty project":        func(b *PlatformVerifyBinding) { b.Project = " " },
			"control in issue":     func(b *PlatformVerifyBinding) { b.Issue = "82\n8" },
			"short origin session": func(b *PlatformVerifyBinding) { b.OriginSession = strings.Repeat("a", 31) },
			"bad head":             func(b *PlatformVerifyBinding) { b.Head = "not-an-oid" },
			"zero head":            func(b *PlatformVerifyBinding) { b.Head = strings.Repeat("0", 40) },
			"bad base":             func(b *PlatformVerifyBinding) { b.Base = "" },
			"empty digest":         func(b *PlatformVerifyBinding) { b.Digest = "" },
			"multiline digest":     func(b *PlatformVerifyBinding) { b.Digest = "d\nx" },
			"wrong progress ref":   func(b *PlatformVerifyBinding) { b.ProgressRef = ProgressRefNamespace + strings.Repeat("f", 64) },
			"bad progress version": func(b *PlatformVerifyBinding) { b.ProgressVersion = "zzz" },
		}
		for name, f := range cases {
			if err := mutate(f); err == nil {
				t.Fatalf("%s: invalid binding accepted", name)
			}
		}
	})

	t.Run("stale reasons isolate late evidence from current facts", func(t *testing.T) {
		job := verifyTestJob()
		progress := verifyTestProgress(t)
		b := verifyTestBinding(t)
		if reason := b.StaleReason(job, &progress); reason != "" {
			t.Fatalf("matching binding stale: %q", reason)
		}
		mutateJob := func(f func(*Job)) string {
			j := job
			f(&j)
			return b.StaleReason(j, &progress)
		}
		if got := mutateJob(func(j *Job) { j.Project.Name = "other" }); got != PlatformVerifyStaleOrigin {
			t.Fatalf("project change stale reason = %q", got)
		}
		if got := mutateJob(func(j *Job) { j.Issue.ID = "829" }); got != PlatformVerifyStaleOrigin {
			t.Fatalf("issue change stale reason = %q", got)
		}
		if got := mutateJob(func(j *Job) { j.Claim = strings.Repeat("cd", 24) }); got != PlatformVerifyStaleClaim {
			t.Fatalf("claim change stale reason = %q", got)
		}
		if got := mutateJob(func(j *Job) { j.Digest = strings.Repeat("e", 64) }); got != PlatformVerifyStaleRequirement {
			t.Fatalf("job requirement change stale reason = %q", got)
		}
		if got := b.StaleReason(job, nil); got != PlatformVerifyStaleProgress {
			t.Fatalf("missing current progress stale reason = %q", got)
		}
		mutateProgress := func(f func(*JobProgress)) string {
			p := progress
			f(&p)
			return b.StaleReason(job, &p)
		}
		if got := mutateProgress(func(p *JobProgress) { p.Digest = strings.Repeat("e", 64) }); got != PlatformVerifyStaleRequirement {
			t.Fatalf("progress requirement change stale reason = %q", got)
		}
		if got := mutateProgress(func(p *JobProgress) { p.Base = strings.Repeat("5", 40) }); got != PlatformVerifyStaleBaseline {
			t.Fatalf("baseline change stale reason = %q", got)
		}
		if got := mutateProgress(func(p *JobProgress) {
			p.Candidate = strings.Repeat("6", 40)
			p.Version = strings.Repeat("7", 40)
		}); got != PlatformVerifyStaleCandidate {
			t.Fatalf("candidate change stale reason = %q", got)
		}
		if got := mutateProgress(func(p *JobProgress) { p.Version = strings.Repeat("7", 40) }); got != PlatformVerifyStaleProgress {
			t.Fatalf("progress version change stale reason = %q", got)
		}
		if got := mutateProgress(func(p *JobProgress) { p.Start = "bad" }); got != PlatformVerifyStaleProgress {
			t.Fatalf("invalid current progress stale reason = %q", got)
		}
	})
}

func TestPlatformVerifyTargetMatching(t *testing.T) {
	if err := (PlatformTarget{HostOS: "darwin"}).Validate(); err != nil {
		t.Fatalf("OS-only target rejected: %v", err)
	}
	if err := (PlatformTarget{HostOS: "darwin", HostArch: "arm64"}).Validate(); err != nil {
		t.Fatalf("OS/arch target rejected: %v", err)
	}
	for _, bad := range []PlatformTarget{
		{},
		{HostOS: "Darwin"},
		{HostOS: "darwin", HostArch: "ARM64"},
		{HostOS: "darwin x"},
		{HostOS: strings.Repeat("a", 17)},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("invalid target %+v accepted", bad)
		}
	}
	anyArch := PlatformTarget{HostOS: "darwin"}
	if !anyArch.Matches("darwin", "arm64") || !anyArch.Matches("darwin", "amd64") {
		t.Fatal("OS-only target must match any architecture on that OS")
	}
	exact := PlatformTarget{HostOS: "darwin", HostArch: "arm64"}
	if !exact.Matches("darwin", "arm64") {
		t.Fatal("exact target should match")
	}
	if exact.Matches("darwin", "amd64") || exact.Matches("linux", "arm64") {
		t.Fatal("wrong architecture or OS must not match")
	}
	if exact.Matches("", "arm64") || exact.Matches("darwin", "") {
		t.Fatal("missing actual platform must not match")
	}
}

func TestPlatformVerifyRequestContract(t *testing.T) {
	req := verifyTestRequestFixture(t)
	if err := req.Validate(); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	now := verifyTestTime()
	if got := req.WaitDuration(); got != time.Duration(PlatformVerifyDefaultWaitSeconds)*time.Second {
		t.Fatalf("default wait = %v", got)
	}
	if got := req.Deadline(now); !got.Equal(now.Add(req.WaitDuration())) {
		t.Fatalf("deadline = %v", got)
	}
	req.WaitSeconds = 60
	if got := req.WaitDuration(); got != time.Minute {
		t.Fatalf("explicit wait = %v", got)
	}
	req.WaitSeconds = PlatformVerifyMaxWaitSeconds + 100
	if got := req.WaitDuration(); got != time.Duration(PlatformVerifyMaxWaitSeconds)*time.Second {
		t.Fatalf("oversized wait was not clamped: %v", got)
	}
	if err := req.Validate(); err == nil {
		t.Fatal("oversized wait_seconds must be rejected")
	}
	req.WaitSeconds = -1
	if err := req.Validate(); err == nil {
		t.Fatal("negative wait_seconds must be rejected")
	}

	valid := verifyTestRequestFixture(t)
	cases := map[string]func(*PlatformVerifyRequest){
		"bad request id":   func(r *PlatformVerifyRequest) { r.RequestID = "bad id" },
		"empty binding":    func(r *PlatformVerifyRequest) { r.Binding = PlatformVerifyBinding{} },
		"bad target":       func(r *PlatformVerifyRequest) { r.Target = PlatformTarget{} },
		"empty scope":      func(r *PlatformVerifyRequest) { r.Scope = "  " },
		"control in scope": func(r *PlatformVerifyRequest) { r.Scope = "mac\nos" },
		"too long scope":   func(r *PlatformVerifyRequest) { r.Scope = strings.Repeat("x", PlatformVerifyMaxScopeRunes+1) },
		"no commands":      func(r *PlatformVerifyRequest) { r.Commands = nil },
		"too many commands": func(r *PlatformVerifyRequest) {
			r.Commands = make([]PlatformVerifyCommand, PlatformVerifyMaxCommands+1)
		},
		"duplicate command": func(r *PlatformVerifyRequest) { r.Commands = append(r.Commands, r.Commands[0]) },
		"bad command name":  func(r *PlatformVerifyRequest) { r.Commands[0].Name = "bad name" },
		"empty argv":        func(r *PlatformVerifyRequest) { r.Commands[0].Argv = nil },
		"empty executable":  func(r *PlatformVerifyRequest) { r.Commands[0].Argv[0] = " " },
		"nul argument":      func(r *PlatformVerifyRequest) { r.Commands[0].Argv[1] = "a\x00b" },
		"too many argv":     func(r *PlatformVerifyRequest) { r.Commands[0].Argv = make([]string, PlatformVerifyMaxArgv+1) },
		"too many command bytes": func(r *PlatformVerifyRequest) {
			r.Commands[0].Argv = []string{"tool", strings.Repeat("x", PlatformVerifyMaxCommandBytes+1)}
		},
	}
	for name, f := range cases {
		r := cloneVerifyRequest(valid)
		f(&r)
		if err := r.Validate(); err == nil {
			t.Fatalf("%s: invalid request accepted", name)
		}
	}

	data, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "wait_seconds") {
		t.Fatalf("unset wait_seconds serialized: %s", data)
	}
	var back PlatformVerifyRequest
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !valid.Equal(back) {
		t.Fatalf("request JSON round-trip changed content: %+v != %+v", back, valid)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("round-tripped request invalid: %v", err)
	}
}

func TestPlatformVerifyRequestIdempotencyEquality(t *testing.T) {
	base := verifyTestRequestFixture(t)
	if !base.Equal(cloneVerifyRequest(base)) {
		t.Fatal("identical request content must compare equal")
	}
	cases := map[string]func(*PlatformVerifyRequest){
		"request id":   func(r *PlatformVerifyRequest) { r.RequestID = "other" },
		"binding":      func(r *PlatformVerifyRequest) { r.Binding.ProgressVersion = strings.Repeat("5", 40) },
		"target":       func(r *PlatformVerifyRequest) { r.Target.HostArch = "amd64" },
		"scope":        func(r *PlatformVerifyRequest) { r.Scope += " extended" },
		"wait":         func(r *PlatformVerifyRequest) { r.WaitSeconds = 10 },
		"command argv": func(r *PlatformVerifyRequest) { r.Commands[0].Argv[2] = "./internal/..." },
		"command name": func(r *PlatformVerifyRequest) { r.Commands[0].Name = "build-all" },
		"command order": func(r *PlatformVerifyRequest) {
			r.Commands[0], r.Commands[1] = r.Commands[1], r.Commands[0]
		},
	}
	for name, f := range cases {
		other := cloneVerifyRequest(base)
		f(&other)
		if base.Equal(other) || other.Equal(base) {
			t.Fatalf("%s: changed request compared equal", name)
		}
	}
}

func TestPlatformVerifyQueryClaimAndPoll(t *testing.T) {
	req := verifyTestRequestFixture(t)
	if err := (PlatformVerifyQuery{RequestID: req.RequestID}).Validate(); err != nil {
		t.Fatalf("valid query rejected: %v", err)
	}
	for _, id := range []string{"", "bad id", strings.Repeat("x", PlatformVerifyMaxIDRunes+1)} {
		if err := (PlatformVerifyQuery{RequestID: id}).Validate(); err == nil {
			t.Fatalf("invalid query id %q accepted", id)
		}
	}
	poll := PlatformVerifyClaimPoll{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch}
	if err := poll.Validate(); err != nil {
		t.Fatalf("valid poll rejected: %v", err)
	}
	if !req.Target.Matches(poll.HostOS, poll.HostArch) {
		t.Fatal("matching poll target did not match the request")
	}
	if poll.Target() != (PlatformTarget{HostOS: req.Target.HostOS, HostArch: req.Target.HostArch}) {
		t.Fatalf("poll target = %+v", poll.Target())
	}
	for _, bad := range []PlatformVerifyClaimPoll{
		{},
		{HostOS: "darwin"},
		{HostOS: "Darwin", HostArch: "arm64"},
		{HostOS: "darwin", HostArch: "arm64-mac"},
	} {
		if err := bad.Validate(); err == nil {
			t.Fatalf("invalid poll %+v accepted", bad)
		}
	}
	until := verifyTestTime().Add(PlatformVerifyLeaseTTL)
	claim := PlatformVerifyClaim{
		Request:    req,
		Attempt:    1,
		Lease:      "verify-lease-828-1",
		LeaseUntil: until,
	}
	if err := claim.Validate(); err != nil {
		t.Fatalf("valid claim rejected: %v", err)
	}
	for name, f := range map[string]func(*PlatformVerifyClaim){
		"attempt zero": func(c *PlatformVerifyClaim) { c.Attempt = 0 },
		"empty lease":  func(c *PlatformVerifyClaim) { c.Lease = "" },
		"bad lease":    func(c *PlatformVerifyClaim) { c.Lease = "lease with space" },
		"no expiry":    func(c *PlatformVerifyClaim) { c.LeaseUntil = time.Time{} },
		"bad request":  func(c *PlatformVerifyClaim) { c.Request.Scope = "" },
	} {
		got := claim
		f(&got)
		if err := got.Validate(); err == nil {
			t.Fatalf("%s: invalid claim accepted", name)
		}
	}
}

func TestPlatformVerifyReceiptContract(t *testing.T) {
	req := verifyTestRequestFixture(t)
	receipt := verifyTestReceipt(t, req)
	if err := receipt.Validate(); err != nil {
		t.Fatalf("valid receipt rejected: %v", err)
	}
	if err := receipt.ValidateFor(req, 1); err != nil {
		t.Fatalf("matching receipt rejected: %v", err)
	}
	if !receipt.Equal(cloneVerifyReceipt(receipt)) {
		t.Fatal("exact receipt replay must compare equal")
	}

	t.Run("receipt matching is exact and attempt-scoped", func(t *testing.T) {
		cases := map[string]func(*PlatformVerifyReceipt){
			"other request id": func(r *PlatformVerifyReceipt) { r.RequestID = "verify-other" },
			"other binding":    func(r *PlatformVerifyReceipt) { r.Binding.ProgressVersion = strings.Repeat("5", 40) },
			"other attempt":    func(r *PlatformVerifyReceipt) { r.Attempt = 2 },
			"other scope":      func(r *PlatformVerifyReceipt) { r.Scope += " extra" },
			"wrong platform":   func(r *PlatformVerifyReceipt) { r.Actual.HostOS = "linux" },
			"wrong arch":       func(r *PlatformVerifyReceipt) { r.Actual.HostArch = "amd64" },
			"other command":    func(r *PlatformVerifyReceipt) { r.Commands[0].Argv[2] = "./internal/..." },
			"renamed command":  func(r *PlatformVerifyReceipt) { r.Commands[0].Name = "renamed" },
			"reordered results": func(r *PlatformVerifyReceipt) {
				r.Commands[0], r.Commands[1] = r.Commands[1], r.Commands[0]
			},
			"missing result": func(r *PlatformVerifyReceipt) { r.Commands = r.Commands[:1] },
		}
		for name, f := range cases {
			got := cloneVerifyReceipt(receipt)
			f(&got)
			if err := got.ValidateFor(req, 1); err == nil {
				t.Fatalf("%s: mismatched receipt accepted", name)
			}
			if got.Equal(receipt) {
				t.Fatalf("%s: changed receipt compared equal", name)
			}
		}
		if err := receipt.ValidateFor(req, 2); err == nil {
			t.Fatal("receipt accepted for a non-active attempt")
		}
		if err := receipt.ValidateFor(req, 0); err == nil {
			t.Fatal("receipt accepted without an active attempt")
		}
	})

	t.Run("OS-only request accepts any actual arch", func(t *testing.T) {
		osOnly := cloneVerifyRequest(req)
		osOnly.Target.HostArch = ""
		got := cloneVerifyReceipt(receipt)
		got.Actual.HostArch = "amd64"
		if err := got.ValidateFor(osOnly, 1); err != nil {
			t.Fatalf("OS-only target rejected matching OS on another arch: %v", err)
		}
		got.Actual.HostOS = "linux"
		if err := got.ValidateFor(osOnly, 1); err == nil {
			t.Fatal("OS-only target accepted another OS")
		}
	})

	t.Run("overall outcome is derived and untested items stay explicit", func(t *testing.T) {
		base := verifyTestTime()
		if got := PlatformVerifyOutcome(nil); got != "" {
			t.Fatalf("empty outcome = %q", got)
		}
		if got := PlatformVerifyOutcome([]PlatformVerifyCommandResult{{Outcome: "mystery"}}); got != "" {
			t.Fatalf("unknown result outcome = %q", got)
		}
		passed := PlatformVerifyCommandResult{
			Name: "a", Argv: []string{"a"}, Outcome: PlatformVerifyPassed,
			StartedAt: base, EndedAt: base.Add(time.Second),
		}
		failed := PlatformVerifyCommandResult{
			Name: "b", Argv: []string{"b"}, Outcome: PlatformVerifyFailed,
			StartedAt: base, EndedAt: base.Add(2 * time.Second), Cause: "exit status 1",
		}
		untested := PlatformVerifyCommandResult{
			Name: "c", Argv: []string{"c"}, Outcome: PlatformVerifyUntested, Cause: "not started after earlier failure",
		}
		if got := PlatformVerifyOutcome([]PlatformVerifyCommandResult{passed}); got != PlatformVerifyPassed {
			t.Fatalf("all passed outcome = %q", got)
		}
		if got := PlatformVerifyOutcome([]PlatformVerifyCommandResult{passed, untested}); got != PlatformVerifyUntested {
			t.Fatalf("partial outcome = %q", got)
		}
		if got := PlatformVerifyOutcome([]PlatformVerifyCommandResult{failed, untested}); got != PlatformVerifyFailed {
			t.Fatalf("failed plus untested outcome = %q", got)
		}

		partial := cloneVerifyReceipt(receipt)
		partial.Commands[1] = PlatformVerifyCommandResult{
			Name:    partial.Commands[1].Name,
			Argv:    slices.Clone(partial.Commands[1].Argv),
			Outcome: PlatformVerifyUntested,
			Cause:   "second command was not started",
		}
		partial.Outcome = PlatformVerifyUntested
		partial.Cause = "only part of the declared scope ran"
		if err := partial.Validate(); err != nil {
			t.Fatalf("partial untested receipt rejected: %v", err)
		}
		if err := partial.ValidateFor(req, 1); err != nil {
			t.Fatalf("partial untested receipt did not match its request: %v", err)
		}
		partial.Outcome = PlatformVerifyPassed
		if err := partial.Validate(); err == nil {
			t.Fatal("receipt with an untested command must not read as passed")
		}

		allUntested := cloneVerifyReceipt(receipt)
		allUntested.StartedAt = time.Time{}
		allUntested.EndedAt = time.Time{}
		allUntested.Outcome = PlatformVerifyUntested
		allUntested.Cause = "no matching execution environment"
		for i := range allUntested.Commands {
			allUntested.Commands[i] = PlatformVerifyCommandResult{
				Name:    req.Commands[i].Name,
				Argv:    slices.Clone(req.Commands[i].Argv),
				Outcome: PlatformVerifyUntested,
				Cause:   "not run",
			}
		}
		if err := allUntested.Validate(); err != nil {
			t.Fatalf("all-untested receipt rejected: %v", err)
		}
		if err := allUntested.ValidateFor(req, 1); err != nil {
			t.Fatalf("all-untested receipt did not match: %v", err)
		}
	})

	t.Run("untested and failed results need honest execution facts", func(t *testing.T) {
		base := verifyTestTime()
		cases := map[string]func(*PlatformVerifyReceipt){
			"untested with timestamp": func(r *PlatformVerifyReceipt) {
				r.Commands[1].Outcome = PlatformVerifyUntested
				r.Commands[1].Cause = "not run"
				r.Commands[1].StartedAt = base
			},
			"untested with exit code": func(r *PlatformVerifyReceipt) {
				r.Commands[1].Outcome = PlatformVerifyUntested
				r.Commands[1].Cause = "not run"
				r.Commands[1].ExitCode = verifyIntPtr(0)
				r.Outcome = PlatformVerifyUntested
				r.Cause = "partial"
			},
			"untested without cause": func(r *PlatformVerifyReceipt) {
				r.Commands[1].Outcome = PlatformVerifyUntested
				r.Commands[1].StartedAt = time.Time{}
				r.Commands[1].EndedAt = time.Time{}
				r.Commands[1].ExitCode = nil
				r.Outcome = PlatformVerifyUntested
				r.Cause = "partial"
			},
			"executed without window": func(r *PlatformVerifyReceipt) {
				r.Commands[0].StartedAt = time.Time{}
			},
			"reversed window": func(r *PlatformVerifyReceipt) {
				r.Commands[0].StartedAt = base.Add(10 * time.Second)
				r.Commands[0].EndedAt = base
			},
			"failed without cause": func(r *PlatformVerifyReceipt) {
				r.Commands[0].Outcome = PlatformVerifyFailed
				r.Commands[0].Cause = ""
				r.Outcome = PlatformVerifyFailed
				r.Cause = "failed"
			},
			"passed with non-zero exit": func(r *PlatformVerifyReceipt) {
				r.Commands[0].ExitCode = verifyIntPtr(2)
			},
			"failed receipt without cause": func(r *PlatformVerifyReceipt) {
				r.Outcome = PlatformVerifyFailed
			},
			"all untested with overall window": func(r *PlatformVerifyReceipt) {
				r.Outcome = PlatformVerifyUntested
				r.Cause = "not run"
				for i := range r.Commands {
					r.Commands[i] = PlatformVerifyCommandResult{
						Name: r.Commands[i].Name, Argv: slices.Clone(r.Commands[i].Argv),
						Outcome: PlatformVerifyUntested, Cause: "not run",
					}
				}
			},
			"executed without overall window": func(r *PlatformVerifyReceipt) {
				r.StartedAt = time.Time{}
			},
			"too many gaps": func(r *PlatformVerifyReceipt) {
				r.Gaps = make([]string, PlatformVerifyMaxGaps+1)
				for i := range r.Gaps {
					r.Gaps[i] = "capture gap"
				}
			},
			"empty gap":       func(r *PlatformVerifyReceipt) { r.Gaps = []string{" "} },
			"bad entry":       func(r *PlatformVerifyReceipt) { r.Entry = "bad entry" },
			"bad actual arch": func(r *PlatformVerifyReceipt) { r.Actual.HostArch = "" },
		}
		for name, f := range cases {
			got := cloneVerifyReceipt(receipt)
			f(&got)
			if err := got.Validate(); err == nil {
				t.Fatalf("%s: invalid receipt accepted", name)
			}
		}
	})
}

func TestPlatformVerifyStatusContract(t *testing.T) {
	req := verifyTestRequestFixture(t)
	now := verifyTestTime()
	deadline := req.Deadline(now)
	pending := PlatformVerifyStatus{
		Request: req, State: PlatformVerifyPending, Deadline: deadline,
		Applicable: true, UpdatedAt: now,
	}
	if err := pending.Validate(); err != nil {
		t.Fatalf("pending status rejected: %v", err)
	}
	data, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"lease_until", "receipt", "untested", "wait_seconds"} {
		if strings.Contains(string(data), `"`+key+`"`) {
			t.Fatalf("pending status serialized unset %s: %s", key, data)
		}
	}
	if !strings.Contains(string(data), `"applicable":true`) {
		t.Fatalf("pending status missing applicability: %s", data)
	}

	leaseUntil := now.Add(PlatformVerifyLeaseTTL)
	claimed := pending
	claimed.State = PlatformVerifyClaimed
	claimed.Attempt = 1
	claimed.LeaseUntil = &leaseUntil
	if err := claimed.Validate(); err != nil {
		t.Fatalf("claimed status rejected: %v", err)
	}

	receipt := verifyTestReceipt(t, req)
	passed := pending
	passed.State = PlatformVerifyPassed
	passed.Attempt = 1
	passed.Receipt = &receipt
	if err := passed.Validate(); err != nil {
		t.Fatalf("passed status rejected: %v", err)
	}

	failedReceipt := cloneVerifyReceipt(receipt)
	failedReceipt.Commands[0].Outcome = PlatformVerifyFailed
	failedReceipt.Commands[0].Cause = "exit status 1"
	failedReceipt.Commands[1] = PlatformVerifyCommandResult{
		Name: failedReceipt.Commands[1].Name, Argv: slices.Clone(failedReceipt.Commands[1].Argv),
		Outcome: PlatformVerifyUntested, Cause: "not started after earlier failure",
	}
	failedReceipt.Outcome = PlatformVerifyFailed
	failedReceipt.Cause = "one command failed"
	failedStatus := pending
	failedStatus.State = PlatformVerifyFailed
	failedStatus.Attempt = 1
	failedStatus.Receipt = &failedReceipt
	failedStatus.Untested = []string{req.Commands[1].Name}
	if err := failedStatus.Validate(); err != nil {
		t.Fatalf("failed status rejected: %v", err)
	}

	untestedNoResult := pending
	untestedNoResult.State = PlatformVerifyUntested
	untestedNoResult.Reason = PlatformVerifyReasonNoMatchingRunner
	untestedNoResult.Untested = platformVerifyAllNames(req.Commands)
	if err := untestedNoResult.Validate(); err != nil {
		t.Fatalf("untested status rejected: %v", err)
	}
	data, err = json.Marshal(untestedNoResult)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"untested":["build","acceptance"]`) ||
		!strings.Contains(string(data), `"reason":"no-matching-runner"`) ||
		strings.Contains(string(data), `"receipt"`) {
		t.Fatalf("untested status wire wrong: %s", data)
	}

	partialReceipt := cloneVerifyReceipt(receipt)
	partialReceipt.Commands[1] = PlatformVerifyCommandResult{
		Name: partialReceipt.Commands[1].Name, Argv: slices.Clone(partialReceipt.Commands[1].Argv),
		Outcome: PlatformVerifyUntested, Cause: "not run",
	}
	partialReceipt.Outcome = PlatformVerifyUntested
	partialReceipt.Cause = "partial scope"
	untestedWithReceipt := pending
	untestedWithReceipt.State = PlatformVerifyUntested
	untestedWithReceipt.Attempt = 1
	untestedWithReceipt.Receipt = &partialReceipt
	untestedWithReceipt.Untested = []string{req.Commands[1].Name}
	untestedWithReceipt.Reason = PlatformVerifyReasonPartial
	if err := untestedWithReceipt.Validate(); err != nil {
		t.Fatalf("untested status with receipt rejected: %v", err)
	}

	stale := passed
	stale.Applicable = false
	stale.StaleReason = PlatformVerifyStaleCandidate
	if err := stale.Validate(); err != nil {
		t.Fatalf("stale status rejected: %v", err)
	}

	cases := map[string]func(*PlatformVerifyStatus){
		"unknown state":           func(s *PlatformVerifyStatus) { s.State = "done" },
		"zero deadline":           func(s *PlatformVerifyStatus) { s.Deadline = time.Time{} },
		"inapplicable no reason":  func(s *PlatformVerifyStatus) { s.Applicable = false },
		"applicable with reason":  func(s *PlatformVerifyStatus) { s.StaleReason = PlatformVerifyStaleClaim },
		"pending with lease":      func(s *PlatformVerifyStatus) { s.LeaseUntil = &leaseUntil },
		"pending with receipt":    func(s *PlatformVerifyStatus) { s.Receipt = &receipt },
		"claimed without attempt": func(s *PlatformVerifyStatus) { s.State = PlatformVerifyClaimed; s.LeaseUntil = &leaseUntil },
		"claimed without lease":   func(s *PlatformVerifyStatus) { s.State = PlatformVerifyClaimed; s.Attempt = 1 },
		"passed without receipt":  func(s *PlatformVerifyStatus) { s.State = PlatformVerifyPassed },
		"passed wrong receipt": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyFailed
			s.Attempt = 1
			s.Receipt = &receipt
		},
		"passed wrong attempt": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyPassed
			s.Attempt = 2
			s.Receipt = &receipt
		},
		"passed with untested": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyPassed
			s.Attempt = 1
			s.Receipt = &receipt
			s.Untested = []string{req.Commands[1].Name}
		},
		"failed missing untested": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyFailed
			s.Attempt = 1
			s.Receipt = &failedReceipt
		},
		"untested no reason": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyUntested
			s.Untested = platformVerifyAllNames(req.Commands)
		},
		"untested missing item": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyUntested
			s.Reason = PlatformVerifyReasonNoMatchingRunner
			s.Untested = []string{req.Commands[0].Name}
		},
		"untested unknown item": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyUntested
			s.Reason = PlatformVerifyReasonNoMatchingRunner
			s.Untested = []string{"ghost"}
		},
		"untested receipt wrong outcome": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyUntested
			s.Attempt = 1
			s.Receipt = &receipt
			s.Untested = platformVerifyAllNames(req.Commands)
		},
		"untested with active lease": func(s *PlatformVerifyStatus) {
			s.State = PlatformVerifyUntested
			s.Reason = PlatformVerifyReasonNoMatchingRunner
			s.Untested = platformVerifyAllNames(req.Commands)
			s.LeaseUntil = &leaseUntil
		},
	}
	for name, f := range cases {
		got := pending
		f(&got)
		if err := got.Validate(); err == nil {
			t.Fatalf("%s: invalid status accepted", name)
		}
	}

	ack := PlatformVerifyReceiptAck{Outcome: PlatformVerifyReceiptAccepted, Status: passed}
	if err := ack.Validate(); err != nil {
		t.Fatalf("accepted ack rejected: %v", err)
	}
	duplicate := PlatformVerifyReceiptAck{Outcome: PlatformVerifyReceiptDuplicate, Status: passed}
	if err := duplicate.Validate(); err != nil {
		t.Fatalf("duplicate ack rejected: %v", err)
	}
	staleAck := PlatformVerifyReceiptAck{
		Outcome: PlatformVerifyReceiptStale,
		Reason:  "receipt answers an expired verification attempt",
		Status:  stale,
	}
	if err := staleAck.Validate(); err != nil {
		t.Fatalf("stale ack rejected: %v", err)
	}
	for name, f := range map[string]func(*PlatformVerifyReceiptAck){
		"unknown outcome":    func(a *PlatformVerifyReceiptAck) { a.Outcome = "maybe" },
		"stale no reason":    func(a *PlatformVerifyReceiptAck) { a.Outcome = PlatformVerifyReceiptStale; a.Reason = "" },
		"conflict no reason": func(a *PlatformVerifyReceiptAck) { a.Outcome = PlatformVerifyReceiptConflict; a.Reason = "" },
		"bad status":         func(a *PlatformVerifyReceiptAck) { a.Status = PlatformVerifyStatus{} },
	} {
		got := ack
		f(&got)
		if err := got.Validate(); err == nil {
			t.Fatalf("%s: invalid ack accepted", name)
		}
	}
}

func ExamplePlatformVerifyBindingFor() {
	ref, _ := ProgressRef("828")
	job := Job{
		Claim:   strings.Repeat("a", 48),
		Project: Project{Name: "demo"},
		Issue:   Issue{ID: "828"},
		Digest:  strings.Repeat("d", 64),
	}
	progress := JobProgress{
		Ref: ref, Start: strings.Repeat("1", 40), Candidate: strings.Repeat("2", 40),
		Base: strings.Repeat("3", 40), Digest: job.Digest, Version: strings.Repeat("4", 40),
	}
	b, err := PlatformVerifyBindingFor(job, progress)
	fmt.Println(err, b.Head == progress.Candidate, b.OriginSession == RunSession(job.Claim))
	// Output: <nil> true true
}
