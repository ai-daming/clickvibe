package server

// Regression for the team chat projection (#948): group statements
// (To "all"), group @mentions and true private messages, over the real
// GET /api/logs/collaboration entry point.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type tc948Chat struct {
	Messages  []collabTeamChatMessage `json:"messages"`
	Total     int                     `json:"total"`
	Truncated bool                    `json:"truncated"`
}

type tc948Collab struct {
	TeamChat tc948Chat `json:"team_chat"`
}

func tc948GetChat(t *testing.T, s *Server) tc948Chat {
	t.Helper()
	w := collaborationGet(t, s, "admin", "pass", "demo", "opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("collaboration %d %s", w.Code, w.Body.String())
	}
	var rep tc948Collab
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode: %v\n%s", err, w.Body.String())
	}
	return rep.TeamChat
}

func tc948GetRaw(t *testing.T, s *Server) []byte {
	t.Helper()
	w := collaborationGet(t, s, "admin", "pass", "demo", "opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("collaboration %d %s", w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

func tc948Log(t *testing.T, s *Server, claim, session string, e p.Event) {
	t.Helper()
	e.Session = session
	if err := s.Log(t.Context(), claim, e); err != nil {
		t.Fatal(err)
	}
}

func tc948Time(i int) string {
	return time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339Nano)
}

// Group message with @mentions, a private message and a legacy record
// without mentions: all three project, chronologically, and "all" never
// becomes a member instance or a private counterparty.
func TestTeamChat948ProjectsGroupMentionsAndPrivate(t *testing.T) {
	s, _, _, _ := setup(t, true)
	j, _ := ready(t, s)
	run := p.RunSession(j.Claim)
	tc948Log(t, s, j.Claim, run, p.Event{ID: "p-lead", Agent: "lead", Role: "lead", Kind: "profile",
		Member: &p.MemberInstance{Specialist: "builtin", Name: "Lead"}})
	tc948Log(t, s, j.Claim, run, p.Event{ID: "m1", Time: tc948Time(1), Agent: "worker-a", Role: "worker", Kind: "message",
		To: "all", Text: "team update", Mentions: []string{"lead", "rev"}})
	tc948Log(t, s, j.Claim, run, p.Event{ID: "m2", Time: tc948Time(2), Agent: "lead", Role: "lead", Kind: "message",
		To: "worker-a", Text: "note to self"})
	tc948Log(t, s, j.Claim, run, p.Event{ID: "m3", Time: tc948Time(3), Agent: "worker-b", Role: "worker", Kind: "message",
		To: "all", Text: "legacy group line"})

	chat := tc948GetChat(t, s)
	if chat.Total != 3 || chat.Truncated {
		t.Fatalf("total/truncated = %d/%v, want 3/false", chat.Total, chat.Truncated)
	}
	if len(chat.Messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(chat.Messages))
	}
	// Oldest to newest. IDs are the Server's archive locators (re-keyed to
	// hash(claim, id)), so entries are identified by their recorded facts.
	if chat.Messages[0].From != "worker-a" || chat.Messages[2].From != "worker-b" ||
		chat.Messages[0].Time >= chat.Messages[1].Time || chat.Messages[1].Time >= chat.Messages[2].Time {
		t.Fatalf("order = %+v", chat.Messages)
	}
	if chat.Messages[0].ID == "" {
		t.Fatalf("every entry carries its archive locator: %+v", chat.Messages[0])
	}
	g := chat.Messages[0]
	if g.To != "all" || g.From != "worker-a" || g.Session != run || g.Role != "worker" || g.Time == "" {
		t.Fatalf("group message fields = %+v", g)
	}
	if !slices.Equal(g.Mentions, []string{"lead", "rev"}) {
		t.Fatalf("mentions = %v, want [lead rev]", g.Mentions)
	}
	if g.Text != "team update" {
		t.Fatalf("group text = %q", g.Text)
	}
	// Legacy record without mentions parses as no mention.
	if chat.Messages[2].Mentions != nil {
		t.Fatalf("legacy mentions = %v, want absent", chat.Messages[2].Mentions)
	}
	// Private message keeps its counterparty and no mentions.
	if priv := chat.Messages[1]; priv.To != "worker-a" || priv.Mentions != nil || priv.Text != "note to self" {
		t.Fatalf("private message = %+v", priv)
	}
	// "all" never became a member instance, a link counterparty, or a
	// member conversation counterparty; the sender's own activity (its
	// message action) stays.
	var raw struct {
		Members []struct {
			ID string `json:"id"`
			Messages []struct {
				With string `json:"with"`
			} `json:"messages"`
			Conversation []struct {
				From string `json:"from"`
				To   string `json:"to"`
			} `json:"conversation"`
			Actions []struct {
				Kind string `json:"kind"`
				To   string `json:"to"`
			} `json:"actions"`
		} `json:"members"`
	}
	if err := json.Unmarshal(tc948GetRaw(t, s), &raw); err != nil {
		t.Fatal(err)
	}
	for _, m := range raw.Members {
		if m.ID == "all" {
			t.Fatalf("all must never appear as a member: %+v", raw.Members)
		}
		for _, l := range m.Messages {
			if l.With == "all" {
				t.Fatalf("all must never become a link counterparty: %+v", m.Messages)
			}
		}
		for _, c := range m.Conversation {
			if c.To == "all" || c.From == "all" {
				t.Fatalf("all must never become a conversation counterparty: %+v", m.Conversation)
			}
		}
		if m.ID == "worker-a" {
			found := false
			for _, a := range m.Actions {
				if a.Kind == "message" && a.To == "all" {
					found = true
				}
			}
			if !found {
				t.Fatalf("broadcast sender's activity lost: %+v", m.Actions)
			}
		}
	}
}

