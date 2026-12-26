package protocol

import (
	"context"
	"testing"
)

type hostOnlyFake struct{ fakeHost }

type temporaryIgnoreFake struct {
	fakeHost
}

func (temporaryIgnoreFake) CreateWithTemporaryIgnore(context.Context, string, string, string) (Issue, error) {
	return Issue{}, nil
}

func (temporaryIgnoreFake) RemoveTemporaryIgnore(context.Context, string, string) (Issue, error) {
	return Issue{}, nil
}

// TestTemporaryIgnoreLabelMatchesClaimExclusion pins the label to the exact
// value server claim admission excludes, so both ends cannot drift apart.
func TestTemporaryIgnoreLabelMatchesClaimExclusion(t *testing.T) {
	if TemporaryIgnoreLabel != "clickvibe:ignore" {
		t.Fatalf("TemporaryIgnoreLabel = %q, want %q", TemporaryIgnoreLabel, "clickvibe:ignore")
	}
}

// TestTemporaryIgnoreIsOptionalCapability checks that a plain Host does not
// satisfy TemporaryIgnoreHost, and that the capability probe returns the
// narrowed interface only when the two methods are present.
func TestTemporaryIgnoreIsOptionalCapability(t *testing.T) {
	var _ Host = hostOnlyFake{} // Host surface unchanged
	if _, ok := TemporaryIgnore(hostOnlyFake{}); ok {
		t.Fatal("Host-only host must not satisfy TemporaryIgnoreHost")
	}
	capable := temporaryIgnoreFake{}
	got, ok := TemporaryIgnore(capable)
	if !ok {
		t.Fatal("TemporaryIgnoreHost host not detected")
	}
	if got != Host(capable) {
		t.Fatal("TemporaryIgnore must return the same host value")
	}
}

type temporaryIgnoreProofFake struct {
	fakeHost
}

func (temporaryIgnoreProofFake) CreateWithTemporaryIgnoreProof(context.Context, string, string, string) (Issue, string, error) {
	return Issue{}, "", nil
}

func (temporaryIgnoreProofFake) RemoveTemporaryIgnoreWithProof(context.Context, string, string, string) (Issue, error) {
	return Issue{}, nil
}

// TestTemporaryIgnoreProofIsOptionalCapability checks that a Host and a
// TemporaryIgnoreHost-only host do not satisfy TemporaryIgnoreProofHost,
// and that the capability probe returns the narrowed interface only when
// the two proof methods are present.
func TestTemporaryIgnoreProofIsOptionalCapability(t *testing.T) {
	if _, ok := TemporaryIgnoreProof(hostOnlyFake{}); ok {
		t.Fatal("Host-only host must not satisfy TemporaryIgnoreProofHost")
	}
	if _, ok := TemporaryIgnoreProof(temporaryIgnoreFake{}); ok {
		t.Fatal("TemporaryIgnoreHost-only host must not satisfy TemporaryIgnoreProofHost")
	}
	capable := temporaryIgnoreProofFake{}
	got, ok := TemporaryIgnoreProof(capable)
	if !ok {
		t.Fatal("TemporaryIgnoreProofHost host not detected")
	}
	if got != Host(capable) {
		t.Fatal("TemporaryIgnoreProof must return the same host value")
	}
}

// fakeHost is the minimal Host stand-in shared by the fakes above. It only
// asserts that the embedded Host contract stays satisfiable by a small
// type; methods are intentionally empty.
type fakeHost struct{}

func (fakeHost) Comments(context.Context, string) ([]Comment, error) { return nil, nil }
func (fakeHost) Comment(context.Context, string, Comment) error      { return nil }
func (fakeHost) List(context.Context) ([]Issue, error)               { return nil, nil }
func (fakeHost) Get(context.Context, string) (Issue, error)          { return Issue{}, nil }
func (fakeHost) Create(context.Context, string, string, string) (Issue, error) {
	return Issue{}, nil
}
func (fakeHost) FindCreate(context.Context, string) (Issue, bool, error) {
	return Issue{}, false, nil
}
func (fakeHost) Base(context.Context) (string, error)               { return "", nil }
func (fakeHost) Lookup(context.Context, string, string) (PR, error) { return PR{}, nil }
func (fakeHost) Publish(context.Context, Issue, string, string, string, string) (PR, error) {
	return PR{}, nil
}
func (fakeHost) RecordReview(context.Context, PR, Review) error { return nil }
func (fakeHost) Merge(context.Context, PR) error                { return nil }
func (fakeHost) Close(context.Context, string) error            { return nil }
