package protocol

// ProgressSummary contains only business-facing display facts. No raw
// platform, member, command, review or discussion text belongs here.
type ProgressSummary struct {
	Stage       string `json:"stage"`
	Pulse       string `json:"pulse"`
	NeedsAction bool   `json:"needs_action"`
}