// Reserved and non-member-authored records stay out of the chat stream,
// and an empty issue still returns messages as an array.
func TestTeamChat948FiltersReservedAndSystem(t *testing.T) {
	s, _, _, _ := setup(t, true)
	j, _ := ready(t, s)
	run := p.RunSession(j.Claim)
	tc948Log(t, s, j.Claim, run, p.Event{ID: "s1", Time: tc948Time(1), Agent: "system", Role: "system", Kind: "message", To: "all", Text: "sys"})
	tc948Log(t, s, j.Claim, run, p.Event{ID: "s2", Time: tc948Time(2), Agent: "runner", Role: "runner", Kind: "message", To: "lead", Text: "run"})
	tc948Log(t, s, j.Claim, run, p.Event{ID: "s3", Time: tc948Time(3), Agent: "worker-a", Role: "worker", Kind: "message", To: "team", Text: "no"})
	tc948Log(t, s, j.Claim, run, p.Event{ID: "s4", Time: tc948Time(4), Agent: "worker-a", Role: "worker", Kind: "command", To: "shell", Text: "ls"})
	chat := tc948GetChat(t, s)
	if chat.Total != 0 || chat.Truncated || chat.Messages == nil || len(chat.Messages) != 0 {
		t.Fatalf("chat = %+v, want empty with messages array", chat)
	}
}

// Multi-session runs keep their session markers.
func TestTeamChat948SeparatesSessions(t *testing.T) {
	s, f, _, _ := setup(t, true)
	j1, _ := ready(t, s)
	run := p.RunSession(j1.Claim)
	tc948Log(t, s, j1.Claim, run, p.Event{ID: "a1", Time: tc948Time(1), Agent: "w", Role: "worker", Kind: "message", To: "all", Text: "run one"})
	if err := s.Finish(t.Context(), j1.Claim, p.Result{Status: "needs_input", Summary: "hold"}); err != nil {
		t.Fatal(err)
	}
	f.pr = p.PR{}
	if err := s.Act(t.Context(), p.Action{Project: "demo", Issue: "opaque", Action: "reply", Text: "rework it"}); err != nil {
		t.Fatal(err)
	}
	j2, err := s.Claim(t.Context())
	if err != nil || j2.Claim == "" {
		t.Fatal(err, j2)
	}
	run2 := p.RunSession(j2.Claim)
	tc948Log(t, s, j2.Claim, run2, p.Event{ID: "a2", Time: tc948Time(2), Agent: "w", Role: "worker", Kind: "message", To: "all", Text: "run two"})
	chat := tc948GetChat(t, s)
	if chat.Total != 2 {
		t.Fatalf("total = %d, want 2", chat.Total)
	}
	if chat.Messages[0].Session != run || chat.Messages[1].Session != run2 {
		t.Fatalf("sessions = %q,%q", chat.Messages[0].Session, chat.Messages[1].Session)
	}
}

