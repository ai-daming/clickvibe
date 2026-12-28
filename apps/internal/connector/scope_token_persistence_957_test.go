package connector

// Persistence-bound regressions for the #957 start-token lifecycle: a
// completed start never leaves a live「开始开发」token behind — not in the
// first persisted Done state and not across a restart that loads an older
// legacy Done+live-token combination — and the scoped changed-conflict
// recovery accepts only the genuine recovery shape, rejecting inconsistent
// payloads without installing or rebinding any scope.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

func TestScope957CompletedStartPersistsWithoutLiveToken(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	dir := t.TempDir()
	e := stubEngineDesk(t, h, readyStub(false, ""), dir)
	c, token := scopeConv(t, e, h)

	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err != nil {
		t.Fatalf("start: %v", err)
	}
	if v, _ := e.Conversation(c.User, c.ID); v.DevRound != "" {
		t.Fatalf("completed start must consume the token: %q", v.DevRound)
	}

	// Restart from the persisted state: the Done group and an empty token
	// must be one consistent fact, and the stale click must be refused with
	// no resubmission.
	e2 := stubEngineDesk(t, h, readyStub(false, ""), dir)
	v2, _ := e2.Conversation(c.User, c.ID)
	if v2.DevRound != "" {
		t.Fatalf("reloaded state must not carry a live token: %q", v2.DevRound)
	}
	groups := e2.startGroupsOf(c.ID)
	if len(groups) != 1 || groups[0].Phase != RoundDone {
		t.Fatalf("reloaded groups: %+v", groups)
	}
	before := h.submits
	if _, err := e2.StartDevelopment(ctx, c.User, c.ID, token, ""); err == nil {
		t.Fatal("stale click on the reloaded state must be refused")
	}
	if h.submits != before {
		t.Fatal("stale click on the reloaded state resubmitted")
	}
}

// TestScope957LegacyDoneGroupLiveTokenSanitizedOnLoad: an older persisted
// state that only the old separate-save ordering could produce — a Done
// group with a still-live token for the same round — must never offer an
// executable entry after a normal load: the loader consumes the token once,
// the stale click is refused without resubmitting, and the finished group
// stays finished.
func TestScope957LegacyDoneGroupLiveTokenSanitizedOnLoad(t *testing.T) {
	h := newScopeHost()
	ctx := context.Background()
	dir := t.TempDir()
	e := stubEngineDesk(t, h, readyStub(false, ""), dir)
	c, token := scopeConv(t, e, h)
	if _, err := e.StartDevelopment(ctx, c.User, c.ID, token, ""); err != nil {
		t.Fatalf("start: %v", err)
	}

	// Forge the legacy combination back into the persisted file.
	path := filepath.Join(dir, "connector-state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	convs := state["convs"].(map[string]any)
	conv := convs[c.ID].(map[string]any)
	conv["dev_round"] = token
	patched, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, patched, 0o600); err != nil {
		t.Fatal(err)
	}

	e2 := stubEngineDesk(t, h, readyStub(false, ""), dir)
	v2, _ := e2.Conversation(c.User, c.ID)
	if v2.DevRound != "" {
		t.Fatalf("loader must consume the legacy live token: %q", v2.DevRound)
	}
	groups := e2.startGroupsOf(c.ID)
	if len(groups) != 1 || groups[0].Phase != RoundDone {
		t.Fatalf("sanitized groups: %+v", groups)
	}
	before := h.submits
	if _, err := e2.StartDevelopment(ctx, c.User, c.ID, token, ""); err == nil {
		t.Fatal("legacy Done + live token must not start again")
	}
	if h.submits != before {
		t.Fatal("legacy Done + live token click resubmitted")
	}
}

