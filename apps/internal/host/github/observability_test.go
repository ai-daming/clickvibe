package github

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/obs"
)

func TestCommandDiagnosticsExcludeArgumentsAndStderr(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(obs.New(&buf, "server"))
	ctx, id := obs.Request(t.Context())
	for _, tc := range []struct {
		code string
		fail bool
	}{{"0", false}, {"12", true}} {
		buf.Reset()
		_, err := testHost(t).run(ctx, "create issue", "", "sh", "-c", "echo 'private-body CV_SERVER_TOKEN=sentinel Cookie: a=crumb' >&2; exit "+tc.code, "private-argument")
		var row map[string]any
		if (err != nil) != tc.fail || json.Unmarshal(buf.Bytes(), &row) != nil || row["duration_ms"] == nil || row["req_id"] != id || row["project"] != "demo" || row["phase"] != "create issue" || (row["err"] != nil) != tc.fail {
			t.Fatalf("wrong diagnosis %v %s", err, buf.String())
		}
		for _, v := range []string{"private-", "sentinel", "crumb"} {
			if strings.Contains(buf.String(), v) {
				t.Fatalf("leaked %s", buf.String())
			}
		}
	}
}
