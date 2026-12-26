package protocol

// Shared wire types for issue #953: the contract surface the Web console
// and the Connector use to reference a specific record on a ticket and to
// name the target of an explicit reply or a separately edited note. The
// Connector's assistant path accepts TicketRecordRef on
// POST /api/conversations/talk; TalkTarget names the direction only and
// adds no write path.

// TicketRecordRef points at one specific record on one associated ticket.
// Ordinary assistant messages may carry one so the console can link the
// reply to the exact ticket record it came from instead of the whole
// conversation. The locator reuses existing record identities only — a
// host comment ID, a journaled team-event ID or a progress source OID —
// never free text: exactly one locator is set and the Server re-checks it
// against the request's project before trusting the reference.
type TicketRecordRef struct {
	// IssueID is the ticket the record belongs to. It is always validated
	// together with the request's project. When the request targets an
	// existing conversation, it must be one of that conversation's own
	// associations (#952); a record reference that opens a new conversation
	// without a source ticket has no association yet, so only the project
	// check applies. Empty is invalid.
	IssueID string `json:"issue_id"`
	// CommentID locates one host comment record (Comment.ID). Empty when
	// the record is not a comment.
	CommentID string `json:"comment_id,omitempty"`
	// EventID locates one journaled team event (Event.ID). Empty when the
	// record is not a journal event.
	EventID string `json:"event_id,omitempty"`
	// CommitOID locates one development-progress source commit (full Git
	// OID, see protocol.JobProgress.Sources). Empty when the record is
	// not a progress source.
	CommitOID string `json:"commit_oid,omitempty"`
	// TodoID is the matching desk todo, the issue ID of the open Item on
	// /api/items. Empty when the record has no matching open todo.
	TodoID string `json:"todo_id,omitempty"`
	// QuestionID identifies a pending ask on that todo (Item.question_id,
	// also the direct-answer binding on /api/actions). Empty when the
	// record is not a pending question.
	QuestionID string `json:"question_id,omitempty"`
}

// TalkTarget names where an explicit reply or a separately edited note is
// sent. It adds no new write path: an explicit reply keeps going through
// POST /api/actions, reusing Action.QuestionID and Action.ExpectedWaitID
// for the matching todo and wait identity; a note keeps going through the
// existing explicit issue comment write with its request_id verification.
// The conversation stays the single address for the assistant thread; the
// Server verifies scope and authorization; absent narrowing keeps the
// legacy conversation-wide behaviour unchanged.
type TalkTarget struct {
	// ConversationID is the original requirements conversation. Always
	// required: ordinary input only ever reaches that conversation's
	// assistant.
	ConversationID string `json:"conversation_id"`
	// IssueID optionally names the associated ticket an explicit reply or
	// note concerns. When the target conversation already exists it must be
	// one of its associations; a note opened without a source ticket is
	// validated by project only (same rule as TicketRecordRef.IssueID).
	IssueID string `json:"issue_id,omitempty"`
	// TodoID optionally narrows an explicit reply to the todo matching
	// that ticket (see TicketRecordRef.TodoID).
	TodoID string `json:"todo_id,omitempty"`
}
