package obs

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestProcessRedaction(t *testing.T) {
	claim := strings.Repeat("ac", 24)
	for _, component := range []string{"server", "runner", "intake"} {
		var buf bytes.Buffer
		log := New(&buf, component, "rawBasic", "rawFeishu", "rawCV")
		log.With("session", "safeSession").Error("remote failed rawCV", "err", errors.New("remote: refused rawBasic rawFeishu CV_SERVER_TOKEN=unconfigured https://user:pwd@host/private?foo=priv "+claim+"\nCookie: sid=cookie1; other=cookie2"), "cookie", "cookie3", "claim", "credential", "prompt", "sensitive", "duration_ms", 4)
		for _, secret := range []string{"rawCV", "rawBasic", "rawFeishu", "unconfigured", "user:pwd", "priv", claim, "cookie1", "cookie2", "cookie3", "credential", "sensitive"} {
			if strings.Contains(buf.String(), secret) {
				t.Fatalf("leaked %s: %s", secret, buf.String())
			}
		}
		var got map[string]any
		if json.Unmarshal(buf.Bytes(), &got) != nil || got["component"] != component || got["duration_ms"] != float64(4) || got["session"] != "safeSession" || !strings.Contains(got["err"].(string), "refused") {
			t.Fatalf("missing context %s", buf.String())
		}
	}
}

func TestSensitiveParametersAndQuotedHeaders(t *testing.T) {
	var out bytes.Buffer
	New(&out, "server").Warn("remote failure", "url", "/api/items?text=original", "err", errors.New(`send denied {"Cookie":"sid=one; admin=two","X-ClickVibe-Claim":"badclaim"}`), "payload", "private message")
	for _, v := range []string{"original", "sid=one", "admin=two", "badclaim", "private message"} {
		if strings.Contains(out.String(), v) {
			t.Errorf("leak %s in %s", v, out.String())
		}
	}
}
