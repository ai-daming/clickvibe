package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// review784Journal observes the durable journal's completed records while
// forwarding every method to it, so a resend can replay the exact record
// the first launch wrote.
type review784Journal struct {
	*durableJournal
	mu   sync.Mutex
	recs []LaunchRecord
}

func (j *review784Journal) Record(rec LaunchRecord) {
	j.mu.Lock()
	j.recs = append(j.recs, rec)
	j.mu.Unlock()
	j.durableJournal.Record(rec)
}

func (j *review784Journal) lastRecord(t *testing.T) LaunchRecord {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.recs) == 0 {
		t.Fatal("no launch record was written")
	}
	return j.recs[len(j.recs)-1]
}

// review784Team builds a team whose durable journal is attached and whose
// shared artifact store can archive launches, so re-review member
// reconstruction and the archive path run for real.
func review784Team(t *testing.T) (*team, *memSink) {
	t.Helper()
	repo := initRepoIn(t, t.TempDir())
	sink := &memSink{repo: repo}
	base := headSHA(t, repo)
	tm := &team{repo: repo, dir: t.TempDir(), base: base, members: map[string]*member{}, sink: sink,
		session: "sess", inbox: map[string][]msg{}}
	tm.job = baseJob(repo)
	sink.artifactRoot = t.TempDir()
	tm.launch = &review784Journal{durableJournal: newDurableJournal(tm).(*durableJournal)}
	t.Cleanup(func() { tm.cleanup(t.Context()) })
	return tm, sink
}

// review784Launch runs one real CLI launch for the member and closes it as
// a successful review session, so its spool is archived.
func review784Launch(t *testing.T, tm *team, m *member, input string) LaunchIdent {
	t.Helper()
	span := tm.startLaunch(m, []string{"pi", "--provider", "prov", "--model", "mod"}, 1, input, "", launchSwitch{}, launchSelection{})
	if span.capture == nil {
		t.Fatal("durable journal must attach raw stream capture")
	}
	span.capture.out.WriteString("stdout " + input)
	tm.finishLaunch(span, LaunchOK, "", "conclusion "+input, false)
	return span.ident
}

// review784Events maps every archived journal event's standing ID to its
// target, so identity collisions and replays are checked by ID.
func review784Events(sink *memSink) map[string]string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := map[string]string{}
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind || e.Kind == protocol.OriginalKind {
			out[e.ID] = e.To
		}
	}
	return out
}

// review784Fingerprints maps each journal event ID to its archived payload,
// so an exact replay is checked for both identity and content stability.
func review784Fingerprints(sink *memSink) map[string]string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := map[string]string{}
	for _, e := range sink.events {
		if e.Kind == protocol.JournalKind || e.Kind == protocol.OriginalKind {
			out[e.ID] = e.Kind + "|" + e.To + "|" + e.Text
		}
	}
	return out
}

func review784EventMap(sink *memSink) map[string]protocol.Event {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	out := map[string]protocol.Event{}
	for _, e := range sink.events {
		out[e.ID] = e
	}
	return out
}

