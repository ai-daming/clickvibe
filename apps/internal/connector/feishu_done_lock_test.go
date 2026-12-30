package connector

// The terminal completion path must not hold the delivery lock across its
// Feishu requests: a blocked completion reply keeps Team events waiting no
// longer. Auto topic opening stays serialized under the lock, so this test
// binds an existing topic root. A completion reaction whose bound topic
// record is missing (a lost store binding) logs one diagnosable line and
// never guesses a reaction target.

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// While the terminal completion reply is blocked mid-request on the
// provider side, another goroutine can acquire the delivery lock: the send,
// the reaction and the approval receipt all run outside it.
func TestTerminalCompletionRunsOutsideDeliveryLock(t *testing.T) {
	var inFlight atomic.Bool
	release := make(chan struct{})
	reacts := make(chan string, 4)
	c := newPatchTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == fsTokenPath {
			fmt.Fprintf(w, `{"code":0,"tenant_access_token":%q,"expire":3600}`, testToken)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/reply"):
			if r.URL.Path != "/open-apis/im/v1/messages/original/reply" {
				t.Errorf("unexpected reply target %s", r.URL.Path)
			}
			inFlight.Store(true)
			<-release
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_reply"}}`)
		case strings.HasSuffix(r.URL.Path, "/reactions"):
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			reacts <- parts[len(parts)-2]
			fmt.Fprint(w, `{"code":0,"data":{}}`)
		default:
			fmt.Fprint(w, `{"code":0,"data":{"message_id":"om_act"}}`)
		}
	}))
	cfg := FeishuConfig{AppID: "app", AppSecret: "secret-lock", VerificationToken: "token", AllowedUsers: []string{"uid"}, Project: "demo"}
	d := &notifyDesk{mockDesk: newMockDesk()}
	e, err := newEngine(d, Config{Feishu: cfg})
	if err != nil {
		t.Fatal(err)
	}
	h := newFeishuHub(e, cfg)
	h.cli = c
	cachePatchToken(h.cli)
	conv := e.lockedConversation("", "demo", fsIdentity(fsChatGrp, "group", "original", "uid"), "group", "original")
	conv.Auto = true
	conv.IssueID = "7"

	go d.send(doneItem(), protocol.Comment{Role: "server", Text: "本次执行结束。", RequestID: "finish-lock"})
	deadline := time.Now().Add(3 * time.Second)
	for !inFlight.Load() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if !inFlight.Load() {
		t.Fatal("the completion reply never reached the provider")
	}
	locked := make(chan struct{})
	go func() {
		h.delivery.Lock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("the delivery lock is still held while the terminal request blocks")
	}
	h.delivery.Unlock()
	close(release)
	select {
	case got := <-reacts:
		if got != "original" {
			t.Fatalf("the reaction must land on the topic root: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the completion reaction")
	}
}

// A completion reaction whose bound topic record is missing — the root was
// bound when the reply landed, the store lost the binding — logs one
// bounded line naming the root and never attempts a guessable reaction.
func TestMarkDoneWithoutBoundTopicRootIsDiagnosed(t *testing.T) {
	t.Parallel()
	// The hub's own log sink is captured: the process-wide logger stays
	// untouched, so parallel tests never clobber it.
	_, f, _, h := doneSetup(t)
	var buf bytes.Buffer
	prev := h.logf
	h.logf = func(format string, args ...any) { fmt.Fprintf(&buf, format, args...) }
	t.Cleanup(func() { h.logf = prev })
	h.markDone("om_gone", "7")
	line := buf.String()
	if !strings.Contains(line, "om_gone") || !strings.Contains(line, "跳过") {
		t.Fatalf("the missing binding must stay diagnosable in one line: %q", line)
	}
	noReact(t, f)
}
