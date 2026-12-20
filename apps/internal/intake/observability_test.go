package intake

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestDiscussionFailureLog(t *testing.T) {
	for _, tc := range []struct{ phase, script, cause string }{
		{"projects", "", "503"},
		{"projects", "", "missing projects"},
		{"projects", "", "invalid upstream JSON"},
		{"model", "cat >&2; echo 'CV_SERVER_TOKEN=stolen' >&2; exit 7", "exit status 7"},
		{"model", "exec sleep 10", "timeout"},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.phase == "projects" {
					switch tc.cause {
					case "missing projects":
						io.WriteString(w, "{}")
					case "invalid upstream JSON":
						io.WriteString(w, "private-upstream")
					default:
						http.Error(w, "private-upstream", 503)
					}
					return
				}
				io.WriteString(w, `{"projects":["demo"],"items":[]}`)
			}))
			defer upstream.Close()
			f, err := os.CreateTemp(t.TempDir(), "intake-*.log")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			old := slog.Default()
			defer slog.SetDefault(old)
			slog.SetDefault(obs.New(f, "intake", "private-token"))
			r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(`{"Scope":"secret-scope","Project":"demo","Messages":[{"Text":"my-private-message"}],"NextVersion":1}`))
			r.Header.Set("Authorization", "Bearer private-token")
			w := httptest.NewRecorder()
			Handler(Config{Server: upstream.URL, Model: []string{writeScript(t, "model", tc.script)}, ModelTimeout: 1}, "private-token").ServeHTTP(w, r)
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatal(err)
			}
			if w.Code != 502 || w.Body.Len() != 0 {
				t.Fatalf("response %d %q", w.Code, w.Body)
			}
			var row map[string]any
			if json.Unmarshal(data, &row) != nil || row["component"] != "intake" || row["phase"] != tc.phase || row["project"] != "demo" || row["status"] != float64(502) || row["duration_ms"] == nil || row["req_id"] == nil || row["session"] != protocol.RunSession("secret-scope") || !strings.Contains(string(data), tc.cause) {
				t.Fatalf("wrong diagnosis: %s", data)
			}
			for _, s := range []string{"my-private-message", "private-token", "secret-scope", "private-upstream", "stolen", upstream.URL} {
				if strings.Contains(string(data), s) {
					t.Fatalf("private data logged: %s", data)
				}
			}
		})
	}
}
