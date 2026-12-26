package connector

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 真实启动/定期归档 sweep 的题名保留：未绑定 web 会话归档清空 messages/drafts
// 后，列表按归档前既有题名规则找回对话；旧归档与坏包保持「已归档会话」兜底，
// 正文与附件不进列表，轮询不反复解包。

func TestArchiveTitleCapturedAtSeal(t *testing.T) {
	dir := t.TempDir()
	h := mustHandler(t, dir)
	e := h.eng
	id := webTalk(t, e, "web:basic:alice", nil)
	e.mu.Lock()
	e.st.st.Convs[id].Messages[0].Text = "帮我看看登录页记住我的问题。然后顺便整理一下材料清单，这一段不该出现在列表里。"
	e.st.st.Convs[id].UpdatedAt = e.st.now().Add(-archiveIdleAfter - time.Minute)
	sealed, failed := e.st.sweepArchive(e.st.queueWaiting())
	e.st.save()
	c := e.st.st.Convs[id]
	e.mu.Unlock()
	if len(sealed) != 1 || len(failed) != 0 {
		t.Fatalf("应归档且无失败: sealed=%v failed=%v", sealed, failed)
	}
	if c.ArchiveTitle != "帮我看看登录页记住我的问题。" {
		t.Fatalf("归档题名应为首句, got %q", c.ArchiveTitle)
	}
	if len(c.Messages) != 0 || len(c.Drafts) != 0 {
		t.Fatalf("归档后应清空 messages/drafts: %d %d", len(c.Messages), len(c.Drafts))
	}
	// 列表快照只带界定的题名，不带正文。
	for _, v := range e.Conversations("web:basic:alice") {
		if v.ID != id {
			continue
		}
		if v.ArchiveTitle != "帮我看看登录页记住我的问题。" {
			t.Fatalf("列表应带归档题名, got %q", v.ArchiveTitle)
		}
		if len(v.Messages) != 0 || len(v.Drafts) != 0 {
			t.Fatalf("列表不应暴露归档正文: %v", v.Messages)
		}
		raw, _ := json.Marshal(v)
		if strings.Contains(string(raw), "整理一下材料清单") {
			t.Fatalf("列表泄漏归档正文")
		}
	}
	// 其他用户看不到该会话。
	if got := e.Conversations("web:basic:mallory"); len(got) != 0 {
		t.Fatalf("跨用户隔离失效: %v", got)
	}
}

func TestArchiveTitleRule(t *testing.T) {
	long := strings.Repeat("长", 50) + "。尾随"
	got := archiveTitleOf([]message{{Role: "assistant", Text: "助手先说。"}, {Role: "user", Text: long}})
	if got != strings.Repeat("长", 42)+"…" {
		t.Fatalf("超长首句应截断到 42 字加省略号, got %q", got)
	}
	if got := archiveTitleOf([]message{{Role: "user", Text: "  多   空白\n合并？"}}); got != "多 空白 合并？" {
		t.Fatalf("空白应折叠, got %q", got)
	}
	if got := archiveTitleOf([]message{{Role: "user", Text: "   "}}); got != "" {
		t.Fatalf("纯空白用户消息不应产生题名, got %q", got)
	}
	if got := archiveTitleOf(nil); got != "" {
		t.Fatalf("无消息应无题名, got %q", got)
	}
	// emoji 按 Web 规则的 UTF-16 单位计（每个 2 单位），边界处整字符截断。
	emojiTitle := strings.Repeat("长", 20) + strings.Repeat("\U0001F600", 12) // 20+24=44 单位
	want := strings.Repeat("长", 20) + strings.Repeat("\U0001F600", 11) + "…" // 42 单位
	if got := archiveTitleOf([]message{{Role: "user", Text: emojiTitle}}); got != want {
		t.Fatalf("emoji 边界应按 UTF-16 单位整字符截断, got %q", got)
	}
}

