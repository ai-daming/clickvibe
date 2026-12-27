package connector

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// maxRecordQuoteRunes bounds the quoted record content carried into one
// model round (#953). A record reference names an exact existing record;
// its content is evidence for the question, not a bulk import, so an
// over-long record is clipped with an explicit marker instead of silently
// dropped or passed whole.
const maxRecordQuoteRunes = 800

// validateRecordRef normalizes one client record reference and enforces the
// wave-1 contract shape: issue_id always present, at most one locator, and
// a question locator always paired with its todo. The caller owns the
// project, association and existence checks.
func validateRecordRef(ref *protocol.TicketRecordRef) (protocol.TicketRecordRef, error) {
	out := protocol.TicketRecordRef{
		IssueID:    strings.TrimSpace(ref.IssueID),
		CommentID:  strings.TrimSpace(ref.CommentID),
		EventID:    strings.TrimSpace(ref.EventID),
		CommitOID:  strings.TrimSpace(ref.CommitOID),
		TodoID:     strings.TrimSpace(ref.TodoID),
		QuestionID: strings.TrimSpace(ref.QuestionID),
	}
	if out.IssueID == "" {
		return out, failStatus(400, "input", "record.issue_id 缺失：引用必须指明工单")
	}
	var locators []string
	for _, v := range []struct {
		name, id string
	}{{"comment_id", out.CommentID}, {"event_id", out.EventID}, {"commit_oid", out.CommitOID}, {"todo_id", out.TodoID}} {
		if v.id != "" {
			locators = append(locators, v.name)
		}
	}
	// A question locator narrows its todo rather than adding a second
	// target: (todo_id, question_id) is one locator.
	if len(locators) == 0 {
		return out, failStatus(400, "input", "record 缺少定位器：引用必须指明一条确切记录")
	}
	if len(locators) > 1 {
		return out, failStatus(400, "input", "record 只能携带一个定位器，收到：%s", strings.Join(locators, ", "))
	}
	if out.QuestionID != "" && out.TodoID == "" {
		return out, failStatus(400, "input", "record.question_id 必须与其待办的 todo_id 同时提供")
	}
	return out, nil
}

// prepareRecord validates and resolves the assistant path's record
// reference (#953) before any conversation lock is taken: the desk reads
// below are external calls and must never hold the engine lock. It returns
// the normalized reference and the bounded quote for the round's model
// context; an empty quote means the reference carried no locator content to
// quote (issue-only references are still existence-checked).
//
// Scope checks follow the wave-1 contract: when the request targets an
// existing conversation, the referenced issue must be one of that
// conversation's own associations; a reference on a new conversation has no
// association yet and is validated by project only.
func (e *Engine) prepareRecord(ctx context.Context, in TalkInput) (rec *protocol.TicketRecordRef, quote string, err error) {
	if in.Record == nil {
		return nil, "", nil
	}
	rec0, err := validateRecordRef(in.Record)
	if err != nil {
		return nil, "", err
	}
	rec = &rec0
	if in.ConversationID != "" {
		// Identity is settled here, before any ticket reference is read
		// (#953): an unknown, foreign-owner or foreign-project conversation
		// is refused with the talk path's own wording, so the external desk
		// reads below never run for a request that cannot continue. An
		// existing conversation then still needs the association check.
		e.mu.Lock()
		conv := e.st.st.Convs[in.ConversationID]
		var refused error
		switch {
		case conv == nil || conv.User != in.User:
			refused = failStatus(403, "query", "会话不存在或当前用户无权操作")
		case conv.Project != in.Project:
			refused = failStatus(403, "query", "会话属于其他项目，禁止跨项目操作")
		case !conv.hasIssue(rec.IssueID):
			refused = failStatus(403, "query", "引用的工单 #%s 不属于该会话的关联工单", rec.IssueID)
		}
		e.mu.Unlock()
		if refused != nil {
			return nil, "", refused
		}
	} else if _, err := e.desk.Item(ctx, in.Project, rec.IssueID); err != nil {
		// New conversation without a source ticket: the reference is the
		// only source, so the ticket itself is validated by project.
		if errors.Is(err, protocol.ErrIssueNotFound) {
			return nil, "", failStatus(404, "query", "引用的工单 #%s 在该项目中不存在", rec.IssueID)
		}
		return nil, "", causef("核对引用工单", e.secrets, err)
	}
	quote, err = e.recordQuote(ctx, in.Project, *rec)
	if err != nil {
		return nil, "", err
	}
	return rec, quote, nil
}

