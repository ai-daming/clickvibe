package connector

// fsRef is the shared, persistable reference to one concrete Feishu message:
// a later ordinary message, an assistant reply, or an issue card. It is the
// contract that discussion continuity, card updates, and issue evidence all
// use to point at an exact platform fact.
//
// Isolation is strict: a fsRef is only valid inside its (bot AppID, project,
// chat, topic root) scope, and for p2p chats inside the sender identity
// (Who, built by fsIdentity). A ref from one scope must never resolve in
// another bot, project, chat, topic, or p2p sender.
//
// A fsRef stores no attachment content and no credentials: Text carries only
// the already-clipped disclosable plain text (fsContent/fsText output), and
// Fact is a bounded locator such as "comment:<id>", "review:<id>" or
// "card:<template_id>", never secret material.
type fsRef struct {
	AppID   string `json:"app_id,omitempty"`  // bot that owns the message (bot isolation)
	Project string `json:"project,omitempty"` // project the message belongs to
	Chat    string `json:"chat,omitempty"`    // chat (group or p2p) open chat id
	Root    string `json:"root,omitempty"`    // topic root message id; chat anchor for p2p
	Who     string `json:"who,omitempty"`     // isolated engine identity, p2p scoped to sender
	MsgID   string `json:"msg_id,omitempty"`  // exact message or card message id
	Kind    string `json:"kind,omitempty"`    // fsRefUser, fsRefAssistant or fsRefCard
	Author  string `json:"author,omitempty"`  // user open_id, or the bot AppID for assistant/card
	Text    string `json:"text,omitempty"`    // disclosable plain text only (no attachments)
	Issue   string `json:"issue,omitempty"`   // issue number when the fact belongs to an issue
	Fact    string `json:"fact,omitempty"`    // precise issue or review fact location
}

// Reference kinds shared by ordinary messages, assistant replies and cards.
const (
	fsRefUser      = "user"
	fsRefAssistant = "assistant"
	fsRefCard      = "card"
)

// ref builds the reference of the enqueued incoming message itself. The
// scope fields mirror fsJob exactly, so the reference stays valid wherever
// the job was accepted.
func (job fsJob) ref() fsRef {
	return fsRef{
		AppID:   job.AppID,
		Project: job.Project,
		Chat:    job.Chat,
		Root:    job.Root,
		Who:     job.Who,
		MsgID:   job.MsgID,
		Kind:    fsRefUser,
		Author:  job.User,
		Text:    job.Text,
	}
}

// fsAssistantRef builds the reference of a reply the bot itself sent in the
// same scope as an incoming job.
func fsAssistantRef(job fsJob, msgID string) fsRef {
	return fsRef{
		AppID:   job.AppID,
		Project: job.Project,
		Chat:    job.Chat,
		Root:    job.Root,
		Who:     job.Who,
		MsgID:   msgID,
		Kind:    fsRefAssistant,
		Author:  job.AppID,
	}
}

// fsCardRef builds the reference of an issue card the bot posted. The card
// is anchored to an issue, and Fact may carry a more precise location (for
// example a review item id) when the card represents one specific fact.
func fsCardRef(job fsJob, msgID, issue, fact string) fsRef {
	ref := fsAssistantRef(job, msgID)
	ref.Kind = fsRefCard
	ref.Issue = issue
	ref.Fact = fact
	return ref
}
