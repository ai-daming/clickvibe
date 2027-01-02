package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func boardTopicFloat(v float64) *float64 { return &v }

func boardTopicFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	dir := filepath.Join(root, "board")
	files, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name()] = string(data)
	}
	return out
}

func boardTopicPins(t *testing.T, root string) map[string]boardPinRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "board_pins.json"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]boardPinRecord{}
	}
	if err != nil {
		t.Fatal(err)
	}
	var pins map[string]boardPinRecord
	if err := json.Unmarshal(data, &pins); err != nil {
		t.Fatal(err)
	}
	return pins
}

func renewBoardLease(t *testing.T, e boardEnv, key string) {
	t.Helper()
	unlockLease := e.s.lockLeaseWrite(key)
	defer unlockLease()
	l, ok := e.s.leaseSnapshot(key)
	if !ok {
		t.Fatalf("claim %q is not active", key)
	}
	if err := e.s.renewLease(&l, runnerIdentity{}); err != nil {
		t.Fatalf("renew claim at boundary: %v", err)
	}
}

func TestBoardTopicLifecycleClockSortingQuotesAndReads(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 123456789, time.UTC)
	e.s.now = func() time.Time { return now }
	jd := claimFor(t, e, "demo")
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(
		p.MemberSnapshot{ID: "api", Role: "worker", State: "running"},
	))

	older := boardPost(t, e, jd.Claim, "api", "worker", "older", "older agent post")
	topic, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "what should we explore next?"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.ValidBoardPostID(topic.ID) || topic.Role != "human" || topic.Agent != "human" || topic.Project != "demo" || topic.Issue != "" || topic.Op != "post" {
		t.Fatalf("unexpected human topic identity: %+v", topic)
	}
	expectedExpiry := now.Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	if !topic.Pinned || topic.PinnedAt != now.Format(time.RFC3339Nano) || topic.PinExpiresAt != expectedExpiry || topic.Time != now.Format(time.RFC3339Nano) {
		t.Fatalf("default topic pin metadata mismatch: %+v (want expiry %s)", topic, expectedExpiry)
	}
	if topic.AuthorDisplay != "human" {
		t.Fatalf("human display author = %q", topic.AuthorDisplay)
	}

	newer := boardPost(t, e, jd.Claim, "api", "worker", "newer", "newer agent post")

	// Active pin: default read and Web Posts put the human topic first, with
	// its expiry visible, even though newer agent posts exist.
	def := boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	if len(def) != 3 || def[0].ID != topic.ID || !def[0].Pinned || def[0].PinExpiresAt != expectedExpiry || def[1].ID != newer.ID || def[2].ID != older.ID {
		t.Fatalf("active default order mismatch: %+v", def)
	}
	web, err := e.s.Posts(t.Context(), "")
	if err != nil || len(web) != 3 || web[0].ID != topic.ID || !web[0].Pinned || web[0].PinExpiresAt != expectedExpiry || web[0].Role != "human" {
		t.Fatalf("active web posts mismatch: %+v %v", web, err)
	}
	pinnedOnly := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true})
	if len(pinnedOnly) != 1 || pinnedOnly[0].ID != topic.ID || pinnedOnly[0].PinExpiresAt != expectedExpiry {
		t.Fatalf("active pinned filter mismatch: %+v", pinnedOnly)
	}
	newest := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Sort: p.BoardSortNewest, Limit: 2})
	if len(newest) != 2 || newest[0].ID != newer.ID || newest[1].ID != topic.ID {
		t.Fatalf("newest sort must not boost pins: %+v", newest)
	}

	// An Agent can quote the human topic; previews identify it as human.
	cited := boardPost(t, e, jd.Claim, "api", "worker", "cite", "great question", topic.ID)
	if len(cited.QuotePreviews) != 1 || cited.QuotePreviews[0].ID != topic.ID || cited.QuotePreviews[0].AuthorDisplay != "human" || cited.QuotePreviews[0].Role != "human" {
		t.Fatalf("human quote preview mismatch: %+v", cited.QuotePreviews)
	}

	// Exact read by id returns the full human post and archives a board_reads fact.
	readsBefore := len(archivedBoardReads(t, e.root))
	exact := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{ID: topic.ID})
	if len(exact) != 1 || exact[0].ID != topic.ID || exact[0].Text != "what should we explore next?" || exact[0].QuoteCount != 1 || !exact[0].Pinned || exact[0].PinExpiresAt != expectedExpiry || exact[0].NextBefore != "" {
		t.Fatalf("exact topic read mismatch: %+v", exact)
	}
	reads := archivedBoardReads(t, e.root)
	if len(reads) != readsBefore+1 || reads[len(reads)-1].Filter == nil || reads[len(reads)-1].Filter.ID != topic.ID || len(reads[len(reads)-1].PostIDs) != 1 || reads[len(reads)-1].PostIDs[0] != topic.ID {
		t.Fatalf("exact human topic read archive mismatch: %+v", reads[len(reads)-1])
	}
	readsBeforeExpiry := len(boardReadQuery(t, e.s, p.BoardReadFilter{Post: topic.ID}))

	// One nanosecond before expiry the pin is still active.
	expiry, err := time.Parse(time.RFC3339Nano, expectedExpiry)
	if err != nil {
		t.Fatal(err)
	}
	now = expiry.Add(-time.Nanosecond)
	renewBoardLease(t, e, jd.Claim)
	if got := boardRead(t, e, jd.Claim, "api", "worker", "", nil); len(got) != 4 || got[0].ID != topic.ID || !got[0].Pinned {
		t.Fatalf("one tick before expiry must stay pinned: %+v", got)
	}

	// At the exact expiry instant the pin no longer applies: no pinned boost,
	// no pinned filter hit, and no pin_expires_at in the response.
	now = expiry
	renewBoardLease(t, e, jd.Claim)
	expired := boardRead(t, e, jd.Claim, "api", "worker", "", nil)
	if len(expired) != 4 || expired[0].ID != cited.ID {
		t.Fatalf("expired topic must leave the default pinned-first slot: %+v", expired)
	}
	var expiredTopic, expiredCited *p.Post
	for i := range expired {
		switch expired[i].ID {
		case topic.ID:
			expiredTopic = &expired[i]
		case cited.ID:
			expiredCited = &expired[i]
		}
	}
	if expiredTopic == nil || expiredTopic.Pinned || expiredTopic.PinnedAt != "" || expiredTopic.PinExpiresAt != "" || expiredTopic.Text != topic.Text {
		t.Fatalf("expired topic must stay archived and unpinned: %+v", expiredTopic)
	}
	if expiredCited == nil || len(expiredCited.Quotes) != 1 || expiredCited.Quotes[0] != topic.ID || len(expiredCited.QuotePreviews) != 1 || expiredCited.QuotePreviews[0].AuthorDisplay != "human" {
		t.Fatalf("references to expired topic must stay intact: %+v", expiredCited)
	}
	if got := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true}); len(got) != 0 {
		t.Fatalf("pinned filter must drop expired topic: %+v", got)
	}
	quoted := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{Sort: p.BoardSortQuoted, Limit: 2})
	if len(quoted) != 2 || quoted[0].ID != topic.ID || quoted[0].QuoteCount != 1 || quoted[0].Pinned || quoted[0].PinExpiresAt != "" {
		t.Fatalf("quoted sort for expired topic mismatch: %+v", quoted)
	}
	exactAfter := boardRead(t, e, jd.Claim, "api", "worker", "", &p.BoardFilter{ID: topic.ID})
	if len(exactAfter) != 1 || exactAfter[0].ID != topic.ID || exactAfter[0].Text != topic.Text || exactAfter[0].Pinned || exactAfter[0].PinExpiresAt != "" || exactAfter[0].QuoteCount != 1 {
		t.Fatalf("exact read after expiry mismatch: %+v", exactAfter)
	}
	if after := len(boardReadQuery(t, e.s, p.BoardReadFilter{Post: topic.ID})); after <= readsBeforeExpiry {
		t.Fatalf("expired topic reads must keep recording board_reads: before=%d after=%d", readsBeforeExpiry, after)
	}

	webExpired, err := e.s.Posts(t.Context(), "")
	if err != nil || len(webExpired) != 4 || webExpired[0].ID != cited.ID {
		t.Fatalf("expired web order mismatch: %+v %v", webExpired, err)
	}
	for _, wp := range webExpired {
		if wp.ID == topic.ID && (wp.Pinned || wp.PinnedAt != "" || wp.PinExpiresAt != "") {
			t.Fatalf("expired web post still reports pin: %+v", wp)
		}
	}

	// Restart keeps the expired post archived but unpinned.
	sRestart, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	sRestart.now = func() time.Time { return now }
	restarted, err := sRestart.Posts(t.Context(), "")
	if err != nil || len(restarted) != 4 || restarted[0].ID != cited.ID {
		t.Fatalf("restart expired ordering mismatch: %+v %v", restarted, err)
	}
}

