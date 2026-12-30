package server

// #1117: a delivery receipt that s.uncertain stops for human verification
// must be a visible needs_input hold (never the automatic reconciling
// projection), and its one deduplicated channel notice persists before the
// emission. True automatic first-read receipts stay automatic.

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func uncertainNoticeChannel(s *Server, pr p.Project, id string) chan p.Comment {
	ch := make(chan p.Comment, 8)
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		if it.Project == pr.Name && it.Issue.ID == id && strings.Contains(c.Text, "交付结果需要人工核对") {
			ch <- c
		}
	})
	return ch
}

func awaitUncertainNotice(t *testing.T, ch chan p.Comment) p.Comment {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(3 * time.Second):
		t.Fatal("no uncertain delivery notice")
		return p.Comment{}
	}
}

func assertUncertainItem(t *testing.T, it p.Item, stage, cause string) {
	t.Helper()
	if it.Status != "needs_input" || it.WaitKind != "" || it.WaitText != "" || it.WaitNext != nil || it.Result != nil {
		t.Fatalf("an uncertain receipt must be a human needs_input hold without automatic-wait fields: %+v", it)
	}
	if !strings.Contains(it.Detail, stage) || !strings.Contains(it.Detail, cause) {
		t.Fatalf("the human hold lost its stage/cause diagnostic: %q", it.Detail)
	}
	if strings.ContainsAny(it.Detail, "\r\n") || len([]rune(it.Detail)) > 401 {
		t.Fatalf("the human hold diagnostic is not single-line/bounded: %q", it.Detail)
	}
}

func assertUncertainNotice(t *testing.T, c p.Comment, stage, cause, issueID, noticeID string) {
	t.Helper()
	if c.RequestID != noticeID {
		t.Fatalf("notice carries the persisted stable id %q, got %+v", noticeID, c)
	}
	if !strings.Contains(c.Text, stage) || !strings.Contains(c.Text, cause) || !strings.Contains(c.Text, "#"+issueID) {
		t.Fatalf("notice lost its stage, cause or issue entry: %q", c.Text)
	}
	if strings.ContainsAny(c.Text, "\r\n") || len([]rune(c.Text)) > 401 {
		t.Fatalf("notice is not a bounded single-line diagnostic: %q", c.Text)
	}
}

