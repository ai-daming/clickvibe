package protocol

// TeamSnapshot is the optional body of a lease tick. It describes one
// observation only. Lease identity and expiry come from the Server.
type TeamSnapshot struct {
	UsedSeconds     int              `json:"used_seconds"`
	LimitSeconds    int              `json:"limit_seconds"`
	Paused          bool             `json:"paused"`
	WatchdogSeconds int              `json:"watchdog_seconds"`
	RotateBytes     int              `json:"rotate_bytes"`
	Members         []MemberSnapshot `json:"members"`
}

type MemberSnapshot struct {
	ID             string `json:"id"`
	Role           string `json:"role"`
	State          string `json:"state"`              // queued, running, idle, stopped
	Activity       string `json:"activity,omitempty"` // tool name or command summary, never arguments or output
	ElapsedSeconds int    `json:"elapsed_seconds"`
	IdleSeconds    int    `json:"idle_seconds"`
	ToolActive     bool   `json:"tool_active"` // the watchdog exempts an in-flight tool
	ContextBytes   int    `json:"context_bytes"`
	Rotations      int    `json:"rotations"`
}