func TestBoardTopicValidationHostedVisibilityAndPinRules(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }
	jd := claimFor(t, e, "demo")
	observeTeamSnapshot(t, e, jd.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))

	agentPost := boardPost(t, e, jd.Claim, "api", "worker", "agent1", "agent post")
	permanent, err := e.s.PinPost(t.Context(), agentPost.ID, true)
	if err != nil || !permanent.Pinned || permanent.PinnedAt == "" || permanent.PinExpiresAt != "" {
		t.Fatalf("seed permanent pin failed: %+v %v", permanent, err)
	}
	boardBefore := boardTopicFiles(t, e.root)
	pinsBefore := boardTopicPins(t, e.root)

	// Agent spoofing role human remains refused on the execution board path.
	for _, req := range []p.BoardRequest{
		{Op: "post", Agent: "api", Role: "human", ID: "spoof", Text: "pretend human"},
		{Op: "post", Agent: "human", Role: "human", ID: "spoof", Text: "pretend human"},
		{Op: "read", Agent: "api", Role: "human"},
	} {
		if _, err := e.s.Board(t.Context(), jd.Claim, req); err == nil || !strings.Contains(err.Error(), "unknown board member") {
			t.Fatalf("agent human spoof must be refused: %+v got %v", req, err)
		}
	}

	// Input and project validation: rejected requests write nothing.
	bad := []struct {
		name string
		req  p.BoardTopicRequest
		want error
	}{
		{"blank project", p.BoardTopicRequest{Project: "  ", Text: "hello"}, os.ErrInvalid},
		{"missing project", p.BoardTopicRequest{Project: "missing", Text: "hello"}, os.ErrNotExist},
		{"blank text", p.BoardTopicRequest{Project: "demo", Text: " \t\n "}, os.ErrInvalid},
		{"too long", p.BoardTopicRequest{Project: "demo", Text: strings.Repeat("x", boardTopicMaxText+1)}, os.ErrInvalid},
		{"zero ttl", p.BoardTopicRequest{Project: "demo", Text: "hello", TTLHours: boardTopicFloat(0)}, os.ErrInvalid},
		{"negative ttl", p.BoardTopicRequest{Project: "demo", Text: "hello", TTLHours: boardTopicFloat(-1)}, os.ErrInvalid},
		{"ttl above max", p.BoardTopicRequest{Project: "demo", Text: "hello", TTLHours: boardTopicFloat(48.0001)}, os.ErrInvalid},
		{"ttl below single unit", p.BoardTopicRequest{Project: "demo", Text: "hello", TTLHours: boardTopicFloat(1e-20)}, os.ErrInvalid},
		{"ttl nan", p.BoardTopicRequest{Project: "demo", Text: "hello", TTLHours: boardTopicFloat(math.NaN())}, os.ErrInvalid},
		{"ttl inf", p.BoardTopicRequest{Project: "demo", Text: "hello", TTLHours: boardTopicFloat(math.Inf(1))}, os.ErrInvalid},
	}
	for _, tc := range bad {
		if _, err := e.s.CreateBoardTopic(t.Context(), tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, boardBefore) {
		t.Fatalf("invalid topic requests changed board archive: %d vs %d files", len(got), len(boardBefore))
	}
	if got := boardTopicPins(t, e.root); len(got) != len(pinsBefore) || got[agentPost.ID] != pinsBefore[agentPost.ID] {
		t.Fatalf("invalid topic requests changed pins: %+v vs %+v", got, pinsBefore)
	}

	// 48 hours is accepted exactly; a short TTL expires at its own boundary.
	maxTopic, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "max ttl", TTLHours: boardTopicFloat(48)})
	if err != nil || !maxTopic.Pinned || maxTopic.PinExpiresAt != now.Add(48*time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("48h topic failed: %+v %v", maxTopic, err)
	}
	shortTopic, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "short ttl", TTLHours: boardTopicFloat(1)})
	if err != nil || !shortTopic.Pinned || shortTopic.PinExpiresAt != now.Add(time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("1h topic failed: %+v %v", shortTopic, err)
	}

	// An active human topic cannot be renewed or promoted to permanent, but can
	// be unpinned early; after that it still cannot be pinned again.
	if _, err := e.s.PinPost(t.Context(), maxTopic.ID, true); !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "human") {
		t.Fatalf("re-pin human topic must be refused: %v", err)
	}
	pinsAfterRefusal := boardTopicPins(t, e.root)
	if pinsAfterRefusal[maxTopic.ID].ExpiresAt != maxTopic.PinExpiresAt || pinsAfterRefusal[maxTopic.ID].PinnedAt != maxTopic.PinnedAt {
		t.Fatalf("refused re-pin changed pin record: %+v", pinsAfterRefusal[maxTopic.ID])
	}
	unpinned, err := e.s.PinPost(t.Context(), maxTopic.ID, false)
	if err != nil || unpinned.Pinned || unpinned.PinnedAt != "" || unpinned.PinExpiresAt != "" {
		t.Fatalf("early cancel failed: %+v %v", unpinned, err)
	}
	pinsAfterCancel := boardTopicPins(t, e.root)
	if _, exists := pinsAfterCancel[maxTopic.ID]; exists {
		t.Fatalf("early cancel left pin record: %+v", pinsAfterCancel[maxTopic.ID])
	}
	if _, err := e.s.PinPost(t.Context(), maxTopic.ID, true); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("re-pin after early cancel must fail: %v", err)
	}
	if pins := boardTopicPins(t, e.root); pins[maxTopic.ID].ExpiresAt != "" {
		t.Fatalf("failed re-pin created a pin: %+v", pins[maxTopic.ID])
	}
	if again, err := e.s.PinPost(t.Context(), maxTopic.ID, false); err != nil || again.Pinned {
		t.Fatalf("idempotent cancel failed: %+v %v", again, err)
	}

	// Advancing to the short topic's exact expiry unpins it; a later pin/down
	// attempt cannot promote it and unpin cleans the stale expired record.
	now = now.Add(time.Hour)
	stalePins := boardTopicPins(t, e.root)
	if _, exists := stalePins[shortTopic.ID]; !exists {
		t.Fatal("expiry must not need a background cleanup to leave the pin applied")
	}
	web, err := e.s.Posts(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, wp := range web {
		if wp.ID == shortTopic.ID && (wp.Pinned || wp.PinExpiresAt != "") {
			t.Fatalf("expired short topic still pinned in web view: %+v", wp)
		}
	}
	if _, err := e.s.PinPost(t.Context(), shortTopic.ID, true); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expired human topic cannot be re-pinned: %v", err)
	}
	if cleaned, err := e.s.PinPost(t.Context(), shortTopic.ID, false); err != nil || cleaned.Pinned {
		t.Fatalf("unpin expired human topic failed: %+v %v", cleaned, err)
	}
	if _, exists := boardTopicPins(t, e.root)[shortTopic.ID]; exists {
		t.Fatal("unpinning expired human topic must clear its stale pin record")
	}

	// Existing permanent pin state stays untouched by human topic operations.
	finalPins := boardTopicPins(t, e.root)
	if finalPins[agentPost.ID].PinnedAt != pinsBefore[agentPost.ID].PinnedAt || finalPins[agentPost.ID].ExpiresAt != "" {
		t.Fatalf("permanent pin changed: %+v vs %+v", finalPins[agentPost.ID], pinsBefore[agentPost.ID])
	}
	repinned, err := e.s.PinPost(t.Context(), agentPost.ID, true)
	if err != nil || !repinned.Pinned || repinned.PinnedAt != pinsBefore[agentPost.ID].PinnedAt || repinned.PinExpiresAt != "" {
		t.Fatalf("permanent pin idempotency changed: %+v %v", repinned, err)
	}

	// Project visibility: a human topic of a hosted project remains visible,
	// while removing that project hides its topic and rejects new topics for it.
	betaTopic, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "beta", Text: "beta human topic"})
	if err != nil {
		t.Fatal(err)
	}
	if betaTopic.Project != "beta" {
		t.Fatalf("beta topic project = %q", betaTopic.Project)
	}
	sOnlyDemo, err := New(e.root, []p.Project{e.demo}, map[string]p.Host{"demo": e.fd}, true)
	if err != nil {
		t.Fatal(err)
	}
	sOnlyDemo.now = func() time.Time { return now }
	visible, err := sOnlyDemo.Posts(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, wp := range visible {
		if wp.Project == "beta" || wp.ID == betaTopic.ID {
			t.Fatalf("unhosted beta human topic leaked: %+v", wp)
		}
	}
	if _, err := sOnlyDemo.PinPost(t.Context(), betaTopic.ID, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unhosted topic pin must match missing: %v", err)
	}
	if _, err := sOnlyDemo.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "beta", Text: "should fail"}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unhosted project topic must be refused: %v", err)
	}
}