func TestUncertain1117MergeNotConfirmedProjectionNoticeAndDedup(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	ch := uncertainNoticeChannel(s, pr, "opaque")
	j, r := ready(t, s)
	f.failMerge = true
	err := s.Finish(ctx, j.Claim, r)
	if err == nil || !strings.Contains(err.Error(), "merge not confirmed") {
		t.Fatalf("merge not confirmed must surface: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || d.Delivery == nil || !d.Delivery.Uncertain || d.Delivery.Pending != "merge" || d.Delivery.UncertainNotice == "" {
		t.Fatalf("uncertain merge receipt was not marked and armed: %+v", d)
	}
	notice := awaitUncertainNotice(t, ch)
	assertUncertainNotice(t, notice, "merge", "merge not confirmed", "opaque", d.Delivery.UncertainNotice)
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	assertUncertainItem(t, it, "merge", "merge not confirmed")
	// The record was already persisted before the callback saw the notice.
	persisted := readDecisionOr(t, ctx, pr, "opaque")
	if !persisted.Delivery.Uncertain || persisted.Delivery.UncertainNotice != d.Delivery.UncertainNotice {
		t.Fatalf("the notice was not persisted before emission: %+v", persisted.Delivery)
	}
	// Repeated real receipt scans of the same unconfirmed state neither
	// turn it back into an automatic wait nor notify again.
	for n := 0; n < 2; n++ {
		job, err := s.Claim(ctx)
		if err != nil || job.Claim != "" {
			t.Fatalf("scan %d: %+v %v", n, job, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case extra := <-ch:
		t.Fatalf("duplicate uncertain notice on repeated receipt scan: %+v", extra)
	default:
	}
	after := readDecisionOr(t, ctx, pr, "opaque")
	if after.Hold != "needs_input" || after.Delivery == nil || !after.Delivery.Uncertain ||
		after.Delivery.UncertainNotice != d.Delivery.UncertainNotice || after.Wait != nil {
		t.Fatalf("repeated scan changed the human hold: %+v", after)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	assertUncertainItem(t, it, "merge", "merge not confirmed")
}

type ineffectiveCloseHost struct {
	*fixture
	closes int
}

func (h *ineffectiveCloseHost) Close(context.Context, string) error {
	h.closes++
	return nil
}

func TestUncertain1117CloseReceiptUnconfirmedStaysActionableAndNotifiesOnce(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	h := &ineffectiveCloseHost{fixture: f}
	s.hosts[pr.Name] = h
	ctx := t.Context()
	ch := uncertainNoticeChannel(s, pr, "opaque")
	j, r := ready(t, s)
	err := s.Finish(ctx, j.Claim, r)
	if err == nil || !strings.Contains(err.Error(), "issue closure not confirmed") {
		t.Fatalf("unconfirmed close receipt must surface: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || d.Delivery == nil || !d.Delivery.Uncertain || d.Delivery.Pending != "close" || d.Delivery.UncertainNotice == "" {
		t.Fatalf("unconfirmed close receipt was not marked and armed: %+v", d)
	}
	notice := awaitUncertainNotice(t, ch)
	assertUncertainNotice(t, notice, "close", "issue closure not confirmed", "opaque", d.Delivery.UncertainNotice)
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	assertUncertainItem(t, it, "close", "issue closure not confirmed")
	if h.closes != 1 {
		t.Fatalf("the close was issued once, never replayed: %d", h.closes)
	}
	// Every receipt scan re-reads the still-open issue and reaches the same
	// human stop; the stable identifier suppresses a second notice.
	for n := 0; n < 2; n++ {
		job, err := s.Claim(ctx)
		if job.Claim != "" || err == nil || !strings.Contains(err.Error(), "still open") {
			t.Fatalf("scan %d: %+v %v", n, job, err)
		}
	}
	if h.closes != 1 {
		t.Fatalf("a repeated receipt scan must never issue a second close: %d", h.closes)
	}
	time.Sleep(100 * time.Millisecond)
	select {
	case extra := <-ch:
		t.Fatalf("duplicate uncertain notice on repeated close receipt scan: %+v", extra)
	default:
	}
	after := readDecisionOr(t, ctx, pr, "opaque")
	if after.Hold != "needs_input" || after.Delivery == nil || !after.Delivery.Uncertain ||
		after.Delivery.UncertainNotice != d.Delivery.UncertainNotice || after.Wait != nil {
		t.Fatalf("repeated scan changed the close human hold: %+v", after)
	}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	assertUncertainItem(t, it, "close", "close receipt unconfirmed")
}

type wrongHeadPublishHost struct {
	*fixture
	head string
}

func (h *wrongHeadPublishHost) Publish(context.Context, p.Issue, string, string, string, string) (p.PR, error) {
	return p.PR{ID: "pr", Branch: "clickvibe/opaque", Head: h.head, Base: seed.base}, nil
}

func TestUncertain1117UnexpectedPublishedCandidateProjectsAsHuman(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	s.hosts[pr.Name] = &wrongHeadPublishHost{fixture: f, head: seed.base}
	ctx := t.Context()
	ch := uncertainNoticeChannel(s, pr, "opaque")
	j, r := ready(t, s)
	err := s.Finish(ctx, j.Claim, r)
	if err == nil || !strings.Contains(err.Error(), "unexpected published candidate") {
		t.Fatalf("unexpected published candidate must surface: %v", err)
	}
	d := readDecisionOr(t, ctx, pr, "opaque")
	if d.Hold != "needs_input" || d.Delivery == nil || !d.Delivery.Uncertain || d.Delivery.Pending != "publish" || d.Delivery.UncertainNotice == "" {
		t.Fatalf("unexpected published candidate was not marked and armed: %+v", d)
	}
	notice := awaitUncertainNotice(t, ch)
	assertUncertainNotice(t, notice, "publish", "unexpected published candidate", "opaque", d.Delivery.UncertainNotice)
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	assertUncertainItem(t, it, "publish", "unexpected published candidate")
}

func TestUncertain1117UncertainHoldsProjectAsHumanForEveryStage(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	for _, stage := range []string{"publish", "review", "merge", "close"} {
		t.Run(stage, func(t *testing.T) {
			d := decision{Hold: "needs_input", Detail: stage + ": receipt unconfirmed: Authorization: Bearer top-secret",
				Delivery: &delivery{Issue: "opaque", Pending: stage, PR: p.PR{ID: "pr", Head: seed.head, Branch: "clickvibe/opaque", Base: seed.base}}}
			it := s.item(pr.Name, f.issues[0], d)
			if it.Status != "needs_input" || it.WaitKind != "" || it.WaitText != "" || it.WaitNext != nil {
				t.Fatalf("legacy uncertain %s hold still projects as an automatic wait: %+v", stage, it)
			}
			if !strings.Contains(it.Detail, stage) || strings.Contains(it.Detail, "top-secret") || strings.ContainsAny(it.Detail, "\r\n") {
				t.Fatalf("legacy uncertain %s diagnostic is not safe: %q", stage, it.Detail)
			}
		})
	}
}

func TestUncertain1117AutomaticPendingReceiptsStayAutomatic(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	now := s.now()
	future := now.Add(time.Hour)
	cases := []struct {
		name  string
		d     decision
		stage string
	}{
		{name: "publish first read", stage: "publish", d: decision{Hold: "needs_input", Detail: "Checking PR publication",
			Delivery: &delivery{Issue: "opaque", Pending: "publish"}}},
		{name: "merge first read", stage: "merge", d: decision{Hold: "needs_input", Detail: "Checking merge",
			Delivery: &delivery{Issue: "opaque", Pending: "merge"}}},
		{name: "legacy unconfirmed detail", stage: "close", d: decision{Hold: "needs_input", Detail: "unconfirmed",
			Delivery: &delivery{Issue: "opaque", Pending: "close"}}},
		{name: "armed wait", stage: "merge", d: decision{Hold: "needs_input", Detail: "merge: old diagnostic",
			Wait:     &extWait{Kind: "merge", Count: 1, First: now, Next: future},
			Delivery: &delivery{Issue: "opaque", Pending: "merge"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			it := s.item(pr.Name, f.issues[0], tc.d)
			if it.Status != "blocked" || it.WaitKind != tc.stage || it.WaitText == "" || !strings.Contains(it.WaitText, "无需人工介入") {
				t.Fatalf("a true automatic pending receipt lost its automatic projection: %+v", it)
			}
		})
	}
	if !reconcilingDelivery(&decision{Hold: "needs_input", Detail: "Checking merge", Delivery: &delivery{Issue: "opaque", Pending: "merge"}}, f.issues[0]) {
		t.Fatal("a fresh automatic pending receipt must keep reconcilingDelivery")
	}
	if reconcilingDelivery(&decision{Hold: "needs_input", Detail: "merge: merge not confirmed", Delivery: &delivery{Issue: "opaque", Pending: "merge"}}, f.issues[0]) {
		t.Fatal("an uncertain human hold must not stay in reconcilingDelivery")
	}
}

func TestUncertain1117LegacyEvidenceCompatibility(t *testing.T) {
	t.Parallel()
	t.Run("legacy automatic window stays automatic", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		d := decision{Hold: "needs_input", Detail: "Checking merge",
			Delivery: &delivery{Issue: "opaque", Pending: "merge", PR: p.PR{ID: "pr", Head: seed.head, Branch: "clickvibe/opaque", Base: seed.base}}}
		it := s.item(pr.Name, f.issues[0], d)
		if it.Status != "blocked" || it.WaitKind != "merge" || !strings.Contains(it.WaitText, "无需人工介入") {
			t.Fatalf("a legacy automatic pending receipt must stay automatic: %+v", it)
		}
		if deliveryRequiresHuman(&d) {
			t.Fatal("legacy fresh-window evidence must not be classified as a human uncertain hold")
		}
	})
	t.Run("legacy automatic scan stays automatic without a notice", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
		ctx := t.Context()
		d := decision{Hold: "needs_input", Detail: "Checking merge",
			Delivery: &delivery{Issue: "opaque", Pending: "merge", PR: f.pr,
				Review: p.Review{Decision: "approve", Digest: digest(f.issues[0]), Head: seed.head, Base: seed.base, Message: "ok"}}}
		if err := d.save(ctx, pr, "opaque"); err != nil {
			t.Fatal(err)
		}
		ch := uncertainNoticeChannel(s, pr, "opaque")
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatalf("automatic receipt reconciliation: %+v %v", job, err)
		}
		time.Sleep(100 * time.Millisecond)
		select {
		case extra := <-ch:
			t.Fatalf("an automatic pending receipt must not emit a human notice: %+v", extra)
		default:
		}
		cur := readDecisionOr(t, ctx, pr, "opaque")
		if cur.Hold != "needs_input" || cur.Delivery == nil || cur.Delivery.Uncertain || cur.Delivery.UncertainNotice != "" || cur.Wait != nil {
			t.Fatalf("automatic receipt must not be marked uncertain: %+v", cur)
		}
		it, err := s.Item(ctx, pr.Name, "opaque")
		if err != nil {
			t.Fatal(err)
		}
		if it.Status != "blocked" || it.WaitKind != "merge" || !strings.Contains(it.WaitText, "无需人工介入") {
			t.Fatalf("automatic receipt lost its automatic projection after scan: %+v", it)
		}
	})
	t.Run("legacy gate rest refusal keeps prior path", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		d := decision{Hold: "needs_input", Detail: "checks: gate read refused",
			Delivery: &delivery{Issue: "opaque", Pending: "gate", PR: p.PR{ID: "pr", Head: seed.head, Branch: "clickvibe/opaque", Base: seed.base}}}
		if deliveryRequiresHuman(&d) {
			t.Fatal("a legacy gate rest refusal must not be classified as an uncertain receipt")
		}
		if !reconcilingDelivery(&d, f.issues[0]) {
			t.Fatal("a legacy gate rest refusal keeps its prior reconciliation projection")
		}
		it := s.item(pr.Name, f.issues[0], d)
		if it.Status != "blocked" || it.WaitKind != "gate" || it.WaitText == "" {
			t.Fatalf("a legacy gate rest refusal lost its prior automatic projection: %+v", it)
		}
	})
	t.Run("legacy pre-merge breakpoint stays resumable without notice", func(t *testing.T) {
		s, f, pr, _ := setup(t, true)
		// The resume completes merge and close, so its completion-notice
		// clear must settle before cleanup removes the repository.
		t.Cleanup(func() { drainReworkNotices761(t, s) })
		ctx := t.Context()
		j := breakpoint(t, s, f, pr)
		before := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if !strings.HasPrefix(before.Detail, "merge: ") || !before.Delivery.PreMerge {
			t.Fatalf("the breakpoint did not carry its legacy merge detail: %+v", before)
		}
		if deliveryRequiresHuman(&before) {
			t.Fatal("a legacy pre-merge breakpoint must not be classified as uncertain")
		}
		ch := uncertainNoticeChannel(s, pr, j.Issue.ID)
		for n := 0; n < 2; n++ {
			if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
				t.Fatalf("breakpoint scan %d: %+v %v", n, job, err)
			}
		}
		time.Sleep(100 * time.Millisecond)
		select {
		case extra := <-ch:
			t.Fatalf("a pre-merge breakpoint emitted a stray uncertain notice: %+v", extra)
		default:
		}
		after := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if after.Hold != "needs_input" || after.Wait != nil || after.Delivery == nil ||
			!after.Delivery.PreMerge || after.Delivery.Uncertain || after.Delivery.UncertainNotice != "" || after.Detail != before.Detail {
			t.Fatalf("a breakpoint scan changed its resumable pause: %+v", after)
		}
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err != nil {
			t.Fatal(err)
		}
		if f.merges != 1 || f.closes != 1 {
			t.Fatalf("the breakpoint resume still completes the merge: %+v", f)
		}
	})
	t.Run("legacy uncertain hold becomes actionable and notifies once", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
		ctx := t.Context()
		d := decision{Hold: "needs_input", Detail: "merge: merge not confirmed",
			Delivery: &delivery{Issue: "opaque", Pending: "merge", PR: f.pr,
				Review: p.Review{Decision: "approve", Digest: digest(f.issues[0]), Head: seed.head, Base: seed.base, Message: "ok"}}}
		if err := d.save(ctx, pr, "opaque"); err != nil {
			t.Fatal(err)
		}
		// Before any scan, the persisted legacy evidence already projects
		// the hold as human and actionable, not as an automatic wait.
		it, err := s.Item(ctx, pr.Name, "opaque")
		if err != nil {
			t.Fatal(err)
		}
		if it.Status != "needs_input" || it.WaitKind != "" {
			t.Fatalf("legacy uncertain hold must already be actionable: %+v", it)
		}
		ch := uncertainNoticeChannel(s, pr, "opaque")
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatalf("reconciliation scan: %+v %v", job, err)
		}
		notice := awaitUncertainNotice(t, ch)
		cur := readDecisionOr(t, ctx, pr, "opaque")
		if cur.Hold != "needs_input" || cur.Delivery == nil || !cur.Delivery.Uncertain || cur.Delivery.UncertainNotice == "" {
			t.Fatalf("legacy uncertain hold was not migrated and armed: %+v", cur)
		}
		assertUncertainNotice(t, notice, "merge", "merge not confirmed", "opaque", cur.Delivery.UncertainNotice)
		// A repeated scan of the normalized legacy record keeps the marker
		// and never re-notifies.
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatalf("duplicate scan: %+v %v", job, err)
		}
		time.Sleep(100 * time.Millisecond)
		select {
		case extra := <-ch:
			t.Fatalf("legacy uncertain scan re-notified: %+v", extra)
		default:
		}
		after := readDecisionOr(t, ctx, pr, "opaque")
		if after.Hold != "needs_input" || after.Delivery == nil || !after.Delivery.Uncertain ||
			after.Delivery.UncertainNotice != cur.Delivery.UncertainNotice {
			t.Fatalf("legacy uncertain hold changed on duplicate scan: %+v", after)
		}
		it, err = s.Item(ctx, pr.Name, "opaque")
		if err != nil {
			t.Fatal(err)
		}
		if it.Status != "needs_input" || it.WaitKind != "" {
			t.Fatalf("legacy uncertain hold stopped being actionable: %+v", it)
		}
	})
}

