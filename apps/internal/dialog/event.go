package dialog

// The action-flow contract shared by the Intake streaming transport and the
// Connector's Web/Feishu runtime adapters. Events carry only a fixed Chinese
// phase label plus a fixed safe summary (tool name with a repo-relative path,
// query or attachment ID); never credentials, host temp paths, or attachment
// contents. Consumers may re-truncate defensively but the source is already
// sanitized.

// Phase labels are the final display vocabulary for action events. They are
// produced here once and passed through unchanged by every channel.
const (
	PhaseListFiles   = "查看文件"
	PhaseSearch      = "搜索代码"
	PhaseReadFile    = "读取文件"
	PhaseViewAttach  = "查看附件"
	PhaseCollect     = "整理附件"
	PhaseDraft       = "整理需求"
	PhaseCreateIssue = "创建工单"
)

// MaxEventSummaryRunes bounds one action summary at the source.
const MaxEventSummaryRunes = 120

// Event is one action of an Intake round. Seq is the producer's monotonic
// per-round order; channel adapters may renumber per their own contract.
type Event struct {
	Seq     int    `json:"seq"`
	Phase   string `json:"phase"`
	Summary string `json:"summary"`
}

// Frame is one NDJSON line of a streamed discuss response. Event frames
// precede the terminal frame; exactly one of Result or Error ends the
// stream. Error is a bounded, single-line, already-redacted phase cause.
type Frame struct {
	Event  *Event    `json:"event,omitempty"`
	Result *Response `json:"result,omitempty"`
	Error  string    `json:"error,omitempty"`
}
