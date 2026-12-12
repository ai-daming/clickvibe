package daemonclient

import "encoding/json"

type taskJSON Task

// Keep the distinction between a missing binding and a malformed binding.
// A malformed value still decodes as an empty TaskBranch.
type taskFields struct {
	*taskJSON
	Effective json.RawMessage `json:"effective_base_branch"`
}

func (wire taskFields) decodeEffective() {
	if wire.Effective == nil {
		return
	}
	var branch *string
	err := json.Unmarshal(wire.Effective, &branch)
	wire.effectiveBranchMalformed = err != nil || branch == nil
	wire.EffectiveBaseBranch = ""
	if !wire.effectiveBranchMalformed {
		wire.EffectiveBaseBranch = TaskBranch(*branch)
	}
}

func (task *Task) UnmarshalJSON(data []byte) error {
	wire := taskFields{taskJSON: (*taskJSON)(task)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	wire.decodeEffective()
	return nil
}

// HasBranchBinding reports whether the verified target is the applicable
// branch, including when the daemon supplied it in an unusable form.
func (task Task) HasBranchBinding() bool {
	return task.EffectiveBaseBranch != "" || task.effectiveBranchMalformed
}

func (update *TaskUpdated) UnmarshalJSON(data []byte) error {
	wire := struct {
		taskFields
		Nested     *Task       `json:"task"`
		HumanReply *HumanReply `json:"human_reply"`
	}{taskFields: taskFields{taskJSON: (*taskJSON)(&update.Task)}, HumanReply: update.HumanReply}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Nested != nil {
		update.Task = *wire.Nested
	} else {
		wire.decodeEffective()
	}
	update.HumanReply = wire.HumanReply
	return nil
}

func (detail *TaskDetail) UnmarshalJSON(data []byte) error {
	wire := struct {
		taskFields
		Attention           *Attention            `json:"attention"`
		LeadReplies         []LeadReply           `json:"lead_replies"`
		LeadConversation    bool                  `json:"lead_conversation"`
		ExternalWaitEpisode *ExternalWaitEpisode  `json:"external_wait_episode"`
		Runs                []TaskRun             `json:"runs"`
	}{
		taskFields:       taskFields{taskJSON: (*taskJSON)(&detail.Task)},
		Attention:        detail.Attention,
		LeadReplies:      detail.LeadReplies,
		LeadConversation: detail.LeadConversation,
		Runs:             detail.Runs,
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	wire.decodeEffective()
	detail.Attention, detail.Runs = wire.Attention, wire.Runs
	detail.LeadReplies, detail.LeadConversation = wire.LeadReplies, wire.LeadConversation
	detail.ExternalWaitEpisode = wire.ExternalWaitEpisode
	return nil
}