func TestUncertain1117NotificationFailureKeepsDecisionAndSafeDiagnostic(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	cause := errors.New("merge not confirmed: Authorization: Bearer top-secret-1117\nsecond line " +
		strings.Repeat("x", 700) + " unique-tail-cause-1117")
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Issue: "opaque", Pending: "merge", PR: p.PR{ID: "pr", Head: seed.head, Branch: "clickvibe/opaque", Base: seed.base}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	got := make(chan p.Comment, 4)
	s.OnIssueMessage(func(it p.Item, c p.Comment) {
		if it.Project == pr.Name && it.Issue.ID == "opaque" && strings.Contains(c.Text, "交付结果需要人工核对") {
			got <- c
			panic("channel delivery failed")
		}
	})
	err := s.uncertain(pr, f.issues[0], &d, cause)
	if !strings.Contains(err.Error(), "merge not confirmed") {
		t.Fatalf("uncertain must still report the real unconfirmed cause: %v", err)
	}
	if strings.Contains(err.Error(), "top-secret-1117") || strings.ContainsAny(err.Error(), "\r\n") || len([]rune(err.Error())) > 401 {
		t.Fatalf("the returned diagnostic is not safe/single-line/bounded: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "unique-tail-cause-1117") {
		t.Fatalf("the returned diagnostic lost the real trailing cause: %q", err.Error())
	}
	saved := readDecisionOr(t, ctx, pr, "opaque")
	if saved.Hold != "needs_input" || saved.Wait != nil || saved.Delivery == nil || !saved.Delivery.Uncertain || saved.Delivery.UncertainNotice == "" {
		t.Fatalf("notification failure broke the persisted human hold: %+v", saved)
	}
	if strings.Contains(saved.Detail, "top-secret-1117") || strings.ContainsAny(saved.Detail, "\r\n") || len([]rune(saved.Detail)) > 401 {
		t.Fatalf("the persisted diagnostic is not safe/single-line/bounded: %q", saved.Detail)
	}
	if !strings.Contains(saved.Detail, "unique-tail-cause-1117") {
		t.Fatalf("the persisted diagnostic lost the real trailing cause: %q", saved.Detail)
	}
	notice := awaitUncertainNotice(t, got)
	es, lerr := s.LogsQuery(ctx, p.LogQuery{Project: pr.Name, Issue: "opaque", Kind: deliveryKind})
	if lerr != nil {
		t.Fatal(lerr)
	}
	auditTail := false
	for _, e := range es {
		if strings.Contains(e.Text, "unique-tail-cause-1117") {
			auditTail = true
		}
		if strings.Contains(e.Text, "top-secret-1117") || strings.ContainsAny(e.Text, "\r\n") {
			t.Fatalf("the audit record is not safe/single-line: %q", e.Text)
		}
	}
	if !auditTail {
		t.Fatalf("the audit record lost the real trailing cause: %+v", es)
	}
	if strings.Contains(notice.Text, "top-secret-1117") || !strings.Contains(notice.Text, "[redacted]") ||
		strings.ContainsAny(notice.Text, "\r\n") || len([]rune(notice.Text)) > 401 {
		t.Fatalf("the notice diagnostic is not redacted/single-line/bounded: %q", notice.Text)
	}
	if !strings.Contains(notice.Text, "merge") || !strings.Contains(notice.Text, "#opaque") {
		t.Fatalf("the notice lost its stage or issue entry: %q", notice.Text)
	}
	if !strings.Contains(notice.Text, "unique-tail-cause-1117") {
		t.Fatalf("the notice lost the real trailing cause: %q", notice.Text)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	assertUncertainItem(t, it, "merge", "merge not confirmed")
	if strings.Contains(it.Detail, "top-secret-1117") {
		t.Fatalf("the projected hold leaked a credential: %q", it.Detail)
	}
	if !strings.Contains(it.Detail, "unique-tail-cause-1117") {
		t.Fatalf("the projected hold lost the real trailing cause: %q", it.Detail)
	}
}

func TestUncertain1117RecoverableUIResumeActionFromModelItem(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	// The resume converges the delivery and emits a completion notice whose
	// asynchronous clear writes storage after Act returns; settle it before
	// cleanup removes the repository (same fixture contract as #761/#870).
	t.Cleanup(func() { drainReworkNotices761(t, s) })
	ctx := t.Context()
	f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque"}
	d := decision{Hold: "needs_input", Detail: "Checking merge",
		Delivery: &delivery{Issue: "opaque", Policy: policy(pr), Pending: "merge", PR: f.pr,
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0]), Head: seed.head, Base: seed.base, Message: "ok"}}}
	if err := d.save(ctx, pr, "opaque"); err != nil {
		t.Fatal(err)
	}
	if err := s.uncertain(pr, f.issues[0], &d, errors.New("merge not confirmed")); err == nil {
		t.Fatal("uncertain must report the cause")
	}
	web := entryConsole(t, s)
	_, view := entryGet(t, web, "/api/issues/discussion?project=demo&issue=opaque")
	if view.Item == nil || view.Item.Status != "needs_input" || view.Item.WaitKind != "" ||
		!strings.Contains(view.Item.Detail, "merge not confirmed") {
		t.Fatalf("the discussion item is not the actionable human hold the todo model consumes: %+v", view.Item)
	}
	// The remote change is now visible: the same human resume action
	// reconciles read-only and converges the delivery without a second write.
	f.mu.Lock()
	f.pr.Merged = true
	f.mu.Unlock()
	res := actionEntry(t, web, map[string]any{
		"project": "demo", "issue": "opaque", "action": "resume",
		"expected_status": "needs_input", "expected_wait_id": "", "head": view.Item.PR.Head,
		"request_id": "web-resume-1117",
	})
	if res.Code != http.StatusOK {
		t.Fatalf("the resume action for the uncertain hold must succeed: HTTP %d %s", res.Code, res.Body)
	}
	after := readDecisionOr(t, ctx, pr, "opaque")
	if after.Hold != "closed" || after.Delivery == nil || after.Delivery.Pending != "" || after.Wait != nil || f.merges != 0 {
		t.Fatalf("resume must reconcile the landed receipt read-only and converge: %+v merges=%d", after, f.merges)
	}
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatalf("the closed delivery must not be handed to a new Team: %+v %v", job, err)
	}
}

