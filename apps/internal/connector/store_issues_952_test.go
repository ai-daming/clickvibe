package connector

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLegacySingleIssueReadsAsOneAssociation verifies the #952 wave-1
// compatibility rule: a persisted state file written before the many-issue
// association existed (no "issues" key at all) loads and its single legacy
// IssueID binding reads back as exactly one association.
func TestLegacySingleIssueReadsAsOneAssociation(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	st := state{
		Convs: map[string]*conversation{
			"c1": {ID: "c1", Kind: "web", User: "alice", Project: "demo",
				IssueID: "42", IssueURL: "https://example.test/issues/42",
				ProgressCardID: "omj-legacy", DoneMarked: "omj-done",
				Delivery: map[string]bool{"m1": true}, UpdatedAt: now},
		},
		Feishu:   map[string]string{},
		Creates:  map[string]createRecord{},
		Events:   map[string]eventRecord{},
		NextConv: 1,
	}
	raw, err := json.Marshal(&st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e := mustEngine(t, newMockDesk(), nil, dir)
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs["c1"]
	if c == nil {
		t.Fatal("旧状态文件会话未加载")
	}
	// 旧单工单字段保持原样可读。
	if c.IssueID != "42" || c.IssueURL != "https://example.test/issues/42" {
		t.Fatalf("旧绑定字段被改写: %q %q", c.IssueID, c.IssueURL)
	}
	if c.ProgressCardID != "omj-legacy" || c.DoneMarked != "omj-done" {
		t.Fatalf("旧进度/完成字段被改写: %q %q", c.ProgressCardID, c.DoneMarked)
	}
	if !c.Delivery["m1"] {
		t.Fatal("旧交付账本被改写")
	}
	links := c.issueLinks()
	if len(links) != 1 || links[0].ID != "42" || links[0].URL != "https://example.test/issues/42" {
		t.Fatalf("旧单工单应读作一项关联，得到 %#v", links)
	}
	if ids := c.issueIDs(); len(ids) != 1 || ids[0] != "42" {
		t.Fatalf("旧单工单 issueIDs 应为 [42]，得到 %v", ids)
	}
}

// TestLegacyStateFileWithoutIssuesKey loads a raw legacy JSON payload (not
// produced by this build's structs) to prove the new field is optional on
// read.
func TestLegacyStateFileWithoutIssuesKey(t *testing.T) {
	dir := t.TempDir()
	raw := []byte(`{"convs":{"c9":{"id":"c9","kind":"web","user":"bob","project":"demo","issue_id":"7","updated_at":"2024-01-01T00:00:00Z"}},"feishu":{},"creates":{},"events":{},"next_conv":9}`)
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e := mustEngine(t, newMockDesk(), nil, dir)
	e.mu.Lock()
	c := e.st.st.Convs["c9"]
	e.mu.Unlock()
	if c == nil || c.IssueID != "7" {
		t.Fatalf("旧 JSON 会话加载失败: %+v", c)
	}
	if links := c.issueLinks(); len(links) != 1 || links[0].ID != "7" {
		t.Fatalf("旧 JSON 单工单应读作一项关联，得到 %#v", links)
	}
}

// TestAssociateIssueManyAndLegacyCompat covers the append semantics: the
// first association keeps the legacy fields, later ones append without
// touching them, duplicates collapse and an empty conversation binds
// through the legacy path.
func TestAssociateIssueManyAndLegacyCompat(t *testing.T) {
	c := &conversation{ID: "c1"}
	at := time.Unix(1700000000, 0).UTC()
	c.associateIssue("11", "u11", at)
	if c.IssueID != "11" || c.IssueURL != "u11" {
		t.Fatalf("首项关联应写旧字段: %q %q", c.IssueID, c.IssueURL)
	}
	if len(c.Issues) != 0 {
		t.Fatalf("首项关联不应重复写入 issues: %#v", c.Issues)
	}
	c.associateIssue("12", "u12", at)
	if len(c.Issues) != 1 || c.Issues[0].ID != "12" || c.Issues[0].At != at {
		t.Fatalf("追加关联应写入 issues: %#v", c.Issues)
	}
	if c.IssueID != "11" {
		t.Fatalf("追加关联不得改写旧字段: %q", c.IssueID)
	}
	// 重复关联是幂等 no-op。
	c.associateIssue("12", "u12", at)
	c.associateIssue("11", "u11", at)
	links := c.issueLinks()
	if len(links) != 2 || links[0].ID != "11" || links[1].ID != "12" {
		t.Fatalf("关联应去重且按序: %#v", links)
	}
}

// TestAssociationRoundTripPersists verifies a many-issue conversation
// survives a full store save/load cycle with all associations intact and
// legacy fields still first.
func TestAssociationRoundTripPersists(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	e.mu.Lock()
	c := e.st.newConversation("web", "carol", "demo", "")
	c.associateIssue("21", "u21", time.Time{})
	c.associateIssue("22", "u22", time.Time{})
	if err := e.st.save(); err != nil {
		e.mu.Unlock()
		t.Fatalf("save: %v", err)
	}
	e.mu.Unlock()
	e2 := mustEngine(t, newMockDesk(), nil, dir)
	e2.mu.Lock()
	defer e2.mu.Unlock()
	c2 := e2.st.st.Convs[c.ID]
	if c2 == nil {
		t.Fatal("重启后会话丢失")
	}
	if c2.IssueID != "21" || len(c2.Issues) != 1 || c2.Issues[0].ID != "22" {
		t.Fatalf("重启后关联不完整: legacy=%q issues=%#v", c2.IssueID, c2.Issues)
	}
	ids := c2.issueIDs()
	if len(ids) != 2 || ids[0] != "21" || ids[1] != "22" {
		t.Fatalf("重启后 issueIDs 应为 [21 22]，得到 %v", ids)
	}
}
