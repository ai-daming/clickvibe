package modeltools

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestSteeringEntryIsInternal(t *testing.T) {
	var confirmed string
	h := Handler{Steer: func() (string, string) { return "1", "hello there" }, Confirm: func(id string) { confirmed = id }}
	post := func(body string) (int, string) {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	code, out := post(`{"jsonrpc":"2.0","id":1,"method":"clickvibe/steer/take"}`)
	if code != 200 || !strings.Contains(out, `"id":"1"`) || !strings.Contains(out, "hello there") {
		t.Fatal(code, out)
	}
	code, out = post(`{"jsonrpc":"2.0","id":2,"method":"clickvibe/steer/confirm","params":{"id":"1"}}`)
	if code != 200 || confirmed != "1" || strings.Contains(out, "error") {
		t.Fatal(code, out, confirmed)
	}
	h2 := Handler{}
	r := httptest.NewRequest("POST", "/", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"clickvibe/steer/take"}`))
	w := httptest.NewRecorder()
	h2.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "-32601") {
		t.Fatal(w.Body.String())
	}
}

func TestPiSteeringAdvertise(t *testing.T) {
	h := Handler{Steer: func() (string, string) { return "", "" }}
	dir := t.TempDir()
	args, env, _, cleanup, err := h.advertise([]string{"pi", "-p"}, dir, "http://127.0.0.1:1/mcp/t")
	defer cleanup()
	if err != nil || !slices.Contains(env, "CLICKVIBE_STEER=1") {
		t.Fatal(args, env, err)
	}
	_, env2, _, cleanup2, err := h.advertise([]string{"codex", "exec"}, dir, "http://127.0.0.1:1/mcp/t")
	defer cleanup2()
	if err != nil || len(env2) != 0 {
		t.Fatal(env2, err)
	}
}