func TestUncertain1117TransientScanReadFailuresPreserveHumanHold(t *testing.T) {
	t.Parallel()
	type readFail struct {
		name       string
		stage      string
		merged     bool
		getFailAt  int
		failLookup bool
		reconcile  bool
		review     bool
	}
	cases := []readFail{
		{name: "claim receipt Get transient", stage: "merge", getFailAt: 1},
		{name: "recover Lookup transient", stage: "merge", failLookup: true},
		{name: "recover ReconcileMerge transient", stage: "merge", reconcile: true},
		{name: "recover ReviewRecorded transient", stage: "review", review: true},
		{name: "recover close Get transient", stage: "close", merged: true, getFailAt: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			f.pr = p.PR{ID: "pr", Head: seed.head, Base: seed.base, Branch: "clickvibe/opaque", Merged: tc.merged}
			ch := uncertainNoticeChannel(s, pr, "opaque")
			d := decision{Hold: "needs_input",
				Delivery: &delivery{Issue: "opaque", Pending: tc.stage, PR: f.pr,
					Review: p.Review{Decision: "approve", Digest: digest(f.issues[0]), Head: seed.head, Base: seed.base, Message: "ok"}}}
			cause := tc.stage + " not confirmed: Authorization: Bearer top-secret-scan\nsecond line"
			if err := s.uncertain(pr, f.issues[0], &d, errors.New(cause)); err == nil {
				t.Fatal("uncertain must report its cause")
			}
			initial := awaitUncertainNotice(t, ch)
			seeded := readDecisionOr(t, ctx, pr, "opaque")
			if seeded.Delivery == nil || !seeded.Delivery.Uncertain || seeded.Delivery.UncertainNotice == "" {
				t.Fatalf("the seeded uncertain hold is not marked/armed: %+v", seeded)
			}
			_ = initial
			beforeDetail := seeded.Detail
			h := &uncertain1117ReadFailHost{fixture: f, getFailAt: tc.getFailAt,
				failLookup: tc.failLookup, reconcile: tc.reconcile, review: tc.review}
			s.hosts[pr.Name] = h
			if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
				t.Fatalf("transient scan must keep the hold and hand out no job: %+v %v", job, err)
			}
			after := readDecisionOr(t, ctx, pr, "opaque")
			if after.Hold != "needs_input" || after.Wait != nil || after.Delivery == nil ||
				!after.Delivery.Uncertain || after.Delivery.UncertainNotice != seeded.Delivery.UncertainNotice {
				t.Fatalf("transient scan changed the human hold or armed a wait: %+v wait=%+v", after, after.Wait)
			}
			if after.Detail != beforeDetail {
				t.Fatalf("transient scan overwrote the human diagnostic: %q != %q", after.Detail, beforeDetail)
			}
			if strings.Contains(after.Detail, "top-secret-scan") || strings.ContainsAny(after.Detail, "\r\n") || len([]rune(after.Detail)) > 401 {
				t.Fatalf("the preserved diagnostic is unsafe/unbounded: %q", after.Detail)
			}
			time.Sleep(100 * time.Millisecond)
			select {
			case extra := <-ch:
				t.Fatalf("transient scan re-notified: %+v", extra)
			default:
			}
			h.getFailAt, h.failLookup, h.reconcile, h.review = 0, false, false, false
			it, err := s.Item(ctx, pr.Name, "opaque")
			if err != nil {
				t.Fatal(err)
			}
			assertUncertainItem(t, it, tc.stage, tc.stage+" not confirmed")
		})
	}
}

