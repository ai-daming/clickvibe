package protocol

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Contract tests for the #689 development-progress skeleton: ref naming,
// internal commit metadata round-trip, optional Job field compatibility,
// bundle part exclusivity and expected-old-value semantics.

func TestProgressRefNaming(t *testing.T) {
	ref, err := ProgressRef("689")
	if err != nil || ref != "refs/clickvibe/progress/689" {
		t.Fatalf("ProgressRef(689) = %q, %v", ref, err)
	}
	// Uppercase, spaces and punctuation collapse into the allowed set
	// without ever leaving the namespace.
	ref, err = ProgressRef("Fix (team,server): Progress!")
	if err != nil || !strings.HasPrefix(ref, ProgressRefNamespace) {
		t.Fatalf("ProgressRef summary = %q, %v", ref, err)
	}
	if strings.ContainsAny(ref[len(ProgressRefNamespace):], " ():!") {
		t.Fatalf("ref summary keeps forbidden runes: %q", ref)
	}
	if _, err := ProgressRef("  "); err == nil {
		t.Fatal("empty summary must be rejected, not silently shared")
	}
	// Every ref lives only in the progress namespace: never a task branch
	// or the bundle ref.
	for _, id := range []string{"1", "689", "abc-def_1.2"} {
		r, err := ProgressRef(id)
		if err != nil {
			t.Fatalf("ProgressRef(%q): %v", id, err)
		}
		if !strings.HasPrefix(r, ProgressRefNamespace) || strings.Contains(r, "refs/heads/") || strings.Contains(r, "bundle") {
			t.Fatalf("ref %q escapes the progress namespace", r)
		}
	}
}

func TestProgressCommitMessageRoundTrip(t *testing.T) {
	meta := ProgressCommitMeta{
		Candidate: "1111111111111111111111111111111111111111",
		Base:      "2222222222222222222222222222222222222222",
		Target:    "3333333333333333333333333333333333333333",
		Digest:    "deadbeef",
		Sources:   []string{"worker:impl", "worker:review"},
	}
	msg := ProgressCommitMessage(meta)
	got, ok := ParseProgressCommitMessage(msg)
	if !ok {
		t.Fatalf("round-trip rejected own message:\n%s", msg)
	}
	if got.Candidate != meta.Candidate || got.Base != meta.Base || got.Target != meta.Target ||
		got.Digest != meta.Digest || len(got.Sources) != len(meta.Sources) ||
		!slices.Equal(got.Sources, meta.Sources) {
		t.Fatalf("round-trip mismatch: %+v != %+v", got, meta)
	}
	// A source containing a newline must never inject header lines.
	meta.Sources = []string{"bad\nClickVibe-Progress-Candidate: 9999999999999999999999999999999999999999"}
	msg = ProgressCommitMessage(meta)
	if got, ok := ParseProgressCommitMessage(msg); !ok || got.Candidate != meta.Candidate {
		t.Fatalf("newline source altered metadata: ok=%v %+v", ok, got)
	}
}

func TestParseProgressCommitMessageRejects(t *testing.T) {
	cases := map[string]string{
		"real commit":         "fix(team): keep candidate",
		"wrong type":          "other-progress v1\n\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\nClickVibe-Progress-Digest: d\n",
		"missing digest":      "clickvibe-progress v1\n\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\n",
		"candidate is base":   "clickvibe-progress v1\n\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 1111111111111111111111111111111111111111\nClickVibe-Progress-Digest: d\n",
		"trailer text":        "clickvibe-progress v1\n\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\nClickVibe-Progress-Digest: d\nfree text\n",
		"unknown header":      "clickvibe-progress v1\n\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\nClickVibe-Progress-Digest: d\nClickVibe-Progress-Junk: x\n",
		"bad revision":        "clickvibe-progress v1\n\nClickVibe-Progress-Candidate: zzzz\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\nClickVibe-Progress-Digest: d\n",
		"missing blank line":  "clickvibe-progress v1\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\nClickVibe-Progress-Digest: d\n",
		"empty source header": "clickvibe-progress v1\n\nClickVibe-Progress-Candidate: 1111111111111111111111111111111111111111\nClickVibe-Progress-Base: 2222222222222222222222222222222222222222\nClickVibe-Progress-Digest: d\nClickVibe-Progress-Source: \n",
	}
	for name, msg := range cases {
		if _, ok := ParseProgressCommitMessage(msg); ok {
			t.Fatalf("%s: message must not parse as progress metadata", name)
		}
	}
}