// recordQuote locates the exact record on the desk through the same reads
// the console's discussion and detail views use (GET /api/issues/discussion,
// logs and items) and renders a bounded quote for the model context. An
// unknown identity is an explicit client-visible failure, never a silent
// degradation into an unquoted question.
func (e *Engine) recordQuote(ctx context.Context, project string, rec protocol.TicketRecordRef) (string, error) {
	switch {
	case rec.CommentID != "":
		_, comments, err := e.desk.Discussion(ctx, project, rec.IssueID)
		if err != nil {
			return "", causef("核对引用评论", e.secrets, err)
		}
		for _, c := range comments {
			if c.ID != rec.CommentID {
				continue
			}
			return recordQuote(project, rec, "评论", c.Text), nil
		}
		return "", failStatus(404, "query", "引用的评论不存在或已不可见，请刷新后重新引用")
	case rec.EventID != "":
		events, err := e.desk.LogsQuery(ctx, protocol.LogQuery{Project: project, Issue: rec.IssueID})
		if err != nil {
			return "", causef("核对引用事件", e.secrets, err)
		}
		for _, ev := range events {
			if ev.ID != rec.EventID {
				continue
			}
			return recordQuote(project, rec, "事件 "+ev.Kind, ev.Text), nil
		}
		return "", failStatus(404, "query", "引用的事件不存在或已不可见，请刷新后重新引用")
	case rec.CommitOID != "":
		// A development source commit is located through the same journaled
		// log the issue view reads: an event on this exact ticket carrying
		// this exact commit OID is the recorded progress fact. Full OIDs
		// only — a short SHA is not an exact identity and never matches.
		events, err := e.desk.LogsQuery(ctx, protocol.LogQuery{Project: project, Issue: rec.IssueID, Commit: rec.CommitOID})
		if err != nil {
			return "", causef("核对引用提交", e.secrets, err)
		}
		for _, ev := range events {
			if slices.Contains(ev.Commits, rec.CommitOID) || ev.Candidate == rec.CommitOID {
				return recordQuote(project, rec, "来源提交", rec.CommitOID), nil
			}
		}
		return "", failStatus(404, "query", "引用的提交不是该工单已记录的开发来源，请刷新后重新引用")
	case rec.TodoID != "":
		items, err := e.desk.Items(ctx, project)
		if err != nil {
			return "", causef("核对引用待办", e.secrets, err)
		}
		for _, it := range items {
			if it.Issue.ID != rec.TodoID {
				continue
			}
			// The matched todo must belong to the already validated issue: a
			// todo_id naming another ticket is never quoted as this ticket's
			// record (#953).
			if it.Issue.ID != rec.IssueID {
				return "", failStatus(404, "query", "引用的待办与工单 #%s 不属于同一事项，请刷新后重新引用", rec.IssueID)
			}
			if rec.QuestionID != "" && it.QuestionID != rec.QuestionID {
				return "", failStatus(404, "query", "引用的问题已不在该待办上等待，请刷新后重新引用")
			}
			text := it.Detail
			if rec.QuestionID != "" {
				// The pending ask's own words live on its question comment;
				// fall back to the desk's wait text when the comment is no
				// longer listed.
				if _, comments, derr := e.desk.Discussion(ctx, project, rec.IssueID); derr == nil {
					for _, c := range comments {
						if c.RequestID == rec.QuestionID && c.Text != "" {
							text = c.Text
							break
						}
					}
				}
			}
			return recordQuote(project, rec, "待办", text), nil
		}
		return "", failStatus(404, "query", "引用的待办不存在或已不可见，请刷新后重新引用")
	default:
		// Issue-only reference: existence was already checked by the caller.
		return "", nil
	}
}

// recordRide is the trusted provenance the Connector attaches to one user
// message that quotes a ticket record (#953): the validated reference plus
// the exact boundary of the sender's own words inside the journalled text.
// Both facts are produced at the same construction site in Talk, so every
// downstream consumer — persistence, restore, the round request and the
// authorization checks — reads the boundary from this structure instead of
// parsing the rendered quote block, whose shape an ordinary message could
// imitate. spoken is the byte offset where the user's typed words start
// (0 when the reference carried no locator content and nothing was joined).
type recordRide struct {
	ref    *protocol.TicketRecordRef
	spoken int
}

// spokenFrom returns the boundary as stored on the persisted message; nil
// stays nil so ordinary messages never carry a boundary field at all.
func (r *recordRide) spokenFrom() *int {
	if r == nil {
		return nil
	}
	off := r.spoken
	return &off
}

// rideRef unwraps the validated reference; nil stays nil.
func rideRef(r *recordRide) *protocol.TicketRecordRef {
	if r == nil {
		return nil
	}
	return r.ref
}

// recordQuote renders the bounded quote block joined ahead of the user's
// own words. The block is honest history: it names project, ticket, locator
// and kind so the reference stays attributable in the transcript even
// without the machine-readable echo.
func recordQuote(project string, rec protocol.TicketRecordRef, kind, text string) string {
	label := project + " #" + rec.IssueID
	switch {
	case rec.CommentID != "":
		label += " 评论 " + rec.CommentID
	case rec.EventID != "":
		label += " 事件 " + rec.EventID
	case rec.CommitOID != "":
		label += " 提交 " + rec.CommitOID
	case rec.TodoID != "":
		label += " 待办 " + rec.TodoID
	}
	if rec.QuestionID != "" {
		label += " 问题 " + rec.QuestionID
	}
	quote := clipQuote(text)
	body := "[引用 " + label + " " + kind + "]\n" + quote
	if quote != strings.TrimSpace(text) {
		body += "\n[引用内容超长，已截断]"
	}
	return body + "\n[引用结束]"
}

// clipQuote clips on rune boundaries with a trailing ellipsis marker inside
// the budget; an over-long marker never pushes the result past the cap.
func clipQuote(s string) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= maxRecordQuoteRunes {
		return string(runes)
	}
	return string(runes[:maxRecordQuoteRunes-1]) + "…"
}