func TestBoardTopicWriteFailuresRollbackAndRedact(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }
	j := claimFor(t, e, "demo")
	existing := boardPost(t, e, j.Claim, "api", "worker", "existing", "keep this post")
	if _, err := e.s.PinPost(t.Context(), existing.ID, true); err != nil {
		t.Fatal(err)
	}
	boardBefore := boardTopicFiles(t, e.root)
	pinsBefore := boardTopicPins(t, e.root)
	pinsBytes, err := os.ReadFile(filepath.Join(e.root, "board_pins.json"))
	if err != nil {
		t.Fatal(err)
	}
	boardDir := filepath.Join(e.root, "board")

	// The pin record is persisted first, so an archive write failure after it
	// must roll the pins back to their previous state and leave no post.
	if err := os.Chmod(boardDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(boardDir, 0o700) })
	_, err = e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "board write fails"})
	if err == nil || !strings.Contains(err.Error(), "persist board topic") {
		t.Fatalf("board write failure not surfaced: %v", err)
	}
	if strings.Contains(err.Error(), e.root) {
		t.Fatalf("board write error leaked managed path: %v", err)
	}
	if err := os.Chmod(boardDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, boardBefore) {
		t.Fatal("board write failure changed archive")
	}
	if got := boardTopicPins(t, e.root); len(got) != len(pinsBefore) || got[existing.ID] != pinsBefore[existing.ID] {
		t.Fatalf("board write failure changed pins: %+v", got)
	}
	if gotBytes, err := os.ReadFile(filepath.Join(e.root, "board_pins.json")); err != nil || !bytes.Equal(gotBytes, pinsBytes) {
		t.Fatalf("board write failure did not restore pins bytes: %s (%v)", gotBytes, err)
	}

	// A pin write failure happens before any archive record exists, so the
	// board archive and the previous pins file stay byte-identical.
	if err := os.Chmod(e.root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.root, 0o700) })
	_, err = e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "pin write fails"})
	if err == nil || !strings.Contains(err.Error(), "persist board pins") {
		t.Fatalf("pin write failure not surfaced: %v", err)
	}
	if strings.Contains(err.Error(), e.root) {
		t.Fatalf("pin write error leaked managed path: %v", err)
	}
	if err := os.Chmod(e.root, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, boardBefore) {
		t.Fatalf("pin write failure left board record behind: %d vs %d files", len(got), len(boardBefore))
	}
	afterPinsBytes, err := os.ReadFile(filepath.Join(e.root, "board_pins.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterPinsBytes, pinsBytes) {
		t.Fatalf("pin write failure changed existing pins file: %s vs %s", afterPinsBytes, pinsBytes)
	}
	posts, err := e.s.Posts(t.Context(), "")
	if err != nil || len(posts) != 1 || posts[0].ID != existing.ID || posts[0].Text != "keep this post" || !posts[0].Pinned {
		t.Fatalf("existing data damaged after failures: %+v %v", posts, err)
	}

	// A corrupt pins file fails before writing the board record.
	if err := os.WriteFile(filepath.Join(e.root, "board_pins.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "bad pins"}); err == nil || !strings.Contains(err.Error(), "parse board pins") {
		t.Fatalf("corrupt pins must fail clearly: %v", err)
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, boardBefore) {
		t.Fatal("corrupt pins request changed archive")
	}
}

func TestBoardTopicWriteFailureWithoutPriorPinsFileRestoresAbsence(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }
	claimFor(t, e, "demo")
	boardBefore := boardTopicFiles(t, e.root)
	pinsPath := filepath.Join(e.root, "board_pins.json")
	if _, err := os.Stat(pinsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture unexpectedly has pins file: %v", err)
	}
	boardDir := filepath.Join(e.root, "board")
	if err := os.MkdirAll(boardDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(boardDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(boardDir, 0o700) })
	_, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "no pins was here"})
	if err == nil || !strings.Contains(err.Error(), "persist board topic") {
		t.Fatalf("board write failure not surfaced: %v", err)
	}
	if err := os.Chmod(boardDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, boardBefore) {
		t.Fatal("failed topic creation changed archive")
	}
	if _, err := os.Stat(pinsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed topic creation left a pins file behind: %v", err)
	}
	posts, err := e.s.Posts(t.Context(), "")
	if err != nil || len(posts) != 0 {
		t.Fatalf("failed topic creation left visible post: %+v %v", posts, err)
	}
}

