package server

// The git fetch base step of the ready-delivery chain, carrying the exact
// production stderr of issue #678: an Ubuntu git/libcurl-gnutls transient
// TLS disconnect arms the persisted backoff and re-drives on its own — no
// needs_input hold, no human to-do — while a GnuTLS line carrying a
// permanent TLS certificate refusal stops the finish immediately, with no
// wait armed and the claim still re-drivable in the same breath.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fetchBaseHost fails the configured number of Base reads, everything else
// passing through the plain fixture.
type fetchBaseHost struct {
	*fixture
	errs []error
}

func (h *fetchBaseHost) Base(context.Context) (string, error) {
	if len(h.errs) > 0 {
		e := h.errs[0]
		h.errs = h.errs[1:]
		return "", e
	}
	return h.fixture.Base(context.Background())
}

const gnuTLSDisconnect =
	"merge: github fetch base: fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The TLS connection was non-properly terminated."

func TestFetchBaseGnuTLSDisconnectWaitsAndReDrives(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &fetchBaseHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	h.errs = []error{waitErr(gnuTLSDisconnect)}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || d.Wait.Kind != "remote" || d.Wait.Count != 1 {
		t.Fatalf("the GnuTLS disconnect armed the automatic backoff: %+v", d)
	}
	if d.Hold == "needs_input" {
		t.Fatalf("a transient disconnect must not stop as needs_input: %+v", d)
	}
	if !strings.Contains(d.Wait.Reason, "non-properly terminated") {
		t.Fatalf("the wait names the real cause: %q", d.Wait.Reason)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil || it.Status != "blocked" {
		t.Fatalf("the wait is an automatic one, not a human to-do: status=%q detail=%q %v", it.Status, it.Detail, err)
	}
	// The jitter clears: the due pass hands the issue back to the runner,
	// and the re-driven finish — same candidate, healthy base — completes
	// the delivery without any human action.
	h.errs = nil
	advanceClock(t, s, waitBackoff(1, "remote")+time.Minute)
	job, err := s.Claim(ctx)
	if err != nil || job.Claim == "" || job.Issue.ID != j.Issue.ID {
		t.Fatalf("the due pass re-drives the same issue: %+v %v", job, err)
	}
	if err := s.Finish(ctx, job.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.closes != 1 {
		t.Fatalf("the delivery completed on its own after the disconnect cleared: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil {
		t.Fatalf("a completed delivery clears the wait: %+v", d)
	}
}

func TestFetchBaseGnuTLSCertRefusalStopsImmediately(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &fetchBaseHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	j, r := ready(t, s)
	h.errs = []error{
		errors.New("merge: github fetch base: fatal: unable to access 'https://github.com/ai-daming/clickvibe.git/': GnuTLS, handshake failed: The certificate is not trusted."),
	}
	err := s.Finish(ctx, j.Claim, r)
	if err == nil {
		t.Fatal("the certificate refusal must stop the finish")
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil {
		t.Fatalf("a permanent TLS configuration failure never arms a retry: %+v", d.Wait)
	}
	if d.Hold == "needs_input" {
		t.Fatalf("a plain refusal surfaces as its error, not as a needs_input hold: %+v", d)
	}
	// The claim was not released into a backoff: the same candidate re-drives
	// immediately once the host's TLS configuration is fixed.
	h.errs = nil
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("the immediate re-drive after the refusal cleared: %v", err)
	}
	if f.closes != 1 {
		t.Fatalf("the delivery completed without a wait: %+v", f)
	}
}
