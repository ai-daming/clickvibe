package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// 真实 HTTP 入口的归档行为：旧格式状态启动即归档、列表/详情/附件下载、
// 跨用户 403、缺失索引或坏包不删附件、跨会话包错配被拒绝。

func mustHandler(t *testing.T, dir string) *Handler {
	t.Helper()
	cfg := testIntake(t, draftScript("先确认一个问题？"))
	cfg.DataDir = dir
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	h, err := New(newMockDesk(), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h
}

// webTalk 以控制台真实用户身份发起一次带附件的讨论，返回会话 ID。
func webTalk(t *testing.T, e *Engine, user string, files []Attachment) string {
	t.Helper()
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: user, Text: "需求", Attachments: files})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	return turn.ConversationID
}

// ageAndArchive 将会话拨到指定空闲时长并触发归档维护。
func ageAndArchive(t *testing.T, e *Engine, id string, idle time.Duration) {
	t.Helper()
	e.mu.Lock()
	e.st.st.Convs[id].UpdatedAt = e.st.now().Add(-idle)
	sealed, failed := e.st.sweepArchive(e.st.queueWaiting())
	e.st.save()
	e.mu.Unlock()
	if len(sealed) == 0 || len(failed) != 0 {
		t.Fatalf("应归档且无失败: sealed=%v failed=%v", sealed, failed)
	}
}

