package github

import (
	"context"
	"strings"
	"testing"
)

func TestNativeDependencies(t *testing.T) {
	const list = "api --paginate repos/acme/demo/issues/7/dependencies/blocked_by"
	const read = "api repos/acme/demo/issues/8"
	const post = "api -X POST repos/acme/demo/issues/7/dependencies/blocked_by -F issue_id=90001"
	const dep8 = `[{"state":"closed","number":8,"repository_url":"https://api.github.com/repos/acme/demo"}]`
	const data = `{"number":8,"id":90001}`
	for _, tc := range []struct {
		name    string
		rules   []fakeRule
		wantErr string
	}{
		{"lost response", []fakeRule{{"@1:" + list, "0", "[]", ""}, {list, "0", "[]" + dep8, ""}, {read, "0", data, ""}, {post, "1", "", "connection reset"}}, ""},
		{"existing", []fakeRule{{list, "0", "[]" + dep8, ""}}, ""},
		{"bad list", []fakeRule{{list, "0", "null", ""}}, "null"},
		{"pull", []fakeRule{{list, "0", "[]", ""}, {read, "0", `{"number":8,"id":9,"pull_request":{}}`, ""}}, "issue"},
		{"unconfirmed", []fakeRule{{list, "0", "[]", ""}, {read, "0", data, ""}, {post, "0", "{}", ""}}, "confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeBin(t, tc.rules...)
			h := testHost(t)
			err := h.SyncIssueDependencies(context.Background(), "7", []string{"acme/demo#8"}, "r", true)
			if tc.name == "lost response" && !hasCall(t, post) {
				t.Fatalf("missing write: %v", logLines(t))
			}
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestNativeDependenciesCrossRepository(t *testing.T) {
	const list = "api --paginate repos/acme/demo/issues/7/dependencies/blocked_by"
	const post = "api -X POST repos/acme/demo/issues/7/dependencies/blocked_by -F issue_id=90002"
	const linked = `[{"state":"open","number":9,"repository_url":"https://api.github.com/repos/other/lib"}]`
	for _, test := range []string{"write", "stale authorization", "unexpected blocker"} {
		t.Run(test, func(t *testing.T) {
			initial := "[]"
			if test == "unexpected blocker" {
				initial = strings.Replace(linked, "other/lib", "wrong/lib", 1)
			}
			fakeBin(t, fakeRule{"@1:" + list, "0", initial, ""}, fakeRule{list, "0", linked, ""}, fakeRule{"api repos/other/lib/issues/9", "0", `{"number":9,"id":90002}`, ""}, fakeRule{post, "0", "{}", ""})
			gate := &stubGate{refuse: test == "stale authorization"}
			err := testHost(t).SyncIssueDependencies(gateCtx(t, gate), "7", []string{"other/lib#9"}, "request", true)
			if (err == nil) != (test == "write") || hasCall(t, post) != (test == "write") {
				t.Fatalf("err=%v calls=%v", err, logLines(t))
			}
		})
	}
}