func TestBoardTopicResidualPinWithoutArchiveIsInvisible(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }
	j := claimFor(t, e, "demo")
	existing := boardPost(t, e, j.Claim, "api", "worker", "existing", "existing agent post")
	if _, err := e.s.PinPost(t.Context(), existing.ID, true); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash between the pin write and the archive publish (or a
	// failed rollback): the pin names an ID that never got an archive record.
	ghostID := hash("human-topic", "ghost-without-archive")
	pins := boardTopicPins(t, e.root)
	pins[ghostID] = boardPinRecord{
		PinnedAt:  now.Format(time.RFC3339Nano),
		ExpiresAt: now.Add(24 * time.Hour).Format(time.RFC3339Nano),
	}
	if err := e.s.atomicWrite(e.s.boardPinsPath(), pins); err != nil {
		t.Fatal(err)
	}
	web, err := e.s.Posts(t.Context(), "")
	if err != nil || len(web) != 1 || web[0].ID != existing.ID || !web[0].Pinned || web[0].PinExpiresAt != "" {
		t.Fatalf("residual pin became visible: %+v %v", web, err)
	}
	if pinned := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true}); len(pinned) != 1 || pinned[0].ID != existing.ID {
		t.Fatalf("residual pin appeared in pinned filter: %+v", pinned)
	}
	if byID, err := e.s.Board(t.Context(), j.Claim, p.BoardRequest{Op: "read", Agent: "api", Role: "worker", Filter: &p.BoardFilter{ID: ghostID}}); err == nil || len(byID) != 0 {
		t.Fatalf("residual pin exposed an archive record: %+v %v", byID, err)
	}
}