type uncertain1117ReadFailHost struct {
	*fixture
	getFailAt  int
	gets       int
	failLookup bool
	reconcile  bool
	review     bool
}

func (h *uncertain1117ReadFailHost) Get(ctx context.Context, id string) (p.Issue, error) {
	h.gets++
	if h.getFailAt > 0 && h.gets == h.getFailAt {
		return p.Issue{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return h.fixture.Get(ctx, id)
}

func (h *uncertain1117ReadFailHost) Lookup(ctx context.Context, id, branch string) (p.PR, error) {
	if h.failLookup {
		return p.PR{}, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return h.fixture.Lookup(ctx, id, branch)
}

func (h *uncertain1117ReadFailHost) ReconcileMerge(ctx context.Context, id string, pr p.PR) (p.PR, error) {
	if h.reconcile {
		return p.PR{}, waitErr("gh: HTTP 429: rate limit exceeded")
	}
	return h.fixture.Lookup(ctx, id, pr.Branch)
}

func (h *uncertain1117ReadFailHost) ReviewRecorded(context.Context, p.PR, p.Review) (bool, error) {
	if h.review {
		return false, waitErr("gh: HTTP 503: Service Unavailable")
	}
	return false, nil
}

func TestUncertain1117PersistenceFailureKeepsSafeBoundedError(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	d := decision{Hold: "needs_input",
		Delivery: &delivery{Issue: "opaque", Pending: "merge",
			PR:     p.PR{ID: "pr", Head: seed.head, Branch: "clickvibe/opaque", Base: seed.base},
			Review: p.Review{Decision: "approve", Digest: digest(f.issues[0]), Head: seed.head, Base: seed.base, Message: "ok"}}}
	cause := errors.New("merge not confirmed: Authorization: Bearer top-secret-save\nsecond line " + strings.Repeat("x", 700))
	badPr := pr
	badPr.Path = filepath.Join(t.TempDir(), "missing")
	err := s.uncertain(badPr, f.issues[0], &d, cause)
	if err == nil || !strings.Contains(err.Error(), "merge not confirmed") || !strings.Contains(err.Error(), "保存记录失败") {
		t.Fatalf("persistence failure must surface both facts: %v", err)
	}
	if strings.Contains(err.Error(), "top-secret-save") || strings.ContainsAny(err.Error(), "\r\n") || len([]rune(err.Error())) > 401 {
		t.Fatalf("persistence failure returned an unsafe/unbounded error: %q", err.Error())
	}
	// The in-memory record still carries safe bounded evidence even though
	// persistence failed and no notice may be emitted on that failure.
	if strings.Contains(d.Detail, "top-secret-save") || strings.ContainsAny(d.Detail, "\r\n") || len([]rune(d.Detail)) > 401 {
		t.Fatalf("in-memory diagnostic is unsafe/unbounded: %q", d.Detail)
	}
	if saved, _ := readDecision(ctx, pr, "opaque"); saved.Delivery != nil || saved.Hold == "needs_input" {
		t.Fatalf("the failed persistence must not have written a decision: %+v", saved)
	}
}
