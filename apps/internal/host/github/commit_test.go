package github

import (
	"strings"
	"testing"
)

func TestFetchCommitPinnedObject(t *testing.T) {
	sha := strings.Repeat("a", 40)
	cmd := "fetch --no-tags --no-write-fetch-head origin " + sha
	fakeBin(t, fakeRule{"@1:" + cmd + "*", "128", "", "fatal: unavailable"}, fakeRule{cmd + "*", "0", "", ""})
	h := testHost(t)
	if err := h.FetchCommit(t.Context(), "--all"); err == nil || hasCall(t, "fetch") {
		t.Fatal("invalid commit reached git")
	}
	if err := h.FetchCommit(t.Context(), sha); err == nil || !strings.Contains(err.Error(), "fetch PR head") {
		t.Fatal(err)
	}
	if err := h.FetchCommit(t.Context(), sha); err != nil || !hasCall(t, cmd) {
		t.Fatal(err)
	}
}