func TestArchiveHTTPListDetailAndDownload(t *testing.T) {
	dir := t.TempDir()
	h := mustHandler(t, dir)
	files := []Attachment{att("shot.png")}
	e := h.eng
	id := webTalk(t, e, "web:basic:alice", files)
	e.mu.Lock()
	c := e.st.st.Convs[id]
	if err := e.registerMaterialsLocked(id, files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	if err := e.writeMaterialFiles(files); err != nil {
		e.mu.Unlock()
		t.Fatalf("write: %v", err)
	}
	c.Messages[0].Attachments = []Attachment{files[0]}
	e.st.save()
	e.mu.Unlock()
	e.mu.Lock()
	e.st.st.Convs[id].UpdatedAt = e.st.now().Add(-91 * 24 * time.Hour) // 旧格式且已闲置
	e.st.save()
	e.mu.Unlock()

	// 重启：旧格式（未归档）状态在加载成功后即被归档维护覆盖。
	h2 := mustHandler(t, dir)
	e2 := h2.eng
	if c := convState(e2, id); c.Archived == nil {
		t.Fatal("旧格式状态应在启动时归档")
	}
	if _, err := os.Stat(matPath(e2, files[0].ID)); err != nil {
		t.Fatalf("归档不得删除附件文件: %v", err)
	}

	get := func(user, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", path, nil)
		req.SetBasicAuth(user, "pw")
		h2.ServeHTTP(rec, req)
		return rec
	}
	// 列表显示已归档标记。
	rec := get("alice", "/api/conversations")
	if rec.Code != 200 {
		t.Fatalf("列表: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Conversations []ConvView `json:"conversations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("列表解析: %v", err)
	}
	var view *ConvView
	for i := range list.Conversations {
		if list.Conversations[i].ID == id {
			view = &list.Conversations[i]
		}
	}
	if view == nil || view.ArchivedAt.IsZero() {
		t.Fatalf("列表应标记已归档: %+v", view)
	}
	// 详情按需校验恢复，ArchivedAt 仍可见，内容完整。
	rec = get("alice", "/api/conversations/"+id)
	if rec.Code != 200 {
		t.Fatalf("详情: %d %s", rec.Code, rec.Body.String())
	}
	var detail ConvView
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("详情解析: %v", err)
	}
	if detail.ArchivedAt.IsZero() || len(detail.Messages) == 0 || detail.Messages[0].Text != "需求" {
		t.Fatalf("详情应含归档标记与恢复内容: archived=%v msgs=%d", detail.ArchivedAt, len(detail.Messages))
	}
	// 下载与详情是只读操作：归档真实字节与归档时间不得改变。
	e2.mu.Lock()
	sealed := e2.st.st.Convs[id]
	archivedBytes := append([]byte(nil), sealed.Archived...)
	archivedAt := sealed.ArchivedAt
	e2.mu.Unlock()
	// 附件下载返回原始内容。
	rec = get("alice", "/api/conversations/"+id+"/materials/"+files[0].ID)
	if rec.Code != 200 || rec.Body.String() != string(testPNG) {
		t.Fatalf("附件下载: %d %d 字节", rec.Code, rec.Body.Len())
	}
	if rec = get("alice", "/api/conversations/"+id); rec.Code != 200 || len(bytes.TrimSpace(rec.Body.Bytes())) == 0 {
		t.Fatalf("下载后详情: %d %s", rec.Code, rec.Body.String())
	}
	e2.mu.Lock()
	after := e2.st.st.Convs[id]
	unchanged := after.Archived != nil && bytes.Equal(after.Archived, archivedBytes) && after.ArchivedAt.Equal(archivedAt) && len(after.Messages) == 0
	e2.mu.Unlock()
	if !unchanged {
		t.Fatal("只读查看与下载后归档原字节、归档时间必须保持不变且无在线消息")
	}
	// 跨用户 403。
	if rec := get("bob", "/api/conversations/"+id); rec.Code != 403 {
		t.Fatalf("跨用户应 403，得到 %d", rec.Code)
	}
	if rec := get("bob", "/api/conversations/"+id+"/materials/"+files[0].ID); rec.Code != 403 {
		t.Fatalf("跨用户附件应 403，得到 %d", rec.Code)
	}
}

func TestArchiveSkipsConfirmsAndQueueWaiting(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	day := 91 * 24 * time.Hour
	e.mu.Lock()
	defer e.mu.Unlock()
	withConfirms := e.st.newConversation("web", "alice", "demo", "")
	withConfirms.Messages = []message{{At: e.st.now(), Role: "user", Text: "需求"}}
	withConfirms.Confirms[1] = confirmRecord{IssueID: "demo-1", At: e.st.now()}
	withConfirms.UpdatedAt = e.st.now().Add(-day)
	queued := e.st.newConversation("feishu", "fs-uQ", "demo", "chatQ")
	queued.Messages = []message{{At: e.st.now(), Role: "user", Text: "群消息"}}
	queued.UpdatedAt = e.st.now().Add(-day)
	e.st.st.Queue = append(e.st.st.Queue, fsJob{Project: "demo", Chat: "chatQ", Who: "fs-uQ", Text: "待处理"})
	e.st.evict()
	if c := e.st.st.Convs[withConfirms.ID]; c.Archived != nil {
		t.Fatal("含确认记录的会话不应归档")
	}
	if c := e.st.st.Convs[queued.ID]; c.Archived != nil {
		t.Fatal("队列等待回调的会话不应归档")
	}
}

func TestArchiveCrossConversationSwapRejected(t *testing.T) {
	e := mustEngine(t, newMockDesk(), draftScript("问？"), t.TempDir())
	idA := webTalk(t, e, "web:basic:alice", nil)
	idB := webTalk(t, e, "web:basic:alice", nil)
	ageAndArchive(t, e, idA, 91*24*time.Hour)
	ageAndArchive(t, e, idB, 91*24*time.Hour)
	e.mu.Lock()
	a := e.st.st.Convs[idA]
	b := e.st.st.Convs[idB]
	b.Archived = a.Archived // 模拟归档包被调换
	e.mu.Unlock()
	_, err := e.Conversation("web:basic:alice", idB)
	if err == nil || !strings.Contains(err.Error(), "身份不符") {
		t.Fatalf("跨会话包错配必须被拒绝: %v", err)
	}
	if c := convState(e, idB); c.Archived == nil {
		t.Fatal("错配归档必须原样保留")
	}
}

func TestBadArchivePausesMaterialDeletion(t *testing.T) {
	e := mustEngine(t, newMockDesk(), draftScript("问？"), t.TempDir())
	files := []Attachment{att("keep.png")}
	id := webTalk(t, e, "web:basic:alice", nil)
	e.mu.Lock()
	c := e.st.st.Convs[id]
	if err := e.registerMaterialsLocked(id, files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	if err := e.writeMaterialFiles(files); err != nil {
		e.mu.Unlock()
		t.Fatalf("write: %v", err)
	}
	c.Messages[0].Attachments = []Attachment{files[0]}
	e.st.save()
	e.mu.Unlock()
	ageAndArchive(t, e, id, 91*24*time.Hour)
	matID := files[0].ID

	e.mu.Lock()
	rec := e.st.st.Materials[matID]
	rec.ClearAt = e.st.now().Add(-8 * 24 * time.Hour)
	e.st.st.Materials[matID] = rec
	e.st.committedClears[matID] = rec.ClearAt
	c.ArchivedRefs = nil // 缺失索引
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Stat(matPath(e, matID)); err != nil {
		t.Fatalf("缺失索引时不得删除附件: %v", err)
	}

	e.mu.Lock()
	c.Archived[len(c.Archived)-1] ^= 0xff // 坏包（索引同样视为不可信，置空）
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Stat(matPath(e, matID)); err != nil {
		t.Fatal("坏包时不得删除附件")
	}

	e.mu.Lock()
	// 修复：重新封装与索引一致、且不再引用该附件的归档，核验通过后回收。
	seal, err := sealArchive(archivePayload{
		Messages: []message{{At: e.st.now(), Role: "user", Text: "需求"}},
		ID:       c.ID, Kind: c.Kind, User: c.User, Project: c.Project, Chat: c.Chat,
	})
	if err != nil {
		e.mu.Unlock()
		t.Fatalf("seal: %v", err)
	}
	c.Archived = seal
	c.ArchivedRefs = nil
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Stat(matPath(e, matID)); !os.IsNotExist(err) {
		t.Fatalf("核验通过后应回收无引用附件: %v", err)
	}
}