// Duplicate archived copies of one event count once.
func TestTeamChat948DeduplicatesArchiveCopies(t *testing.T) {
	s, _, _, _ := setup(t, true)
	j, _ := ready(t, s)
	run := p.RunSession(j.Claim)
	e := p.Event{ID: "d1", Time: tc948Time(1), Agent: "w", Role: "worker", Kind: "message", To: "all", Text: "once"}
	tc948Log(t, s, j.Claim, run, e)
	tc948Log(t, s, j.Claim, run, e)
	chat := tc948GetChat(t, s)
	if chat.Total != 1 || len(chat.Messages) != 1 {
		t.Fatalf("chat = %+v, want one message", chat)
	}
}

// A duplicate archived copy counts once and keeps the event's recorded
// position among its neighbours (the Server rejects a same-ID replay with
// differing content, so archive residue is always an identical copy).
func TestTeamChat948DuplicateKeepsLaterCopy(t *testing.T) {
	s, _, _, _ := setup(t, true)
	j, _ := ready(t, s)
	run := p.RunSession(j.Claim)
	tc948Log(t, s, j.Claim, run, p.Event{ID: "d0", Time: tc948Time(1), Agent: "w", Role: "worker", Kind: "message", To: "all", Text: "before"})
	e := p.Event{ID: "d2", Time: tc948Time(2), Agent: "w", Role: "worker", Kind: "message", To: "all", Text: "once"}
	tc948Log(t, s, j.Claim, run, e)
	tc948Log(t, s, j.Claim, run, e)
	tc948Log(t, s, j.Claim, run, p.Event{ID: "d3", Time: tc948Time(3), Agent: "w", Role: "worker", Kind: "message", To: "all", Text: "after"})
	chat := tc948GetChat(t, s)
	if chat.Total != 3 || len(chat.Messages) != 3 {
		t.Fatalf("chat = %+v, want three messages", chat)
	}
	if chat.Messages[1].ID == chat.Messages[0].ID || chat.Messages[1].Text != "once" {
		t.Fatalf("duplicate copy displaced or duplicated: %+v", chat.Messages)
	}
}

// Bounded truncation keeps the most recent 200, oldest first, with total
// and the truncation flag.
func TestTeamChat948TruncatesToRecentWindow(t *testing.T) {
	s, _, _, _ := setup(t, true)
	j, _ := ready(t, s)
	run := p.RunSession(j.Claim)
	const n = maxTeamChatMessages + 5
	for i := 1; i <= n; i++ {
		tc948Log(t, s, j.Claim, run, p.Event{
			ID: fmt.Sprintf("e%03d", i), Agent: "w", Role: "worker", Kind: "message", To: "all",
			Text: "line", Time: tc948Time(i),
		})
	}
	chat := tc948GetChat(t, s)
	if chat.Total != n || !chat.Truncated {
		t.Fatalf("total/truncated = %d/%v, want %d/true", chat.Total, chat.Truncated, n)
	}
	if len(chat.Messages) != maxTeamChatMessages {
		t.Fatalf("window = %d, want %d", len(chat.Messages), maxTeamChatMessages)
	}
	if chat.Messages[0].Time != tc948Time(6) || chat.Messages[len(chat.Messages)-1].Time != tc948Time(n) {
		t.Fatalf("window bounds = %s..%s, want %s..%s", chat.Messages[0].Time, chat.Messages[len(chat.Messages)-1].Time, tc948Time(6), tc948Time(n))
	}
	for i := 1; i < len(chat.Messages); i++ {
		a, _ := time.Parse(time.RFC3339Nano, chat.Messages[i-1].Time)
		b, _ := time.Parse(time.RFC3339Nano, chat.Messages[i].Time)
		if a.After(b) {
			t.Fatalf("window not chronological at %d", i)
		}
	}
}
