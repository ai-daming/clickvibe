package protocol

import "time"

// RunnerSnapshot is sent independently of claims and lease renewals. A
// missing report never changes whether a Team may run or deliver.
type RunnerSnapshot struct {
	ID        string    `json:"id"`
	Capacity  int       `json:"capacity"`
	Active    int       `json:"active"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
}

// ChannelStatus contains only observed outcomes, never the requests or errors.
type ChannelStatus struct {
	State string     `json:"state"`
	At    *time.Time `json:"at,omitempty"`
}

type Channels struct {
	Intake ChannelStatus `json:"intake"`
	Feishu ChannelStatus `json:"feishu"`
}