// 旧归档没有 archive_title 元数据：列表保持原兜底，不解包也不改写归档。
func TestLegacyArchiveWithoutTitleKeepsFallback(t *testing.T) {
	dir := t.TempDir()
	h := mustHandler(t, dir)
	e := h.eng
	id := webTalk(t, e, "web:basic:alice", nil)
	e.mu.Lock()
	c := e.st.st.Convs[id]
	p := archivePayload{ID: c.ID, Kind: c.Kind, User: c.User, Project: c.Project,
		Messages: []message{{At: time.Now(), Role: "user", Text: "旧归档里的正文"}}, NextVersion: 1}
	seal, err := sealArchive(p)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	c.Archived, c.ArchivedAt = seal, time.Now()
	c.Messages, c.Drafts, c.Pending = nil, nil, nil
	c.ArchiveTitle = "" // 旧格式状态文件里没有该字段
	e.mu.Unlock()
	views := e.Conversations("web:basic:alice")
	if len(views) != 1 || views[0].ArchiveTitle != "" || len(views[0].Messages) != 0 {
		t.Fatalf("旧归档应无题名且不暴露正文: %+v", views)
	}
}

// 坏包不解包：列表照常返回身份与题名元数据，归档保持原位。
func TestCorruptArchiveListKeepsTitleMetadata(t *testing.T) {
	dir := t.TempDir()
	h := mustHandler(t, dir)
	e := h.eng
	id := webTalk(t, e, "web:basic:alice", nil)
	e.mu.Lock()
	c := e.st.st.Convs[id]
	c.Archived, c.ArchivedAt = []byte("CVA1junk"), time.Now()
	c.Messages, c.Drafts, c.Pending = nil, nil, nil
	c.ArchiveTitle = "损坏前的题名"
	e.mu.Unlock()
	views := e.Conversations("web:basic:alice")
	if len(views) != 1 || views[0].ArchiveTitle != "损坏前的题名" || len(views[0].Messages) != 0 {
		t.Fatalf("坏包列表应保持元数据兜底: %+v", views)
	}
}

// 旧格式但可读的真实归档：启动维护一次性有界回填题名元数据并落盘；
// 损坏或身份不符不回填，列表保持兜底。
func TestStartupBackfillLegacyArchiveTitle(t *testing.T) {
	dir := t.TempDir()
	h := mustHandler(t, dir)
	e := h.eng
	id := webTalk(t, e, "web:basic:alice", nil)
	e.mu.Lock()
	c := e.st.st.Convs[id]
	p := archivePayload{ID: c.ID, Kind: c.Kind, User: c.User, Project: c.Project,
		Messages: []message{{At: time.Now(), Role: "user", Text: "旧归档里的正文。后面的句子不算题名。"}}, NextVersion: 1}
	seal, err := sealArchive(p)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	c.Archived, c.ArchivedAt = seal, time.Now()
	c.Messages, c.Drafts, c.Pending = nil, nil, nil
	c.ArchiveTitle = ""
	e.st.save()
	e.mu.Unlock()

	// 重新打开：启动维护回填题名并持久化。
	h2 := mustHandler(t, dir)
	view := h2.eng.Conversations("web:basic:alice")
	if len(view) != 1 || view[0].ArchiveTitle != "旧归档里的正文。" || len(view[0].Messages) != 0 {
		t.Fatalf("启动后应回填旧归档题名: %+v", view)
	}
	h2.eng.mu.Lock()
	persisted := h2.eng.st.st.Convs[id].ArchiveTitle
	h2.eng.mu.Unlock()
	if persisted != "旧归档里的正文。" {
		t.Fatalf("回填题名应落盘, got %q", persisted)
	}

	// 损坏归档与跨会话身份不符的归档不回填：用户/项目隔离保持，列表兜底。
	h2.eng.mu.Lock()
	bad := h2.eng.st.st.Convs[id]
	bad.ArchiveTitle = ""
	swap := archivePayload{ID: bad.ID, Kind: bad.Kind, User: "other", Project: "demo",
		Messages: []message{{At: time.Now(), Role: "user", Text: "别人的正文。"}}}
	swapSeal, err := sealArchive(swap)
	if err != nil {
		t.Fatalf("seal swap: %v", err)
	}
	bad.Archived = swapSeal
	h2.eng.st.save()
	h2.eng.mu.Unlock()
	h3 := mustHandler(t, dir)
	h3.eng.mu.Lock()
	got := h3.eng.st.st.Convs[id]
	h3.eng.mu.Unlock()
	if got.ArchiveTitle != "" {
		t.Fatalf("身份不符的归档不应回填题名, got %q", got.ArchiveTitle)
	}
	view = h3.eng.Conversations("web:basic:alice")
	if len(view) != 1 || view[0].ArchiveTitle != "" || len(view[0].Messages) != 0 {
		t.Fatalf("身份不符应保持兜底且不泄漏他人正文: %+v", view)
	}
}
