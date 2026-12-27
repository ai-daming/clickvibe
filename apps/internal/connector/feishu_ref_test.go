package connector

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The shared reference must stay inside one (bot, project, chat, topic,
// identity) scope: every scope field is carried verbatim from the job.
func TestFSRefScopeIsolation(t *testing.T) {
	job := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_g", Root: "om_root",
		Who: "feishu:group:oc_g:om_root:ou_a", Kind: fsChatGrp,
		MsgID: "om_in", User: "ou_a", Text: "修复登录超时"}
	ref := job.ref()
	if ref.AppID != "cli_a" || ref.Project != "demo" || ref.Chat != "oc_g" ||
		ref.Root != "om_root" || ref.Who != job.Who || ref.MsgID != "om_in" {
		t.Fatalf("ref scope mismatch: %+v", ref)
	}
	if ref.Kind != fsRefUser || ref.Author != "ou_a" || ref.Text != job.Text {
		t.Fatalf("ref identity mismatch: %+v", ref)
	}
	// A different bot, project, chat, topic or sender must produce a
	// different scope — the ref is never valid across those boundaries.
	other := job
	other.AppID = "cli_b"
	if other.ref().AppID == ref.AppID {
		t.Fatal("ref must be bot-scoped")
	}
	other = job
	other.Root = "om_other"
	if other.ref().Root == ref.Root {
		t.Fatal("ref must be topic-scoped")
	}
	other = job
	other.Who = "feishu:group:oc_g:om_root:ou_b"
	if other.ref().Who == ref.Who {
		t.Fatal("ref must be sender-scoped")
	}
}

// A p2p reference is scoped to the continuous chat plus sender identity:
// Root is only the chat anchor, the identity carries the sender.
func TestFSRefP2PIdentityScope(t *testing.T) {
	job := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_p",
		Who: "feishu:p2p:oc_p:ou_a", Kind: fsChatP2P,
		MsgID: "om_p1", User: "ou_a", Text: "换一个方案"}
	if job.ref().Who != "feishu:p2p:oc_p:ou_a" {
		t.Fatalf("p2p ref must carry the sender identity: %+v", job.ref())
	}
	other := job
	other.User = "ou_b"
	other.Who = "feishu:p2p:oc_p:ou_b"
	if other.ref().Who == job.ref().Who {
		t.Fatal("p2p refs of different senders must not share an identity")
	}
}

// The contract stores no attachment content and no credentials: only the
// already-clipped disclosable text goes into the ref.
func TestFSRefNoAttachmentsOrCredentials(t *testing.T) {
	job := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_g", Root: "om_r",
		Who: "feishu:group:oc_g:om_r:ou_a", Kind: fsChatGrp, MsgID: "om_x",
		User:      "ou_a",
		Text:      "看附件",
		Resources: []fsResource{{Kind: "file", Key: "fk_1"}}}
	raw, err := json.Marshal(job.ref())
	if err != nil {
		t.Fatalf("marshal ref: %v", err)
	}
	s := string(raw)
	for _, secret := range []string{"fk_1", "file", "resources", "secret", "token"} {
		if strings.Contains(s, secret) {
			t.Fatalf("ref must not contain %q: %s", secret, s)
		}
	}
}

// Assistant and card references stay in the job's scope; the card is bound
// to its issue and an optional precise fact location.
func TestFSRefAssistantAndCard(t *testing.T) {
	job := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_g", Root: "om_r",
		Who: "feishu:group:oc_g:om_r:ou_a", Kind: fsChatGrp, MsgID: "om_in", User: "ou_a"}
	ar := fsAssistantRef(job, "om_out")
	if ar.Kind != fsRefAssistant || ar.Author != job.AppID || ar.MsgID != "om_out" ||
		ar.Chat != job.Chat || ar.Root != job.Root || ar.Who != job.Who {
		t.Fatalf("assistant ref mismatch: %+v", ar)
	}
	cr := fsCardRef(job, "om_card", "954", "review:123")
	if cr.Kind != fsRefCard || cr.Issue != "954" || cr.Fact != "review:123" {
		t.Fatalf("card ref mismatch: %+v", cr)
	}
	if cr.AppID != job.AppID || cr.Chat != job.Chat {
		t.Fatalf("card ref must keep the scope: %+v", cr)
	}
}

// Both transports keep the extracted parent id on the enqueued job, so a
// reply to a concrete message preserves the exact referenced message.
// The hub is built with a socket chat so no drain loop runs and the
// enqueued job stays observable in the persisted queue.
func TestFSJobParentIDWebhook(t *testing.T) {
	ft := newFeishuTest(t, "？", nil)
	ft.eng.mu.Lock()
	cfg := ft.eng.cfg
	ft.eng.mu.Unlock()
	cfg.Feishu.socketChat = "oc1"
	hub := newFeishuHub(ft.eng, cfg.Feishu)
	mux := http.NewServeMux()
	mux.Handle("/feishu/webhook", hub)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	body := strings.Replace(
		fsMsgBody("ev-p1", "om_child", "om_root", "oc1", "p2p", "user", fsOIDA, "引用前一条"),
		`"parent_id":""`, `"parent_id":"om_parent"`, 1)
	res, err := http.Post(srv.URL+"/feishu/webhook", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("webhook post: %d", res.StatusCode)
	}
	var job fsJob
	found := false
	ft.eng.mu.Lock()
	for _, q := range ft.eng.st.st.Queue {
		if q.MsgID == "om_child" {
			job, found = q, true
		}
	}
	ft.eng.mu.Unlock()
	if !found {
		t.Fatal("enqueued job not found")
	}
	if job.ParentID != "om_parent" {
		t.Fatalf("webhook job must keep ParentID, got %q", job.ParentID)
	}
	if ref := job.ref(); ref.MsgID != "om_child" || ref.Text != "引用前一条" {
		t.Fatalf("ref mismatch: %+v", ref)
	}
}

// Old persisted queue entries without parent_id must still decode, keeping
// the field empty (backward compatibility of the queue state file).
func TestFSJobParentIDCompat(t *testing.T) {
	var old fsJob
	if err := json.Unmarshal([]byte(`{"AppID":"cli_a","Project":"demo","Chat":"oc_g","Root":"om_r","User":"ou_a","Who":"feishu:group:oc_g:om_r:ou_a","Kind":"group","MsgID":"om_old","Text":"旧消息"}`), &old); err != nil {
		t.Fatalf("decode legacy job: %v", err)
	}
	if old.ParentID != "" {
		t.Fatalf("legacy job must decode with empty ParentID, got %q", old.ParentID)
	}
	var withParent fsJob
	if err := json.Unmarshal([]byte(`{"MsgID":"om_new","parent_id":"om_parent"}`), &withParent); err != nil {
		t.Fatalf("decode parent_id: %v", err)
	}
	if withParent.ParentID != "om_parent" {
		t.Fatalf("parent_id must round-trip, got %q", withParent.ParentID)
	}
}