// Two review rounds of the same default reviewer are two actual launches:
// the second round rebuilds the member, and it must continue the member's
// launch sequence instead of re-deriving round one's archive identities
// (#784). Each round's evidence keeps its own IDs and content, and a resend
// of an archived launch still carries the same standing IDs.
func TestReviewerReReviewContinuesLaunchSequence(t *testing.T) {
	tm, sink := review784Team(t)
	journal := tm.launch.(*review784Journal)
	slot := reviewerSlot{id: "review"}

	// Round 1: the default reviewer's first review session.
	m1, fresh := tm.memberFor(slot, "review the candidate", "", "")
	if !fresh {
		t.Fatalf("first registration must be fresh")
	}
	tm.mu.Lock()
	tm.members[slot.id] = m1
	tm.mu.Unlock()
	id1 := review784Launch(t, tm, m1, "round-1")
	if id1.Launch != 1 {
		t.Fatalf("round 1 launch sequence: %+v", id1)
	}
	rec1 := journal.lastRecord(t)
	if rec1.Ident != id1 {
		t.Fatalf("round 1 recorded identity %+v != observed %+v", rec1.Ident, id1)
	}
	if m1.launchSeq != 1 || m1.lastLaunch.Seq != 1 {
		t.Fatalf("round 1 member launch fact not retained: %+v %+v", m1.launchSeq, m1.lastLaunch)
	}

	// Round 2: a new round of feedback re-invites the same reviewer; the
	// run rebuilds the member. The rebuilt member must carry the run's
	// launch counter forward, or every round-2 event ID collides with
	// round 1's already-archived evidence.
	m2, fresh := tm.memberFor(slot, "review the candidate again", "", "")
	if fresh {
		t.Fatalf("re-review must recognize the registered reviewer")
	}
	if m2 == m1 {
		t.Fatal("re-review must build a fresh member object")
	}
	if m2.launchSeq != m1.launchSeq || m2.lastLaunch != m1.lastLaunch {
		t.Fatalf("re-review dropped the member's launch state: new=(%d %+v) old=(%d %+v)",
			m2.launchSeq, m2.lastLaunch, m1.launchSeq, m1.lastLaunch)
	}
	if m1.launchSeq != 1 || m1.lastLaunch.Seq != 1 {
		t.Fatalf("reconstruction mutated the earlier member: %+v %+v", m1.launchSeq, m1.lastLaunch)
	}
	tm.mu.Lock()
	tm.members[slot.id] = m2
	tm.mu.Unlock()
	id2 := review784Launch(t, tm, m2, "round-2")
	if id2.Launch != 2 {
		t.Fatalf("#784: re-review rebuilt the member and restarted the launch sequence: %+v (round 1 was %+v)", id2, id1)
	}
	if id2.Session != id1.Session || id2.Member != id1.Member || id2.Deleg != id1.Deleg || id2.Attempt != id1.Attempt || id2.Inst != id1.Inst {
		t.Fatalf("round 2 must be a later launch of the same member/run: round1=%+v round2=%+v", id1, id2)
	}
	if m1.launchSeq != 1 || m2.launchSeq != 2 {
		t.Fatalf("launch counters diverged: old=%d new=%d", m1.launchSeq, m2.launchSeq)
	}
	rec2 := journal.lastRecord(t)
	if rec2.Ident != id2 {
		t.Fatalf("round 2 recorded identity %+v != observed %+v", rec2.Ident, id2)
	}

	// Each round's summary and originals are archived under its own
	// identity: both summaries exist, their IDs differ, and each round's
	// body originals read back with exactly that round's content.
	eventsByID := review784EventMap(sink)
	summaries := map[int]protocol.JournalSummary{}
	for _, e := range eventsByID {
		if e.Kind != protocol.JournalKind {
			continue
		}
		var js protocol.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("summary %s: %v", e.ID, err)
		}
		if js.Member != "review" {
			continue
		}
		if _, dup := summaries[js.Launch]; dup {
			t.Fatalf("two summaries for reviewer launch %d: %s", js.Launch, e.ID)
		}
		summaries[js.Launch] = js
	}
	if len(summaries) != 2 {
		t.Fatalf("both reviewer launches must be archived separately: %+v", summaries)
	}
	expected := map[int]map[string]string{
		1: {
			"bodies/input.txt":  "round-1",
			"bodies/stdout.raw": "stdout round-1",
			"bodies/final.txt":  "conclusion round-1",
		},
		2: {
			"bodies/input.txt":  "round-2",
			"bodies/stdout.raw": "stdout round-2",
			"bodies/final.txt":  "conclusion round-2",
		},
	}
	idents := map[int]LaunchIdent{1: id1, 2: id2}
	standingIDs := map[string]int{}
	summaryIDs := map[string]int{}
	for launch := 1; launch <= 2; launch++ {
		js := summaries[launch]
		if js.Session != tm.session || js.Launch != launch || js.Attempt != 1 || js.Instance != id1.Inst {
			t.Fatalf("launch %d summary identity wrong: %+v", launch, js)
		}
		sid := journalEventID(idents[launch], "summary")
		if ev, ok := eventsByID[sid]; !ok || ev.Kind != protocol.JournalKind {
			t.Fatalf("launch %d summary standing ID %s missing", launch, sid)
		}
		if prev, dup := summaryIDs[sid]; dup {
			t.Fatalf("summary ID %s reused across launches %d and %d", sid, prev, launch)
		}
		summaryIDs[sid] = launch
		files := map[string]protocol.JournalEntry{}
		for _, en := range js.Files {
			files[en.Rel] = en
		}
		for rel, want := range expected[launch] {
			en, ok := files[rel]
			if !ok {
				t.Fatalf("launch %d summary misses %s: %+v", launch, rel, js.Files)
			}
			evID := journalEventID(idents[launch], rel)
			if prev, dup := standingIDs[evID]; dup {
				t.Fatalf("original ID %s reused across launches %d and %d", evID, prev, launch)
			}
			standingIDs[evID] = launch
			ev, ok := eventsByID[evID]
			if !ok || ev.Kind != protocol.OriginalKind || ev.To != en.Digest || ev.Session != tm.session {
				t.Fatalf("launch %d %s original event wrong: %+v", launch, rel, ev)
			}
			got, _ := readPublishedOriginal(t, sink.artifactRoot, en.Digest)
			if string(got) != want {
				t.Fatalf("launch %d %s archived content = %q, want %q", launch, rel, got, want)
			}
			other := expected[3-launch][rel]
			if strings.Contains(string(got), other) {
				t.Fatalf("launch %d %s evidence leaked the other round's content: %q", launch, rel, got)
			}
		}
	}

	// A resend of round 1's exact launch record (receipt lost) replays
	// under the same standing IDs and content: the event identity set is
	// unchanged and the spool is confirmed and removed again.
	// The resend replays the launch's durable inputs, not only the record:
	// a genuine receipt-lost replay (recovery settle, salvage, re-handoff)
	// always operates on the spool the launch kept, which still carries the
	// durable pre-exec selection record (#1194) — the selection's only
	// state. Re-spool it exactly as startLaunch did, so the replay
	// reproduces the archived selection citation instead of dropping it
	// from the standing summary.
	if err := journal.SpoolSelection(id1, launchSelection{}, launchSwitch{}); err != nil {
		t.Fatalf("resend must restore the launch's durable selection record: %v", err)
	}
	before := review784Fingerprints(sink)
	journal.durableJournal.Record(rec1)
	after := review784Fingerprints(sink)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("replay of the same launch changed the archived event set:\nbefore=%v\nafter=%v", before, after)
	}
	if _, err := os.Stat(filepath.Join(tm.dir, protocol.JournalRoot, dirName(id1))); !os.IsNotExist(err) {
		t.Fatalf("confirmed replay spool must be removed: %v", err)
	}
}