// TestScope957ChangedConflictRejectsInconsistentRecovery: the digest-drift
// recovery shape is restricted to the Version-0 context copy with a
// user-facing cause and a nil or byte-exact unauthorized kept echo.
// Inconsistent payloads are rejected with the legacy 409 and never install
// or rebind a scope.
func TestScope957ChangedConflictRejectsInconsistentRecovery(t *testing.T) {
	ctx := context.Background()
	cause := "开放工单在本轮查重快照之后发生了变化：本轮没有创建任何工单，也没有沿用任何工单，请重新核对。"
	goodScope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		{LocalID: "alpha", RequestID: "req-alpha", Title: "甲", Body: "甲正文"},
		{LocalID: "beta", RequestID: "req-beta", Title: "乙", Body: "乙正文", DependsOn: []string{"alpha"}},
	}}

	cases := []struct {
		name string
		resp dialog.Response
	}{
		{
			name: "authorized payload is not recovery",
			resp: dialog.Response{
				Conflict: "changed", Question: cause,
				ProposalScope: &dialog.ProposalScope{Version: 0, Items: goodScope.Items},
				Scope:         &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &goodScope, Authorized: true},
			},
		},
		{
			name: "materialized proposal scope is not recovery",
			resp: dialog.Response{
				Conflict: "changed", Question: cause,
				ProposalScope: &goodScope,
				Scope:         &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &goodScope},
			},
		},
		{
			name: "missing cause is not recovery",
			resp: dialog.Response{
				Conflict:      "changed",
				ProposalScope: &dialog.ProposalScope{Version: 0, Items: goodScope.Items},
				Scope:         &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &goodScope},
			},
		},
		{
			name: "divergent kept echo is refused",
			resp: dialog.Response{
				Conflict: "changed", Question: cause,
				ProposalScope: &dialog.ProposalScope{Version: 0, Items: goodScope.Items},
				Scope: &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &dialog.ProposalScope{Version: 9,
					Items: []dialog.Proposal{{LocalID: "alpha", RequestID: "req-x", Title: "甲", Body: "别的内容"}}}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newScopeHost()
			e := stubEngineDesk(t, h, readyStub(false, ""), "")
			c, token := scopeConv(t, e, h)
			e.mu.Lock()
			stored := *c.ActiveScope
			e.mu.Unlock()

			e.cfg.discussFn = func(_ context.Context, _ dialog.Request) (dialog.Response, error) {
				return tc.resp, nil
			}
			_, err := e.Talk(ctx, TalkInput{ConversationID: c.ID, Project: "demo", User: c.User, Text: "开工"})
			if err == nil {
				t.Fatal("inconsistent recovery payload must be rejected")
			}
			if tc.name != "divergent kept echo is refused" {
				var pe *dialog.PhaseError
				if !errors.As(err, &pe) || pe.Status != 409 {
					t.Fatalf("inconsistent recovery must keep the legacy 409, got: %v", err)
				}
			}
			v, _ := e.Conversation(c.User, c.ID)
			if v.DevRound != token {
				t.Fatalf("rejection must not touch the entry: %q want %q", v.DevRound, token)
			}
			if v.ActiveScope == nil || v.ActiveScope.Round != stored.Round || len(v.ActiveScope.Scope.Items) != len(stored.Scope.Items) {
				t.Fatalf("rejection must not alter the stored scope: %+v", v.ActiveScope)
			}
			if n := len(e.startGroupsOf(c.ID)); n != 0 {
				t.Fatalf("rejection must not execute: %d groups", n)
			}
		})
	}

	// A kept echo without a stored scope is inconsistent: nothing is
	// installed and no dead entry is minted.
	h2 := newScopeHost()
	e2 := stubEngineDesk(t, h2, func(_ context.Context, _ dialog.Request) (dialog.Response, error) {
		return dialog.Response{
			Conflict: "changed", Question: cause,
			ProposalScope: &dialog.ProposalScope{Version: 0, Items: goodScope.Items},
			Scope:         &dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &goodScope},
		}, nil
	}, "")
	turn, err := e2.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "做一个两步修复"})
	if err == nil {
		t.Fatalf("kept echo without a stored scope must be rejected, got: %+v", turn)
	}
	e2.mu.Lock()
	id := ""
	for cid, cv := range e2.st.st.Convs {
		if cv.User == "alice" {
			id = cid
		}
	}
	e2.mu.Unlock()
	if v, _ := e2.Conversation("alice", id); v.ActiveScope != nil || v.DevRound != "" {
		t.Fatalf("rejected echo must install nothing: %+v %q", v.ActiveScope, v.DevRound)
	}
}