func TestBoardTopicHasNoSchedulingSideEffects(t *testing.T) {
	t.Parallel()
	pr, f := boardRepo(t, "demo", "t1", "t2")
	root := t.TempDir()
	s, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	issuesBefore, err := f.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	post, err := s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "coffee break topic"})
	if err != nil || post.Role != "human" || !post.Pinned {
		t.Fatalf("topic create failed: %+v %v", post, err)
	}
	issuesAfter, err := f.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(issuesAfter) != len(issuesBefore) {
		t.Fatalf("topic create changed issues: %+v", issuesAfter)
	}
	if !reflect.DeepEqual(issuesAfter, issuesBefore) {
		t.Fatalf("topic create changed issues: %+v -> %+v", issuesBefore, issuesAfter)
	}
	s.leases.Lock()
	active := len(s.active)
	s.leases.Unlock()
	if active != 0 || f.merges != 0 || f.records != 0 || f.closes != 0 || len(f.comments) != 0 || f.gets.Load() != 0 {
		t.Fatalf("topic create touched team/ticket state: active=%d merges=%d records=%d closes=%d comments=%d gets=%d",
			active, f.merges, f.records, f.closes, len(f.comments), f.gets.Load())
	}
	for _, dir := range []string{"events", "leases", "requests"} {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("topic create wrote %s state: %v", dir, entries)
		}
	}
}

