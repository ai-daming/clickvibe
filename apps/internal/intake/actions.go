package intake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// chatActions carries the one draft the user can still confirm this round.
// Scope is fixed by the authenticated channel: no tool accepts a project,
// sender or draft version from the model, and no chat message can operate an
// already created issue — bound conversations never reach the model at all.
type chatActions struct {
	mu      sync.Mutex
	pending *draft
	// pendingScope is the versioned proposal scope a capable caller carried
	// into this follow-up round (#956): the agreed group context the model
	// must resubmit whole unless the user explicitly narrows it.
	pendingScope *dialog.ProposalScope
	// scopeCapable records that the caller declared the proposal-scope
	// transport capability; Intake never hands a multi-item scope to
	// callers without it and never executes only its first item.
	scopeCapable bool
	// request holds the round's single proposal: confirm on the pending
	// draft, or reuse one candidate from its duplicates.
	request protocol.Action
	// finished flips once the model run has ended; later tool calls are
	// refused inside the lock instead of mutating the finished round.
	finished bool
	// scopedWriteRefused records that the model attempted a scope-barred
	// single write (for example cv_use_draft under a pending agreed scope)
	// and was refused at the actions layer. The round changed nothing about
	// the scope: the typed disposition is kept without another verifier
	// round trip.
	scopedWriteRefused bool
	// authorized marks an explicit "开始开发" button click on this round;
	// the click replaces the natural-language authorization re-check.
	authorized bool
	// issues holds the round's on-demand issue access, bound to the same
	// authenticated project; see issueAccess.
	issues *issueAccess
	// note holds the round's controlled natural-language handoff (#999);
	// nil on rounds without issue associations. see relayAccess.
	note *relayAccess
}

func (a *chatActions) context() string {
	if a.pendingScope != nil {
		var b strings.Builder
		fmt.Fprintf(&b, "\n\nPending Scope (v%d, background context): %d items\n", a.pendingScope.Version, len(a.pendingScope.Items))
		for _, it := range a.pendingScope.Items {
			// Complete prior content is carried, not a clipped title: a
			// correction round must be able to resubmit every unchanged item
			// verbatim together with its verified duplicate decision.
			line := fmt.Sprintf("- %s (complete confirmed content):\ntitle: %s\nbody: %s", it.LocalID, it.Title, it.Body)
			if len(it.DependsOn) > 0 {
				line += "\ndepends on: " + strings.Join(it.DependsOn, ", ")
			}
			switch {
			case it.Decision == dialog.ProposalDecisionReuse:
				line += fmt.Sprintf("\nverified decision: reuse #%s", it.Reuse)
			case it.Decision == dialog.ProposalDecisionNew:
				line += "\nverified decision: new"
			case len(it.Duplicates) > 0:
				var ids []string
				for _, dup := range it.Duplicates {
					ids = append(ids, "#"+dup.ID)
				}
				line += "\nundecided duplicates: " + strings.Join(ids, " ")
			}
			b.WriteString(line + "\n")
		}
		b.WriteString("When the current message approves, corrects or narrows this scope, call cv_draft or cv_create_issue once with the full items array: resubmit every item with its complete title and body, keep each verified per-item duplicate decision unchanged unless the message explicitly changes it, and change or drop an item only when the message explicitly says so. If changes are requested, continue discussing instead.")
		return b.String()
	}
	if a.pending != nil {
		return fmt.Sprintf("\n\nPending Draft (background context)\n%s\nCall cv_use_draft only when the current message explicitly approves this draft. Pass reuse with the issue ID when the user explicitly asks to reuse a duplicate, or leave it empty to create a new issue. If changes are requested, continue discussing.", draftReplyText(&DraftView{Title: a.pending.Title, Body: a.pending.Body, Version: a.pending.Version, Duplicates: a.pending.Duplicates}))
	}
	return ""
}

var useDraftTool = modeltools.Definition{Name: "cv_use_draft", Description: "Create an issue from the current draft, or pass reuse to reuse a listed similar issue.", Schema: json.RawMessage(`{"type":"object","properties":{"reuse":{"type":"string"}},"additionalProperties":false}`)}

func (a *chatActions) tools(h modeltools.Handler) modeltools.Handler {
	// A pending agreed scope bars the legacy single-draft shortcut: creating
	// or reusing through cv_use_draft would write only part of the group.
	if a.pending != nil && a.pendingScope == nil {
		h.Definitions = append(h.Definitions, useDraftTool)
	}
	if a.issues != nil {
		h = a.issues.tools(h)
	}
	if a.note != nil {
		h = a.note.tools(h)
	}
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		if name != "cv_use_draft" {
			return next(id, name, args)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		var q struct{ Reuse string }
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		if a.finished {
			return modeltools.Reply("", errors.New("本轮已结束，不能提交新请求"))
		}
		if a.pendingScope != nil {
			a.scopedWriteRefused = true
			return modeltools.Reply("", errors.New("已商定的整组范围仍在等待完整处理：不能只对旧草稿建单或沿用单项"))
		}
		if a.pending == nil || dec.Decode(&q) != nil {
			return modeltools.Reply("", errors.New("没有可用的草稿"))
		}
		op := protocol.Action{Action: "confirm"}
		if reuse := strings.TrimSpace(q.Reuse); reuse != "" {
			op.Action, op.Issue = "reuse", reuse
		}
		if a.request.Action != "" && a.request != op {
			return modeltools.Reply("", errors.New("本轮已有其他请求"))
		}
		a.request = op
		return modeltools.Reply("已提交请求，等待系统核实用户意愿和操作结果。", nil)
	}
	return h
}
