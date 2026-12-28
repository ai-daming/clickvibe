package protocol

// ResultKind identifies a confirmed execution result independently of the
// item's lifecycle status. An empty kind means the result is unclassified.
type ResultKind string

const (
	ResultNeedsInput ResultKind = "needs_input"
	ResultFailed     ResultKind = "failed"
	ResultNoChanges  ResultKind = "no_changes"
)

// ResultFact is the server's shared account of an execution result or an
// active Lead question. Detail carries the verified explanation, including
// a failure stage and cause or the basis for a no-change conclusion when
// known. Question is present only when the actual question is verified.
// A needs_input kind alone does not identify a question.
type ResultFact struct {
	Kind     ResultKind `json:"kind,omitempty"`
	Detail   string     `json:"detail,omitempty"`
	Question string     `json:"question,omitempty"`
	// WaitID identifies the current waiting instance within the item. A
	// replacement has a different ID even when its text is unchanged. An
	// active Lead question reuses Item.QuestionID. An absent ID carries no
	// current wait identity. Proposal decisions remain bound by Action.Digest.
	WaitID string `json:"wait_id,omitempty"`
}

// HasQuestion distinguishes an actual Lead question from a stop summary.
func (f *ResultFact) HasQuestion() bool {
	return f != nil && f.Kind == ResultNeedsInput && f.Question != ""
}
