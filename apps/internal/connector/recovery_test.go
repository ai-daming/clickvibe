package connector

import (
	"log"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAcknowledgedWebhookSurvivesQueueRestart(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), Feishu: FeishuConfig{AppID: "cli-test", AppSecret: "app-secret", VerificationToken: "vtok-1", Project: "demo", AllowedUsers: []string{"ou_a"}}}
	open := func() *Engine {
		e, err := newEngine(newMockDesk(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	h := &feishuHub{eng: open(), cfg: cfg.Feishu, queue: make(chan fsJob, 2), logf: log.Printf}
	send := func() {
		req := httptest.NewRequest("POST", "/feishu/webhook", strings.NewReader(fsMsgBody("e-one", "om-one", "", "oc-test", "p2p", "user", fsOIDA, "需求")))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	send()
	h.eng = open() // interrupt after ACK, before the job has started
	h.queue = make(chan fsJob, 2)
	h.restore()
	send()
	if len(h.queue) != 1 {
		t.Fatal("expected exactly one queued message", len(h.queue))
	}
	job := <-h.queue
	if err := h.begin(job); err != nil {
		t.Fatal(err)
	}
	h.eng = open()
	h.restore()
	send()
	if len(h.queue) != 0 {
		t.Fatal("a possibly executed external effect was requeued")
	}
}
