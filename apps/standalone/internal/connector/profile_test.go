package connector

import (
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestProfileDownloadsOnlyMatchingWork(t *testing.T) {
	d := newMockDesk()
	d.events = []p.Event{{Agent: "api", Text: "feature", Profile: &p.Profile{ID: "back"}}, {Agent: "api", Text: "unrelated"}}
	h, e := New(d, Config{})
	if e != nil {
		t.Fatal(e)
	}
	for _, path := range []string{"/api/logs", "/api/logs/export"} {
		r := httptest.NewRequest("GET", path+"?profile=back", nil)
		r.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "feature") || strings.Contains(w.Body.String(), "unrelated") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
}