func TestJobProgressValid(t *testing.T) {
	base := JobProgress{
		Ref:       "refs/clickvibe/progress/689",
		Candidate: "1111111111111111111111111111111111111111",
		Base:      "2222222222222222222222222222222222222222",
		Digest:    "deadbeef",
		Version:   "3333333333333333333333333333333333333333",
	}
	if err := base.Valid(); err != nil {
		t.Fatalf("valid block rejected: %v", err)
	}
	if err := JobProgress(base).Valid(); err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(*JobProgress)) JobProgress {
		j := base
		f(&j)
		return j
	}
	if err := mutate(func(j *JobProgress) { j.Ref = "refs/heads/clickvibe/689" }).Valid(); err == nil {
		t.Fatal("task-branch ref must be rejected")
	}
	if err := mutate(func(j *JobProgress) { j.Candidate = "" }).Valid(); err == nil {
		t.Fatal("empty candidate must be rejected")
	}
	if err := mutate(func(j *JobProgress) { j.Version = "nope" }).Valid(); err == nil {
		t.Fatal("bad version OID must be rejected")
	}
	if err := mutate(func(j *JobProgress) { j.Expect = "zzz" }).Valid(); err == nil {
		t.Fatal("bad expect OID must be rejected")
	}
	if err := mutate(func(j *JobProgress) { j.Digest = "" }).Valid(); err == nil {
		t.Fatal("missing digest must be rejected")
	}
	if err := mutate(func(j *JobProgress) { j.Base = j.Candidate }).Valid(); err == nil {
		t.Fatal("candidate equal to base must be rejected")
	}
	// Expect "" means the ref did not exist yet: absent is a legal value.
	if err := mutate(func(j *JobProgress) { j.Expect = "" }).Valid(); err != nil {
		t.Fatalf("absent expect must be accepted: %v", err)
	}
	// 64-hex (SHA-256) revisions pass the shared OID check.
	sha256 := strings.Repeat("a", 64)
	if err := mutate(func(j *JobProgress) { j.Candidate = sha256 }).Valid(); err != nil {
		t.Fatalf("sha256 candidate rejected: %v", err)
	}
}

func TestJobProgressOptionalAndCompatible(t *testing.T) {
	// An old payload without the field decodes cleanly.
	var j Job
	if err := json.Unmarshal([]byte(`{"claim":"c1","branch":"clickvibe/x"}`), &j); err != nil {
		t.Fatal(err)
	}
	if j.Progress != nil {
		t.Fatal("absent progress must stay nil")
	}
	// The optional field is omitted when unset, so older Runners never see it.
	out, err := json.Marshal(Job{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "progress") {
		t.Fatalf("unset progress leaked into JSON: %s", out)
	}
	// A set field round-trips.
	j.Progress = &JobProgress{Ref: "refs/clickvibe/progress/689", Candidate: "1111111111111111111111111111111111111111",
		Base: "2222222222222222222222222222222222222222", Digest: "d",
		Version: "3333333333333333333333333333333333333333", Expect: "4444444444444444444444444444444444444444"}
	if err := j.Progress.Valid(); err != nil {
		t.Fatalf("job progress invalid: %v", err)
	}
	b, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	var back Job
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Progress == nil || back.Progress.Ref != j.Progress.Ref || back.Progress.Candidate != j.Progress.Candidate ||
		back.Progress.Base != j.Progress.Base || back.Progress.Digest != j.Progress.Digest ||
		back.Progress.Version != j.Progress.Version || back.Progress.Expect != j.Progress.Expect ||
		!slices.Equal(back.Progress.Sources, j.Progress.Sources) {
		t.Fatalf("progress round-trip mismatch: %+v", back.Progress)
	}
}

func TestProgressUploadContract(t *testing.T) {
	// The multipart part names on the shared bundle endpoint are
	// mutually exclusive: a progress write never reuses the formal
	// result part, and both parts are distinct from any other field.
	if ExecBundleProgressPart == "" || ExecBundleProgressPart == "result" {
		t.Fatalf("progress part name %q collides or is empty", ExecBundleProgressPart)
	}
	var up ProgressUpload
	body := `{"progress":{"ref":"refs/clickvibe/progress/689","candidate":"1111111111111111111111111111111111111111","base":"2222222222222222222222222222222222222222","digest":"d","version":"3333333333333333333333333333333333333333","expect":"4444444444444444444444444444444444444444"}}`
	if err := json.Unmarshal([]byte(body), &up); err != nil {
		t.Fatal(err)
	}
	if err := up.Progress.Valid(); err != nil {
		t.Fatalf("upload progress invalid: %v", err)
	}
}

func TestProgressCommitConstants(t *testing.T) {
	if len(EmptyTreeOID) != 40 || !GitOID(EmptyTreeOID) {
		t.Fatalf("empty tree OID %q is not a valid OID", EmptyTreeOID)
	}
	if !strings.HasPrefix(ProgressRefNamespace, "refs/") {
		t.Fatal("progress namespace must live under refs/")
	}
	if ProgressMessageType == "" || ProgressMessageVersion == "" {
		t.Fatal("message type and version must be set")
	}
}

// errSaver is a minimal ProgressSaver implementation sketch used to pin
// the seam's error contract.
type errSaver struct{ err error }

func (s errSaver) SaveProgress(_ context.Context, _ string, _ ProgressCommitMeta, _ string) error {
	return s.err
}

func (s errSaver) LoadProgress(_ context.Context, _ string) (ProgressCommitMeta, string, error) {
	return ProgressCommitMeta{}, "", s.err
}

func TestProgressSaverErrorContract(t *testing.T) {
	// Absent progress is a normal state, distinct from a write race.
	if ErrProgressAbsent.Error() == "" {
		t.Fatal("absent sentinel must be usable")
	}
	if errors.Is(ErrProgressExpectMismatch, ErrProgressAbsent) {
		t.Fatal("mismatch and absent must stay distinguishable")
	}
	var _ ProgressSaver = errSaver{}
}
