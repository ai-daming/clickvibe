package intake

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

type notifyDesk struct {
	*mockDesk
	send func(string, string, protocol.Comment)
}

func (d *notifyDesk) OnLeadComment(fn func(string, string, protocol.Comment)) { d.send = fn }

func TestLeadNotifiesOnlyOriginalFeishuTopic(t *testing.T) {
	f := newFakeFeishu("secret")
	cfg := FeishuConfig{AppID: "test", AppSecret: f.secret, VerificationToken: "token", BaseURL: f.server(t).URL, AllowedUsers: []string{"uid"}, Project: "demo"}
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, Config{Feishu: cfg})
	if err != nil {
		t.Fatal(err)
	}
	newFeishuHub(e, cfg)
	if d.send == nil {
		t.Fatal("Lead comments are not connected to Feishu")
	}
	for _, root := range []string{"original", "other", "reused", "removed"} {
		sender := "uid"
		if root == "removed" {
			sender = "no-longer-allowed"
		}
		c := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", root, sender), "group", root)
		c.IssueID = "7"
		c.Reused = root == "reused"
		if root == "other" {
			c.IssueID = "8"
		}
	}
	msg := protocol.Comment{Role: "lead", RequestID: "turn", Text: strings.Repeat("问", fsMaxReply) + "末尾"}
	d.send("other", "7", msg)
	d.send("demo", "7", msg)
	a, b := f.waitReply(t), f.waitReply(t)
	if a.rootID != "original" || b.rootID != "original" || !strings.Contains(a.text+b.text, msg.Text) || len(f.replies) != 0 {
		t.Fatal(a.rootID, b.rootID, len(f.replies))
	}
}