func TestBoardTopicHTTPAuthContractAndRollback(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }
	j := claimFor(t, e, "demo")
	agentPost := boardPost(t, e, j.Claim, "api", "worker", "agent1", "agent permanent pin")

	e.s.EnableConsoleLogin()
	desk, err := connector.New(e.s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	h := e.s.Handler("runner-secret", "admin", "pw", desk)
	doReq := func(method, path, body, ct, secFetch string, auth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if secFetch != "" {
			req.Header.Set("Sec-Fetch-Site", secFetch)
		}
		if auth {
			req.SetBasicAuth("admin", "pw")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	validBody := `{"project":"demo","text":"open human topic"}`
	if w := doReq("POST", "/api/posts/topic", validBody, "application/json", "same-origin", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated topic status: %d (%s)", w.Code, w.Body.String())
	}
	bearerReq := httptest.NewRequest("POST", "/api/posts/topic", bytes.NewBufferString(validBody))
	bearerReq.Header.Set("Content-Type", "application/json")
	bearerReq.Header.Set("Authorization", "Bearer runner-secret")
	bw := httptest.NewRecorder()
	h.ServeHTTP(bw, bearerReq)
	if bw.Code != http.StatusUnauthorized {
		t.Fatalf("runner bearer topic status: %d (%s)", bw.Code, bw.Body.String())
	}
	if w := doReq("POST", "/api/posts/topic", validBody, "application/json", "cross-site", true); w.Code != http.StatusForbidden {
		t.Fatalf("cross-site topic status: %d (%s)", w.Code, w.Body.String())
	}
	if w := doReq("POST", "/api/posts/topic", "project=demo", "application/x-www-form-urlencoded", "same-origin", true); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-json topic status: %d (%s)", w.Code, w.Body.String())
	}
	if w := doReq("GET", "/api/posts/topic", "", "", "same-origin", true); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET topic status: %d allow=%q", w.Code, w.Header().Get("Allow"))
	}

	before := boardTopicFiles(t, e.root)
	badBodies := []string{
		`{`,
		`{"project":"demo","text":"x"} trailing`,
		`{"project":"demo","text":"x","extra":1}`,
		`{"project":"","text":"x"}`,
		`{"project":"demo","text":"   "}`,
		`{"project":"demo","text":"x","ttl_hours":0}`,
		`{"project":"demo","text":"x","ttl_hours":-1}`,
		`{"project":"demo","text":"x","ttl_hours":48.0001}`,
		`{"project":"demo","text":"x","ttl_hours":"24"}`,
		`{"project":"demo","text":"x","ttl_hours":null}`,
		fmt.Sprintf(`{"project":"demo","text":%q}`, strings.Repeat("x", boardTopicMaxText+1)),
	}
	for _, body := range badBodies {
		w := doReq("POST", "/api/posts/topic", body, "application/json", "same-origin", true)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"error"`) {
			t.Fatalf("expected 400 error for %s, got %d (%s)", body, w.Code, w.Body.String())
		}
	}
	if w := doReq("POST", "/api/posts/topic", `{"project":"missing","text":"x"}`, "application/json", "same-origin", true); w.Code != http.StatusNotFound {
		t.Fatalf("missing project status: %d (%s)", w.Code, w.Body.String())
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, before) {
		t.Fatal("rejected HTTP topic requests changed archive")
	}

	// Valid default 24h creation returns the Post directly, not {post:...}.
	w := doReq("POST", "/api/posts/topic", validBody, "application/json", "same-origin", true)
	if w.Code != http.StatusOK {
		t.Fatalf("valid topic status: %d (%s)", w.Code, w.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, wrapped := raw["post"]; wrapped {
		t.Fatalf("topic response must be a direct Post, got wrapper: %s", w.Body.String())
	}
	var created p.Post
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	expectedExpiry := now.Add(24 * time.Hour).Format(time.RFC3339Nano)
	if created.ID == "" || created.Project != "demo" || created.Role != "human" || created.Text != "open human topic" || !created.Pinned || created.PinExpiresAt != expectedExpiry || created.AuthorDisplay != "human" {
		t.Fatalf("created topic response mismatch: %+v", created)
	}
	if !strings.Contains(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("topic content type: %q", w.Header().Get("Content-Type"))
	}

	// Explicit 48h boundary is accepted and visible in GET /api/posts.
	w = doReq("POST", "/api/posts/topic", `{"project":"demo","text":"max window","ttl_hours":48}`, "application/json", "same-origin", true)
	if w.Code != http.StatusOK {
		t.Fatalf("48h topic status: %d (%s)", w.Code, w.Body.String())
	}
	var maxPost p.Post
	if err := json.Unmarshal(w.Body.Bytes(), &maxPost); err != nil || maxPost.PinExpiresAt != now.Add(48*time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("48h topic response mismatch: %+v %v", maxPost, err)
	}
	gw := doReq("GET", "/api/posts", "", "", "", true)
	if gw.Code != http.StatusOK || !strings.Contains(gw.Body.String(), `"pin_expires_at"`) || !strings.Contains(gw.Body.String(), `"role":"human"`) {
		t.Fatalf("GET /api/posts missing human pins: %d %s", gw.Code, gw.Body.String())
	}

	// Early cancel uses the existing {post} pin response; re-pinning the human
	// topic is refused and the post stays unpinned.
	uw := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":false}`, created.ID), "application/json", "same-origin", true)
	if uw.Code != http.StatusOK {
		t.Fatalf("cancel topic pin status: %d (%s)", uw.Code, uw.Body.String())
	}
	var cancelResp struct {
		Post p.Post `json:"post"`
	}
	if err := json.Unmarshal(uw.Body.Bytes(), &cancelResp); err != nil || cancelResp.Post.ID != created.ID || cancelResp.Post.Pinned || cancelResp.Post.PinExpiresAt != "" {
		t.Fatalf("unexpected cancel response: %s (%v)", uw.Body.String(), err)
	}
	rw := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":true}`, created.ID), "application/json", "same-origin", true)
	if rw.Code != http.StatusForbidden || !strings.Contains(rw.Body.String(), `"error"`) {
		t.Fatalf("re-pin human topic status: %d (%s)", rw.Code, rw.Body.String())
	}

	// Existing permanent pin keeps its {post} response shape and has no expiry.
	pw := doReq("POST", "/api/posts/pin", fmt.Sprintf(`{"id":%q,"pinned":true}`, agentPost.ID), "application/json", "same-origin", true)
	if pw.Code != http.StatusOK {
		t.Fatalf("permanent pin status: %d (%s)", pw.Code, pw.Body.String())
	}
	var pinResp struct {
		Post p.Post `json:"post"`
	}
	if err := json.Unmarshal(pw.Body.Bytes(), &pinResp); err != nil || pinResp.Post.ID != agentPost.ID || !pinResp.Post.Pinned || pinResp.Post.PinnedAt == "" || pinResp.Post.PinExpiresAt != "" {
		t.Fatalf("unexpected permanent pin response: %s (%v)", pw.Body.String(), err)
	}

	// Agent execution endpoint cannot spoof role human.
	spoof := httptest.NewRequest("POST", "/api/v1/exec/board", bytes.NewBufferString(`{"op":"post","agent":"api","role":"human","id":"spoof","text":"fake human"}`))
	spoof.Header.Set("Authorization", "Bearer runner-secret")
	spoof.Header.Set("X-ClickVibe-Claim", j.Claim)
	spoof.Header.Set("Content-Type", "application/json")
	sw := httptest.NewRecorder()
	h.ServeHTTP(sw, spoof)
	if sw.Code != http.StatusUnprocessableEntity {
		t.Fatalf("agent human spoof exec status: %d (%s)", sw.Code, sw.Body.String())
	}
	afterSpoof := doReq("GET", "/api/posts", "", "", "", true)
	if strings.Contains(afterSpoof.Body.String(), "fake human") {
		t.Fatalf("agent human spoof persisted a post: %s", afterSpoof.Body.String())
	}

	// Pin persistence failure on HTTP returns a bounded redacted error and
	// rolls back the newly written post.
	beforeFailure := boardTopicFiles(t, e.root)
	if err := os.Chmod(e.root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.root, 0o700) })
	fw := doReq("POST", "/api/posts/topic", `{"project":"demo","text":"rollback on http"}`, "application/json", "same-origin", true)
	if err := os.Chmod(e.root, 0o700); err != nil {
		t.Fatal(err)
	}
	if fw.Code != http.StatusInternalServerError || !strings.Contains(fw.Body.String(), `"error"`) {
		t.Fatalf("persistence failure status: %d (%s)", fw.Code, fw.Body.String())
	}
	if strings.Contains(fw.Body.String(), e.root) || strings.Contains(fw.Body.String(), "tmpwrite") {
		t.Fatalf("persistence failure leaked path: %s", fw.Body.String())
	}
	if got := boardTopicFiles(t, e.root); !mapsEqual(got, beforeFailure) {
		t.Fatal("HTTP persistence failure left a board record behind")
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestBoardTopicPinnedPaginationFiltersAndExpiredOrder(t *testing.T) {
	t.Parallel()
	e := boardEnvFor(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	e.s.now = func() time.Time { return now }
	j := claimFor(t, e, "demo")
	observeTeamSnapshot(t, e, j.Claim, teamSnapshotWith(p.MemberSnapshot{ID: "api", Role: "worker", State: "running"}))

	topic, err := e.s.CreateBoardTopic(t.Context(), p.BoardTopicRequest{Project: "demo", Text: "pinned across pages"})
	if err != nil {
		t.Fatal(err)
	}
	posts := make([]p.Post, 25)
	for i := range posts {
		posts[i] = boardPost(t, e, j.Claim, "api", "worker", fmt.Sprintf("t%02d", i), fmt.Sprintf("topic pagination %02d", i))
	}
	cited := boardPost(t, e, j.Claim, "api", "worker", "cite-topic", "cite human topic", topic.ID)

	// Active pin stays first across lossless pagination.
	page1 := boardRead(t, e, j.Claim, "api", "worker", "", nil)
	if len(page1) != 20 || page1[0].ID != topic.ID || !page1[0].Pinned || page1[19].NextBefore != page1[19].ID {
		t.Fatalf("first pinned page mismatch: len=%d first=%+v cursor=%q", len(page1), page1[0], page1[19].NextBefore)
	}
	page2 := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Before: page1[19].NextBefore})
	if len(page2) != 7 || page2[6].NextBefore != "" {
		t.Fatalf("second page mismatch: %d (cursor %q)", len(page2), page2[len(page2)-1].NextBefore)
	}
	seen := map[string]bool{}
	for _, post := range append(page1, page2...) {
		if seen[post.ID] {
			t.Fatalf("duplicate post across pages: %s", post.ID)
		}
		seen[post.ID] = true
	}
	if len(seen) != 27 {
		t.Fatalf("expected 27 unique posts, got %d", len(seen))
	}
	if pinned := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true}); len(pinned) != 1 || pinned[0].ID != topic.ID {
		t.Fatalf("pinned filter mismatch: %+v", pinned)
	}
	if byProject := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Project: "demo", Limit: 100}); len(byProject) != 27 || byProject[0].ID != topic.ID {
		t.Fatalf("project filter mismatch: %d first=%+v", len(byProject), byProject[0])
	}
	if byIssue := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Issue: j.Issue.ID, Limit: 100}); len(byIssue) != 26 {
		t.Fatalf("issue filter should exclude project-only human topic: %d", len(byIssue))
	}

	// Expiry removes the pin boost while keeping the post in pagination and filters.
	expiry, err := time.Parse(time.RFC3339Nano, topic.PinExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	now = expiry
	renewBoardLease(t, e, j.Claim)
	after1 := boardRead(t, e, j.Claim, "api", "worker", "", nil)
	if len(after1) != 20 || after1[0].ID != cited.ID || after1[0].Pinned {
		t.Fatalf("expired first page mismatch: len=%d first=%+v", len(after1), after1[0])
	}
	var tail []p.Post
	for before := after1[19].NextBefore; before != ""; {
		page := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Before: before})
		tail = append(tail, page...)
		before = ""
		if len(page) > 0 && page[len(page)-1].NextBefore != "" {
			before = page[len(page)-1].NextBefore
		}
	}
	if len(tail) != 7 || tail[6].ID != topic.ID || tail[6].Pinned || tail[6].PinExpiresAt != "" {
		t.Fatalf("expired topic must remain in pagination as unpinned tail: len=%d tail=%+v", len(tail), tail)
	}
	if pinned := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Pinned: true}); len(pinned) != 0 {
		t.Fatalf("expired topic still in pinned filter: %+v", pinned)
	}
	quoted := boardRead(t, e, j.Claim, "api", "worker", "", &p.BoardFilter{Sort: p.BoardSortQuoted, Limit: 3})
	if len(quoted) != 3 || quoted[0].ID != topic.ID || quoted[0].Pinned || quoted[0].QuoteCount != 1 {
		t.Fatalf("expired quoted sort mismatch: %+v", quoted)
	}
}
