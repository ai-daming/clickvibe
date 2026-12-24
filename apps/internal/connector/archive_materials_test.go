package connector

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// AC3/AC4: conversation compression after 90 idle days, on-demand validated
// restore, and per-data-dir material reclamation only after every valid
// reference has been gone for 7 confirmed days.

var testPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
	0x0d, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
}

func att(name string) Attachment {
	return Attachment{Name: name, ContentType: "image/png", Data: testPNG, Size: len(testPNG)}
}

// idleConv talks once, then ages the conversation to the given idle duration.
func idleConv(t *testing.T, e *Engine, idle time.Duration) string {
	t.Helper()
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("talk: %v", err)
	}
	e.mu.Lock()
	e.st.st.Convs[turn.ConversationID].UpdatedAt = e.st.now().Add(-idle)
	e.st.evict()
	e.mu.Unlock()
	return turn.ConversationID
}

func archived(id string) func(*conversation) bool {
	return func(c *conversation) bool { return c.ID == id && c.Archived != nil }
}

func convState(e *Engine, id string) *conversation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.st.st.Convs[id]
}

// fsOwnedConv creates a Feishu conversation fixture with trusted bot
// attribution recorded, like every conversation a live engine opens. A
// conversation without it is unattributable and must stay unroutable.
func fsOwnedConv(e *Engine, user, project, chat string) *conversation {
	c := e.st.newConversation("feishu", user, project, chat)
	c.Bot = e.cfg.Feishu.AppID
	return c
}

func TestArchiveIdleBoundaryAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), draftScript("先确认一个问题？"), dir)
	young := idleConv(t, e, 89*24*time.Hour)
	old := idleConv(t, e, 90*24*time.Hour)

	if c := convState(e, young); c.Archived != nil || len(c.Messages) == 0 {
		t.Fatalf("89 天不应归档: archived=%v", c.Archived != nil)
	}
	c := convState(e, old)
	if c.Archived == nil {
		t.Fatal("满 90 天空闲应归档")
	}
	if len(c.Messages) != 0 || len(c.Drafts) != 0 || c.ArchivedAt.IsZero() {
		t.Fatalf("归档后消息应清空且记录归档时间: %v %v", len(c.Messages), c.ArchivedAt)
	}
	// 列表显示已归档但不恢复在线内容。
	views := e.Conversations("alice")
	for _, v := range views {
		if v.ID == old && v.ArchivedAt.IsZero() {
			t.Fatal("列表视图应标记已归档")
		}
	}
	// 详情按需校验恢复，往返内容一致；只读查看在浅拷贝上恢复，真实归档原样保留。
	archivedBytes := append([]byte(nil), c.Archived...)
	archivedAt := c.ArchivedAt
	view, err := e.Conversation("alice", old)
	if err != nil {
		t.Fatalf("恢复: %v", err)
	}
	if len(view.Messages) == 0 || view.Messages[0].Text != "需求" {
		t.Fatalf("恢复内容不符: %+v", view.Messages)
	}
	if view.ArchivedAt.IsZero() {
		t.Fatal("只读查看仍应有归档标识")
	}
	if c := convState(e, old); c.Archived == nil || !bytes.Equal(c.Archived, archivedBytes) || !c.ArchivedAt.Equal(archivedAt) || len(c.Messages) != 0 || len(c.Drafts) != 0 {
		t.Fatal("只读查看必须保留归档原字节与归档时间，且不产生在线内容")
	}
	// 读取后的无关业务保存不得让归档消失或膨胀。
	e.mu.Lock()
	if err := e.st.save(); err != nil {
		e.mu.Unlock()
		t.Fatalf("save: %v", err)
	}
	e.mu.Unlock()
	if c := convState(e, old); c.Archived == nil || !bytes.Equal(c.Archived, archivedBytes) || !c.ArchivedAt.Equal(archivedAt) || len(c.Messages) != 0 {
		t.Fatal("读取后无关 save 必须保留归档原字节与归档时间")
	}
	// 幂等记录（Confirms 场景）保留：归档前后 Confirmable 等身份字段仍在。
	// 重启后归档负载仍可恢复，真实写入继续走原地解档。
	e2 := mustEngine(t, newMockDesk(), draftScript("再问一个？"), dir)
	if c := convState(e2, old); c.Archived == nil || !bytes.Equal(c.Archived, archivedBytes) {
		t.Fatal("重启后归档负载应保留")
	}
	view, err = e2.Conversation("alice", old)
	if err != nil || len(view.Messages) == 0 {
		t.Fatalf("重启后恢复失败: %v", err)
	}
	turn, err := e2.Talk(context.Background(), TalkInput{ConversationID: old, Project: "demo", User: "alice", Text: "继续"})
	if err != nil || turn.ConversationID != old {
		t.Fatalf("归档会话写恢复必须延续原会话: %v", err)
	}
	if c := convState(e2, old); c.Archived != nil || len(c.Messages) < 2 {
		t.Fatal("真实写入应原地解档并追加消息")
	}
}

func TestArchiveSkipsProtectedConversations(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	// 未传 attachments 的 busy/confirming/pending/bound 保护。
	day := 91 * 24 * time.Hour
	e.mu.Lock()
	defer e.mu.Unlock()
	mk := func(mut func(*conversation)) string {
		c := e.st.newConversation("web", "alice", "demo", "")
		c.Messages = []message{{At: e.st.now(), Role: "user", Text: "需求"}}
		c.UpdatedAt = e.st.now().Add(-day)
		mut(c)
		return c.ID
	}
	bound := mk(func(c *conversation) { c.IssueID = "demo-1" })
	pending := mk(func(c *conversation) { c.Pending = &draft{Version: 1, Title: "t", Body: "b"} })
	busyC := mk(func(c *conversation) { c.busy = true })
	confirming := mk(func(c *conversation) { c.confirming = make(chan struct{}) })
	unknown := mk(func(c *conversation) { c.UpdatedAt = time.Time{} })
	development := mk(func(c *conversation) { c.Kind = "development" })
	e.st.evict()
	for id, why := range map[string]string{bound: "绑定", pending: "待处理", busyC: "busy", confirming: "confirming", unknown: "未知时间", development: "development"} {
		if c := e.st.st.Convs[id]; c != nil && c.Archived != nil {
			t.Fatalf("%s会话不应归档", why)
		}
	}
}

func TestEvictNeverDropsArchivedConversations(t *testing.T) {
	e := mustEngine(t, newMockDesk(), draftScript("问？"), t.TempDir())
	id := idleConv(t, e, 91*24*time.Hour)
	if c := convState(e, id); c.Archived == nil {
		t.Fatal("前置：应已归档")
	}
	e.mu.Lock()
	for i := 0; i < maxConvs+10; i++ {
		e.st.newConversation("web", "alice", "demo", "")
	}
	e.st.evict()
	e.mu.Unlock()
	if convState(e, id) == nil {
		t.Fatal("归档会话不得被淘汰")
	}
}

func TestTalkOnArchivedRestoresSameConversation(t *testing.T) {
	e := mustEngine(t, newMockDesk(), draftScript("再问一个？"), t.TempDir())
	id := idleConv(t, e, 91*24*time.Hour)
	turn, err := e.Talk(context.Background(), TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "继续"})
	if err != nil {
		t.Fatalf("归档会话继续对话: %v", err)
	}
	if turn.ConversationID != id {
		t.Fatalf("必须延续原会话，得到 %s", turn.ConversationID)
	}
	if c := convState(e, id); c.Archived != nil || len(c.Messages) < 2 {
		t.Fatal("恢复后应可继续追加消息")
	}
}

func TestFeishuArchivedKeepsRoutingAndIdentity(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	e.mu.Lock()
	c := fsOwnedConv(e, "fs-u1", "demo", "chat1")
	c.Root = "om_root"
	c.Messages = []message{{At: e.st.now(), Role: "user", Text: "群消息"}}
	c.UpdatedAt = e.st.now().Add(-91 * 24 * time.Hour)
	e.st.evict()
	if c.Archived == nil {
		e.mu.Unlock()
		t.Fatal("飞书会话应归档")
	}
	e.mu.Unlock()
	// 索引仍在，路由到同一会话。
	v, ok := e.ConversationByFeishu("chat1", "fs-u1")
	if !ok || v.ArchivedAt.IsZero() {
		t.Fatalf("已归档飞书会话应可见并标记: %v %v", ok, v)
	}
	_, err := e.TalkByFeishu(context.Background(), FeishuRef{Chat: "chat1"}, "fs-u1", "新消息")
	if err == nil || !strings.Contains(err.Error(), "讨论未启用") {
		t.Fatalf("期望讨论未启用错误，得到 %v", err)
	}
	if c := convState(e, c.ID); c.Archived != nil || c.ID == "" || len(c.Messages) != 1 {
		t.Fatal("按需恢复应回到原会话，消息保留")
	}
}

func TestCorruptArchiveReportedAndKept(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), draftScript("问？"), dir)
	id := idleConv(t, e, 91*24*time.Hour)
	// 持久化损坏的归档负载，模拟磁盘损坏后重启。
	e.mu.Lock()
	c := e.st.st.Convs[id]
	c.Archived[len(c.Archived)-1] ^= 0xff
	e.st.save()
	e.mu.Unlock()
	e2 := mustEngine(t, newMockDesk(), nil, dir)
	if _, err := e2.Conversation("alice", id); err == nil || !strings.Contains(err.Error(), "归档损坏") {
		t.Fatalf("损坏必须明确报错，得到 %v", err)
	}
	if c := convState(e2, id); c == nil || c.Archived == nil {
		t.Fatal("损坏时必须保留归档负载，不得清空或新建会话")
	}
	// 后续对话同样被拒绝且不新建会话。
	if _, err := e2.Talk(context.Background(), TalkInput{ConversationID: id, Project: "demo", User: "alice", Text: "继续"}); err == nil || !strings.Contains(err.Error(), "归档损坏") {
		t.Fatalf("对话入口也应报归档损坏: %v", err)
	}
	if convState(e2, id) == nil {
		t.Fatal("不得新建会话替代")
	}
	// 权限失败与归档损坏可区分。
	if _, err := e2.Conversation("bob", id); err == nil || strings.Contains(err.Error(), "归档损坏") || !strings.Contains(err.Error(), "无权") {
		t.Fatalf("权限失败应有独立报错: %v", err)
	}
}

func TestArchivedMaterialDownloadRestoresReference(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), draftScript("问？"), dir)
	id := idleConv(t, e, 0)
	files := []Attachment{att("shot.png")}
	e.mu.Lock()
	c := e.st.st.Convs[id]
	if err := e.registerMaterialsLocked("c0", files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	if err := e.writeMaterialFiles(files); err != nil {
		e.mu.Unlock()
		t.Fatalf("write: %v", err)
	}
	att1 := files[0] // slice[0] 回填 ID
	c.Messages[0].Attachments = []Attachment{att1}
	e.st.save()
	e.mu.Unlock()
	// 归档（保留附件引用）后，下载入口先鉴权再恢复并读到字节。
	e.mu.Lock()
	c.UpdatedAt = e.st.now().Add(-91 * 24 * time.Hour)
	e.st.evict()
	if len(c.ArchivedRefs) != 1 {
		e.mu.Unlock()
		t.Fatalf("归档必须保留附件引用: %v", c.ArchivedRefs)
	}
	e.mu.Unlock()
	if _, err := e.Conversation("bob", id); err == nil {
		t.Fatal("他人下载必须先鉴权失败")
	}
	view, err := e.Conversation("alice", id)
	if err != nil || len(view.Messages[0].Attachments) != 1 {
		t.Fatalf("归档会话恢复后应保留附件引用: %v", err)
	}
	b, err := e.readFile(view.Messages[0].Attachments[0])
	if err != nil || !bytes.Equal(b, testPNG) {
		t.Fatalf("归档后附件下载往返失败: %v", err)
	}
}

// ---- AC4: material reclamation ----

func writeAttached(t *testing.T, e *Engine, n int) []string {
	t.Helper()
	var ids []string
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := 0; i < n; i++ {
		files := []Attachment{att("f.png")}
		if err := e.registerMaterialsLocked("c0", files); err != nil {
			t.Fatalf("register: %v", err)
		}
		if err := e.writeMaterialFiles(files); err != nil {
			t.Fatalf("write: %v", err)
		}
		ids = append(ids, files[0].ID) // slice[0] 回填 ID
	}
	return ids
}

func matPath(e *Engine, id string) string {
	return filepath.Join(e.cfg.DataDir, "materials", id)
}

func sweepMats(t *testing.T, e *Engine) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.st.sweepMaterials(); err != nil {
		t.Fatalf("sweepMaterials: %v", err)
	}
}

func advance(e *Engine, d time.Duration) {
	e.mu.Lock()
	base := e.st.now()
	e.st.now = func() time.Time { return base.Add(d) }
	e.mu.Unlock()
}

func TestMaterialReclaimLifecycle(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	ids := writeAttached(t, e, 1)
	id := ids[0]
	// 两个引用：一条消息 + 归档引用场景先不做，用两条消息共享同一 ID。
	e.mu.Lock()
	c := e.st.newConversation("web", "alice", "demo", "")
	a := Attachment{ID: id, Size: len(testPNG)}
	c.Messages = []message{{At: e.st.now(), Role: "user"}, {At: e.st.now(), Role: "user", Attachments: []Attachment{a}}}
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, id)); err != nil {
		t.Fatalf("有引用时必须保留: %v", err)
	}
	// 裁剪掉引用消息：解除当天只登记，不删除。
	e.mu.Lock()
	e.st.st.Convs[c.ID].Messages = e.st.st.Convs[c.ID].Messages[:1]
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, id)); err != nil {
		t.Fatalf("确认未引用满 7 天前不得删除: %v", err)
	}
	var clearAt time.Time
	e.mu.Lock()
	clearAt = e.st.st.Materials[id].ClearAt
	e.mu.Unlock()
	if clearAt.IsZero() {
		t.Fatal("首次确认无引用必须持久化时间")
	}
	// 文件 mtime 刷新不能替代解除时刻：touch 文件后推进 6 天仍保留。
	if err := os.Chtimes(matPath(e, id), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	advance(e, 6*24*time.Hour)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, id)); err != nil {
		t.Fatal("不满 7 天不得删除")
	}
	// 重新引用清零。
	e.mu.Lock()
	e.st.st.Convs[c.ID].Messages = append(e.st.st.Convs[c.ID].Messages, message{At: e.st.now(), Role: "user", Attachments: []Attachment{a}})
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	e.mu.Lock()
	reset := e.st.st.Materials[id].ClearAt
	e.mu.Unlock()
	if !reset.IsZero() {
		t.Fatal("重现引用必须清零解除时刻")
	}
	// 再次解除并跨过 7 天边界后回收。
	e.mu.Lock()
	e.st.st.Convs[c.ID].Messages = nil
	e.st.save()
	e.mu.Unlock()
	advance(e, 7*24*time.Hour-time.Second)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, id)); err != nil {
		t.Fatal("恰好 7 天前登记的回收必须以提交过的确认时间为准")
	}
	advance(e, 2*time.Second)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, id)); !os.IsNotExist(err) {
		t.Fatalf("满 7 天后应回收: %v", err)
	}
	e.mu.Lock()
	_, live := e.st.st.Materials[id]
	e.mu.Unlock()
	if live {
		t.Fatal("回收后登记必须移除")
	}
}

func TestMaterialReclaimKeepsMultiReferenceAndArchived(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	ids := writeAttached(t, e, 2)
	idA, idB := ids[0], ids[1]
	e.mu.Lock()
	c1 := e.st.newConversation("web", "alice", "demo", "")
	c2 := e.st.newConversation("web", "alice", "demo", "")
	aA := Attachment{ID: idA, Size: len(testPNG)}
	aB := Attachment{ID: idB, Size: len(testPNG)}
	c1.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{aA}}}
	c2.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{aA, aB}}}
	// c1 老化归档，归档引用必须继续保护 idA。
	c1.UpdatedAt = e.st.now().Add(-91 * 24 * time.Hour)
	e.st.evict()
	if c1.Archived == nil || len(c1.ArchivedRefs) != 1 {
		e.mu.Unlock()
		t.Fatal("归档必须保留引用清单")
	}
	e.st.save()
	e.mu.Unlock()
	advance(e, 8*24*time.Hour)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, idA)); err != nil {
		t.Fatal("归档引用必须保护材料")
	}
	// 解除 idB 全部引用后，跨 7 天回收。
	e.mu.Lock()
	c2.Messages = nil
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	advance(e, 8*24*time.Hour)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, idB)); !os.IsNotExist(err) {
		t.Fatalf("无引用满 7 天应回收: %v", err)
	}
	if _, err := os.Lstat(matPath(e, idA)); err != nil {
		t.Fatal("归档引用材料不得回收")
	}
}

func TestMaterialReclaimSkipsForeignLinkedAndUnregistered(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	mdir := filepath.Join(e.cfg.DataDir, "materials")
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 非本应用登记的文件：即使名字像材料也永不回收。
	foreign := filepath.Join(mdir, "notregistered")
	if err := os.WriteFile(foreign, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 硬链（Nlink=2）跳过。
	hard := filepath.Join(mdir, "hardlinked")
	other := filepath.Join(e.cfg.DataDir, "elsewhere")
	if err := os.WriteFile(hard, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(hard, other); err != nil {
		t.Fatal(err)
	}
	// 符号链接跳过。
	victim := filepath.Join(e.cfg.DataDir, "victim")
	if err := os.WriteFile(victim, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(mdir, "linked")); err != nil {
		t.Fatal(err)
	}
	// 已登记但只被已归档会话引用的材料继续保留（见上一测试），这里只断言上面三者。
	advance(e, 30*24*time.Hour)
	sweepMats(t, e)
	for _, p := range []string{foreign, hard, victim, filepath.Join(mdir, "linked")} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%s 不得被回收: %v", p, err)
		}
	}
	if n := nlinkOf(t, other); n != 2 {
		t.Fatalf("硬链应保持 Nlink=2，得到 %d", n)
	}
}

func TestMaterialWriteAheadRegistrationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	// 登记落盘后写文件，业务保存中断（进程重启）：登记必须已在状态里。
	e.mu.Lock()
	files := []Attachment{att("x.png")}
	if err := e.registerMaterialsLocked("c0", files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	a := files[0] // slice[0] 回填 ID
	e.mu.Unlock()
	if err := e.writeMaterialFiles(files); err != nil {
		t.Fatalf("write: %v", err)
	}
	// 模拟中断：到此为止，不开新会话、不保存消息。
	// newStore 启动时已确认该登记无引用，因此重启后立即登记解除时刻。
	restartAt := time.Now()
	e2 := mustEngine(t, newMockDesk(), nil, dir)
	e2.mu.Lock()
	rec, ok := e2.st.st.Materials[a.ID]
	e2.mu.Unlock()
	if !ok {
		t.Fatal("写前登记必须已持久化，重启后仍在")
	}
	if rec.ClearAt.IsZero() || rec.ClearAt.Before(restartAt) {
		t.Fatalf("重启后启动确认应立即登记解除时刻且不早于重启: %v", rec.ClearAt)
	}
	// 重启后也不得把该孤儿立即当作无引用满 7 天：解除时刻从本次确认开始。
	advance(e2, 6*24*time.Hour)
	sweepMats(t, e2)
	if _, err := os.Lstat(matPath(e2, a.ID)); err != nil {
		t.Fatal("中断残留必须以本次确认时刻起算保留 7 天")
	}
	advance(e2, 2*24*time.Hour)
	sweepMats(t, e2)
	if _, err := os.Lstat(matPath(e2, a.ID)); !os.IsNotExist(err) {
		t.Fatalf("确认满 7 天后应回收: %v", err)
	}
}

func TestMaterialReclaimDeletionFailureKeepsAndRetries(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	ids := writeAttached(t, e, 1)
	e.mu.Lock()
	e.st.st.Materials[ids[0]] = materialRecord{RegisteredAt: e.st.now().Add(-30 * 24 * time.Hour), ClearAt: e.st.now().Add(-20 * 24 * time.Hour)}
	// 该 ClearAt 视为已提交。
	e.st.committedClears = map[string]time.Time{ids[0]: e.st.st.Materials[ids[0]].ClearAt}
	// save 现在每次都执行回收，先注入删除失败再保存。
	e.st.removeFile = func(string) error { return syscall.EPERM }
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); err != nil {
		t.Fatal("删除失败必须保留文件重试")
	}
	e.mu.Lock()
	if _, ok := e.st.st.Materials[ids[0]]; !ok {
		e.mu.Unlock()
		t.Fatal("删除失败不得移除登记")
	}
	e.st.removeFile = nil
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); !os.IsNotExist(err) {
		t.Fatalf("重试应成功回收: %v", err)
	}
}

func TestSaveFilesRegistrationIsConcurrencySafe(t *testing.T) {
	// boundTurnLocked 在 e.mu 外调用 saveFiles：注册内部自持锁，不得死锁。
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	e.mu.Lock()
	c := e.st.newConversation("web", "alice", "demo", "")
	c.IssueID = "demo-9"
	e.mu.Unlock()
	item, err := e.desk.Item(context.Background(), "demo", "demo-9")
	_ = item
	if err != nil {
		// mockDesk 对未知 issue 返回 ErrIssueNotFound，boundTurn 只需要 Comment。
	}
	err = e.saveFiles(c.ID, []Attachment{att("y.png")})
	if err != nil {
		t.Fatalf("saveFiles outside lock: %v", err)
	}
	// 持锁路径与真实 remote.go 一样走拆分两半：同一 slice 先登记后写文件。
	files := []Attachment{att("z.png")}
	e.mu.Lock()
	err = e.registerMaterialsLocked(c.ID, files)
	if err == nil {
		err = e.writeMaterialFiles(files)
	}
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("locked split halves: %v", err)
	}
	e.mu.Lock()
	n := len(e.st.st.Materials)
	e.mu.Unlock()
	if n != 2 {
		t.Fatalf("应登记两个材料，得到 %d", n)
	}
}

func TestArchivePayloadFormatIsGzipChecksummed(t *testing.T) {
	p := archivePayload{Messages: []message{{At: time.Unix(1, 0).UTC(), Role: "user", Text: "你好"}}}
	seal, err := sealArchive(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(seal, []byte(archiveMagic)) {
		t.Fatal("缺少校验头")
	}
	got, err := openArchive(seal)
	if err != nil {
		t.Fatalf("roundtrip: %v", err)
	}
	if len(got.Messages) != 1 || got.Messages[0].Text != "你好" {
		t.Fatalf("往返不符: %+v", got.Messages)
	}
	// 不是 gzip 的内容必须被拒绝。
	if _, err := openArchive(append([]byte(archiveMagic), bytes.Repeat([]byte{0}, 32+2)...)); err == nil {
		t.Fatal("损坏负载必须报错")
	}
	// gzip 但校验不符必须报错。
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	gw.Write([]byte("{}"))
	gw.Close()
	tampered := append(append([]byte(archiveMagic), make([]byte, 32)...), buf.Bytes()...)
	if _, err := openArchive(tampered); err == nil || !strings.Contains(err.Error(), "校验") {
		t.Fatalf("校验不符必须报错: %v", err)
	}
}

func TestMaterialDirSymlinkNeverEscapes(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	ids := writeAttached(t, e, 1)
	// 该材料的全部引用早已解除且确认已提交：一旦能访问就应可回收。
	e.mu.Lock()
	e.st.st.Materials[ids[0]] = materialRecord{RegisteredAt: e.st.now().Add(-30 * 24 * time.Hour), ClearAt: e.st.now().Add(-20 * 24 * time.Hour)}
	e.st.committedClears[ids[0]] = e.st.st.Materials[ids[0]].ClearAt
	e.st.save()
	e.mu.Unlock()
	advance(e, 8*24*time.Hour)
	// 把 materials 目录换成指向外部 victim 的 symlink。
	victim := filepath.Join(dir, "victim")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	keeper := filepath.Join(victim, "keeper")
	if err := os.WriteFile(keeper, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	mdir := matPath(e, ids[0])
	if err := os.Remove(filepath.Dir(mdir)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Dir(mdir)); err != nil {
		t.Fatal(err)
	}
	// 写入必须拒绝，且不落到外部目录。
	if err := e.saveFiles("c0", []Attachment{att("esc.png")}); err == nil {
		t.Fatal("materials 目录被换成 symlink 后写入必须拒绝")
	}
	if _, err := os.Lstat(filepath.Join(victim, "esc.png")); !os.IsNotExist(err) {
		t.Fatal("写入不得穿越 symlink 到外部目录")
	}
	// 读取必须拒绝。
	if _, err := e.readFile(Attachment{ID: ids[0], Size: len(testPNG)}); err == nil {
		t.Fatal("symlink 目录读取必须拒绝")
	}
	// 回收必须暂停，且外部文件原样保留。
	sweepMats(t, e)
	if _, err := os.Lstat(keeper); err != nil {
		t.Fatalf("回收不得穿越 symlink 删除外部文件: %v", err)
	}
}

func TestRegisteredSymlinkEntryNeverDeleted(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	mdir := filepath.Join(e.cfg.DataDir, "materials")
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(e.cfg.DataDir, "target")
	if err := os.WriteFile(target, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := "linkentry"
	if err := os.Symlink(target, filepath.Join(mdir, id)); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.st.st.Materials[id] = materialRecord{RegisteredAt: e.st.now().Add(-30 * 24 * time.Hour), ClearAt: e.st.now().Add(-20 * 24 * time.Hour)}
	e.st.committedClears[id] = e.st.st.Materials[id].ClearAt
	e.st.save()
	e.mu.Unlock()
	advance(e, 8*24*time.Hour)
	sweepMats(t, e)
	if info, err := os.Lstat(filepath.Join(mdir, id)); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("已登记的 symlink 条目不得删除: %v", err)
	}
	if _, err := os.Lstat(target); err != nil {
		t.Fatalf("symlink 目标不得被删: %v", err)
	}
}

func TestMaterialReclaimAfterRealEvict(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	ids := writeAttached(t, e, 1)
	e.mu.Lock()
	c := e.st.newConversation("development", "alice", "demo", "")
	c.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{{ID: ids[0], Size: len(testPNG)}}}}
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); err != nil {
		t.Fatal("有引用时必须保留")
	}
	// 真实 evict：会话老化后挤缓存淘汰，引用随之解除。
	e.mu.Lock()
	e.st.st.Convs[c.ID].UpdatedAt = e.st.now().Add(-91 * 24 * time.Hour)
	for i := 0; i < maxConvs+5; i++ {
		e.st.newConversation("web", "alice", "demo", "")
	}
	e.st.evict()
	e.st.save()
	e.mu.Unlock()
	if convState(e, c.ID) != nil {
		t.Fatal("前置：该会话应被真实淘汰")
	}
	sweepMats(t, e)
	e.mu.Lock()
	clearAt := e.st.st.Materials[ids[0]].ClearAt
	e.mu.Unlock()
	if clearAt.IsZero() {
		t.Fatal("evict 解除引用后必须登记解除时刻")
	}
	advance(e, 7*24*time.Hour-time.Second)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); err != nil {
		t.Fatal("不满 7 天不得删除")
	}
	advance(e, 2*time.Second)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); !os.IsNotExist(err) {
		t.Fatalf("evict 解除满 7 天后应回收: %v", err)
	}
}

func TestSaveFailureKeepsMaterialsUntilCommitRecovers(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	ids := writeAttached(t, e, 1)
	// 引用全部解除后的第一次保存失败：确认不得视为已提交。
	e.mu.Lock()
	orig := e.st.path
	e.st.path = filepath.Join(dir, "missing", "state.json")
	err := e.st.save()
	e.st.path = orig
	e.mu.Unlock()
	if err == nil {
		t.Fatal("前置：保存必须失败")
	}
	advance(e, 24*time.Hour)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); err != nil {
		t.Fatal("提交失败的确认不得用于删除")
	}
	e.mu.Lock()
	if e.st.st.Materials[ids[0]].ClearAt.IsZero() {
		e.mu.Unlock()
		t.Fatal("失败保存前内存中应已登记解除时刻")
	}
	e.st.save() // 恢复：一次成功提交让确认生效
	committed := e.st.committedClears[ids[0]]
	e.mu.Unlock()
	advance(e, 7*24*time.Hour)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); !os.IsNotExist(err) {
		t.Fatalf("提交恢复满 7 天后应回收: %v", err)
	}
	if committed.IsZero() {
		t.Fatal("恢复提交后确认必须已登记")
	}
}

func TestMaterialSharedAcrossWebAndTwoGroups(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	ids := writeAttached(t, e, 1)
	a := func() Attachment { return Attachment{ID: ids[0], Size: len(testPNG)} }
	e.mu.Lock()
	web := e.st.newConversation("web", "alice", "demo", "")
	web.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{a()}}}
	g1 := fsOwnedConv(e, "u1", "demo", "chatA")
	g1.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{a()}}}
	g2 := fsOwnedConv(e, "u2", "demo", "chatB")
	g2.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{a()}}}
	e.st.save()
	e.mu.Unlock()
	advance(e, 8*24*time.Hour)
	// 仅一个群解除：web 与另一群仍独立保护同一 ID。
	e.mu.Lock()
	g1.Messages = nil
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); err != nil {
		t.Fatal("任一有效引用未解除时不得回收")
	}
	// 全部解除后才从最新解除起算 7 天。
	e.mu.Lock()
	web.Messages, g2.Messages = nil, nil
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); err != nil {
		t.Fatal("全部解除当天只登记，不删除")
	}
	advance(e, 7*24*time.Hour)
	sweepMats(t, e)
	if _, err := os.Lstat(matPath(e, ids[0])); !os.IsNotExist(err) {
		t.Fatalf("全部解除满 7 天后应回收: %v", err)
	}
}

// ---- #599 补档：材料写入/读取加固与分群隔离 ----

func TestSaveWithoutMaterialsNeverTouchesBrokenDir(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	// materials 被替换成普通文件：普通文字保存不受目录损坏影响。
	mdir := filepath.Join(dir, "materials")
	if err := os.WriteFile(mdir, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	c := e.st.newConversation("web", "alice", "demo", "")
	c.Messages = []message{{At: e.st.now(), Role: "user", Text: "纯文字"}}
	err := e.st.save()
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("无附件保存不得依赖材料目录: %v", err)
	}
	if raw, rerr := os.ReadFile(mdir); rerr != nil || string(raw) != "corrupt" {
		t.Fatalf("材料目录文件不得被改动: %v", rerr)
	}
	// readFile 不得创建目录，也不得替换已损坏的目录。
	if _, err := e.readFile(Attachment{ID: "x", Size: 1}); err == nil {
		t.Fatal("未知材料必须报错")
	}
	if info, serr := os.Lstat(mdir); serr != nil || !info.Mode().IsRegular() {
		t.Fatalf("readFile 不得创建或替换材料目录: %v", serr)
	}
	// 没有附件字节的写文件调用同样不访问材料目录。
	e.mu.Lock()
	err = e.writeMaterialFiles([]Attachment{{ID: "reg", Size: 3}})
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("无字节写入必须是空操作: %v", err)
	}
	if raw, rerr := os.ReadFile(mdir); rerr != nil || string(raw) != "corrupt" {
		t.Fatalf("无字节写入不得访问材料目录: %v", rerr)
	}
}

func TestWriteRetryNeverRemovesExistingTarget(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	mdir := filepath.Join(dir, "materials")
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 同名硬链目标：必须拒绝写入且绝不删除。
	e.mu.Lock()
	files := []Attachment{att("x.png")}
	if err := e.registerMaterialsLocked("c0", files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	id := files[0].ID
	outer := filepath.Join(dir, "keep-outside")
	if err := os.WriteFile(outer, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outer, filepath.Join(mdir, id)); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	err := e.writeMaterialFiles(files)
	e.mu.Unlock()
	if err == nil {
		t.Fatal("既有硬链目标必须拒绝写入")
	}
	if b, rerr := os.ReadFile(outer); rerr != nil || string(b) != "keep" {
		t.Fatalf("硬链目标不得被删除: %v", rerr)
	}
	if n := nlinkOf(t, filepath.Join(mdir, id)); n != 2 {
		t.Fatalf("同名硬链不得被误删，Nlink=%d", n)
	}
	// 普通外来同名文件同样保留。
	e.mu.Lock()
	files2 := []Attachment{att("y.png")}
	if err := e.registerMaterialsLocked("c0", files2); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	id2 := files2[0].ID
	if err := os.WriteFile(filepath.Join(mdir, id2), []byte("外来"), 0o600); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	err = e.writeMaterialFiles(files2)
	e.mu.Unlock()
	if err == nil {
		t.Fatal("既有同名文件必须拒绝覆盖")
	}
	if b, rerr := os.ReadFile(filepath.Join(mdir, id2)); rerr != nil || string(b) != "外来" {
		t.Fatalf("外来文件不得被删除: %v", rerr)
	}
	// 冲突必须撤销本轮失败登记并清 ID/Ref：不能留下会在 7 天后误删
	// 外来同名文件的登记；重试要重新登记。
	e.mu.Lock()
	_, still := e.st.st.Materials[id2]
	e.mu.Unlock()
	if still {
		t.Fatal("冲突必须撤销本轮失败登记，不能等 7 天后误删外来文件")
	}
	if files2[0].ID != "" || files2[0].Ref != "" || files2[0].Data == nil {
		t.Fatalf("冲突后必须清除附件 ID/Ref 并保留字节重试: %+v", files2[0])
	}
	_ = id
	// 重启后推进 8 天：无登记的外来同名文件必须依然保留，未被回收；
	// 同一 slice 重试重新登记并写入新 ID。
	e.mu.Lock()
	e.st.save()
	e.mu.Unlock()
	e3 := mustEngine(t, newMockDesk(), nil, dir)
	advance(e3, 8*24*time.Hour)
	sweepMats(t, e3)
	if b, rerr := os.ReadFile(filepath.Join(mdir, id2)); rerr != nil || string(b) != "外来" {
		t.Fatalf("重启推进 8 天后外来同名文件必须依然保留: %v", rerr)
	}
	e3.mu.Lock()
	err = e3.registerMaterialsLocked("c0", files2)
	if err == nil {
		err = e3.writeMaterialFiles(files2)
	}
	e3.mu.Unlock()
	if err != nil {
		t.Fatalf("冲突后重试: %v", err)
	}
	if files2[0].ID == "" || files2[0].ID == id2 || files2[0].Data != nil {
		t.Fatalf("重试应重新登记新 ID 并写入: %+v", files2[0])
	}
	if b, rerr := os.ReadFile(matPath(e3, files2[0].ID)); rerr != nil || !bytes.Equal(b, testPNG) {
		t.Fatalf("重试写入的新文件应可读: %v", rerr)
	}
}

func TestWriteFailureResetsIDsAndRetriesWithNewID(t *testing.T) {
	dir := t.TempDir()
	e := mustEngine(t, newMockDesk(), nil, dir)
	mdir := filepath.Join(dir, "materials")
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	files := []Attachment{att("a.png"), att("b.txt")}
	if err := e.registerMaterialsLocked("c0", files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	// 让写入失败：确定性错误注入——材料目录被同名普通文件占据，
	// 任何运行身份下材料根都打开失败。
	if err := os.RemoveAll(mdir); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	if err := os.WriteFile(mdir, []byte("not a dir"), 0o600); err != nil {
		e.mu.Unlock()
		t.Fatal(err)
	}
	err := e.writeMaterialFiles(files)
	e.mu.Unlock()
	if err == nil {
		t.Fatal("写入必须失败")
	}
	for i, a := range files {
		if a.ID != "" || a.Ref != "" {
			t.Fatalf("附件 %d 失败后必须重置 ID/Ref 等待重试: %+v", i, a)
		}
		if a.Data == nil {
			t.Fatalf("附件 %d 的字节必须保留供重试", i)
		}
	}
	e.mu.Lock()
	n := len(e.st.st.Materials)
	e.mu.Unlock()
	if n != 2 {
		t.Fatalf("半写残留必须留在账本等 7 天正常回收，得到 %d 条", n)
	}
	// 恢复后同一 slice 重试：生成新 ID，成功写入。
	if err := os.Remove(mdir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	err = e.registerMaterialsLocked("c0", files)
	if err == nil {
		err = e.writeMaterialFiles(files)
	}
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("重试: %v", err)
	}
	if files[0].ID == "" || files[0].Data != nil {
		t.Fatalf("重试应写入新 ID 并清空字节: %+v", files[0])
	}
}

func TestHardLinkedMaterialNotDownloadable(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	ids := writeAttached(t, e, 1)
	other := filepath.Join(e.cfg.DataDir, "twin")
	if err := os.Link(matPath(e, ids[0]), other); err != nil {
		t.Fatal(err)
	}
	if _, err := e.readFile(Attachment{ID: ids[0], Size: len(testPNG)}); err == nil {
		t.Fatal("硬链材料不可下载")
	}
	// 归档读取在同一目录内的另一目录硬链目标下同样报告缺失；
	// twin 在 DataDir 根而非 materials 目录，用实际登记 ID 验证。
	data, missing, aerr := e.readMaterialForArchive(ids[0], int64(len(testPNG)))
	if aerr != nil {
		t.Fatalf("硬链归档读取不得报瞬时错误: %v", aerr)
	}
	if !missing || len(data) != 0 {
		t.Fatalf("硬链材料归档应报告缺失: missing=%v len=%d", missing, len(data))
	}
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	b, err := e.readFile(Attachment{ID: ids[0], Size: len(testPNG)})
	if err != nil || !bytes.Equal(b, testPNG) {
		t.Fatalf("解除硬链后应可读取: %v", err)
	}
	// 解除硬链后同一实际 ID 可正常归档原始字节。
	data, missing, aerr = e.readMaterialForArchive(ids[0], int64(len(testPNG)))
	if aerr != nil || missing {
		t.Fatalf("解除硬链后应可归档: err=%v missing=%v", aerr, missing)
	}
	if !bytes.Equal(data, testPNG) {
		t.Fatalf("归档字节与原始材料不符: %d 字节", len(data))
	}
}

func TestBusyConversationKeepsInFlightMaterial(t *testing.T) {
	e := mustEngine(t, newMockDesk(), nil, t.TempDir())
	e.mu.Lock()
	c := e.st.newConversation("web", "alice", "demo", "")
	files := []Attachment{att("busy.png")}
	if err := e.registerMaterialsLocked(c.ID, files); err != nil {
		e.mu.Unlock()
		t.Fatalf("register: %v", err)
	}
	if err := e.writeMaterialFiles(files); err != nil {
		e.mu.Unlock()
		t.Fatalf("write: %v", err)
	}
	c.busy = true // 评论被阻塞，业务 save 尚未发生
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	e.mu.Lock()
	if !e.st.st.Materials[files[0].ID].ClearAt.IsZero() {
		e.mu.Unlock()
		t.Fatal("busy 会话在途附件不得提前登记解除时刻")
	}
	c.busy = false
	e.st.save()
	e.mu.Unlock()
	sweepMats(t, e)
	e.mu.Lock()
	if e.st.st.Materials[files[0].ID].ClearAt.IsZero() {
		e.mu.Unlock()
		t.Fatal("busy 结束后无引用附件应正常登记解除时刻")
	}
	e.mu.Unlock()
}

func TestSocketGroupMaterialsIsolatedPerDataDir(t *testing.T) {
	desk := newMockDesk()
	desk.projects = []string{"demo", "second"}
	scfg := SocketConfig{AppID: "app", OpenID: "bot", Groups: map[string]SocketGroup{
		"A": {Project: "demo"}, "B": {Project: "second"},
	}}
	root := t.TempDir()
	hubs, err := socketRoutes(desk, Config{DataDir: root}, scfg, "socket-secret")
	if err != nil {
		t.Fatal(err)
	}
	web := mustEngine(t, newMockDesk(), nil, filepath.Join(root, "web"))
	groupDir := func(chat, project string) string {
		sum := sha256.Sum256([]byte(scfg.AppID + "\x00" + chat + "\x00" + project))
		return filepath.Join(root, "groups", fmt.Sprintf("%x", sum))
	}
	id := ""
	content := map[string]string{}
	seed := func(e *Engine, key, data string) {
		t.Helper()
		e.mu.Lock()
		defer e.mu.Unlock()
		c := fsOwnedConv(e, "u-"+key, "demo", "chat-"+key)
		if id == "" {
			files := []Attachment{{Name: "f.png", ContentType: "application/octet-stream", Data: []byte(data), Size: len(data)}}
			if err := e.registerMaterialsLocked(c.ID, files); err != nil {
				t.Fatalf("register: %v", err)
			}
			if err := e.writeMaterialFiles(files); err != nil {
				t.Fatalf("write: %v", err)
			}
			id = files[0].ID
		} else {
			// 三处真实独立 data_dir 使用同一本地 ID，内容各不相同。
			e.st.st.Materials[id] = materialRecord{RegisteredAt: e.st.now(), Conv: c.ID}
			files := []Attachment{{ID: id, Name: "f.png", ContentType: "application/octet-stream", Data: []byte(data), Size: len(data)}}
			if err := e.writeMaterialFiles(files); err != nil {
				t.Fatalf("write: %v", err)
			}
		}
		content[key] = data
		c.Messages = []message{{At: e.st.now(), Role: "user", Attachments: []Attachment{{ID: id, Size: len(data)}}}}
		if err := e.st.commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	seed(web, "web", "内容-web")
	seed(hubs["A"].eng, "A", "内容-群A")
	seed(hubs["B"].eng, "B", "内容-群B")
	dirOf := map[string]string{"web": filepath.Join(root, "web", "materials"), "A": filepath.Join(groupDir("A", "demo"), "materials"), "B": filepath.Join(groupDir("B", "second"), "materials")}
	for key, mdir := range dirOf {
		b, rerr := os.ReadFile(filepath.Join(mdir, id))
		if rerr != nil || string(b) != content[key] {
			t.Fatalf("%s 独立内容不符: %v %q", key, rerr, b)
		}
	}
	// 只有群 A 拆除全部引用并满 7 天。
	ha := hubs["A"]
	ha.eng.mu.Lock()
	for _, c := range ha.eng.st.st.Convs {
		c.Messages = nil
	}
	ha.eng.st.save()
	ha.eng.mu.Unlock()
	advance(ha.eng, 7*24*time.Hour)
	sweepMats(t, ha.eng)
	if _, err := os.Lstat(filepath.Join(dirOf["A"], id)); !os.IsNotExist(err) {
		t.Fatalf("群 A 应只删除自己目录内的附件: %v", err)
	}
	// web 与群 B 完全不受影响。
	for _, key := range []string{"web", "B"} {
		var e *Engine
		if key == "web" {
			e = web
		} else {
			e = hubs["B"].eng
		}
		advance(e, time.Hour)
		sweepMats(t, e)
		b, rerr := os.ReadFile(filepath.Join(dirOf[key], id))
		if rerr != nil || string(b) != content[key] {
			t.Fatalf("%s 的附件不得被其他群回收: %v", key, rerr)
		}
	}
}

func TestOldFormatTrimCreatesOrphanThenReclaims(t *testing.T) {
	dir := t.TempDir()
	mdir := filepath.Join(dir, "materials")
	if err := os.MkdirAll(mdir, 0o700); err != nil {
		t.Fatal(err)
	}
	id, content := "old-mat-1", "旧附件内容"
	if err := os.WriteFile(filepath.Join(mdir, id), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// 真旧格式：无 Materials 表，旧消息包含合法本地 Ref 和 ID。
	now := time.Now().UTC()
	st := state{Convs: map[string]*conversation{"c7": {ID: "c7", Kind: "web", User: "alice", Project: "demo", UpdatedAt: now,
		Messages: []message{{At: now, Role: "user", Attachments: []Attachment{{ID: id, Ref: "/api/conversations/c7/materials/" + id, Name: "旧.png", Size: len(content)}}}}}},
		Feishu: map[string]string{}, Creates: map[string]createRecord{}, Events: map[string]eventRecord{}, NextConv: 7}
	raw, err := json.Marshal(&st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e := mustEngine(t, newMockDesk(), nil, dir)
	e.mu.Lock()
	if _, ok := e.st.st.Materials[id]; !ok {
		e.mu.Unlock()
		t.Fatal("旧格式迁移必须把旧消息引用的真实附件登记入账本")
	}
	// 真实 trimMessages 裁剪：填充消息把引用附件的首条挤出，形成孤儿。
	c := e.st.st.Convs["c7"]
	for len(c.Messages) <= maxMessagesPerCov {
		c.Messages = append(c.Messages, message{At: e.st.now(), Role: "user", Text: "填充"})
	}
	trimMessages(c)
	for _, m := range c.Messages {
		for _, a := range m.Attachments {
			if a.ID == id {
				e.mu.Unlock()
				t.Fatal("前置：附件引用应已被裁剪出会话")
			}
		}
	}
	e.st.save()
	e.mu.Unlock()
	// 孤儿满 7 天前 1 秒仍在，到期才回收。
	advance(e, 7*24*time.Hour-time.Second)
	sweepMats(t, e)
	if _, err := os.Lstat(filepath.Join(mdir, id)); err != nil {
		t.Fatalf("裁剪形成的孤儿满 7 天前必须保留: %v", err)
	}
	advance(e, 2*time.Second)
	sweepMats(t, e)
	if _, err := os.Lstat(filepath.Join(mdir, id)); !os.IsNotExist(err) {
		t.Fatalf("孤儿满 7 天后应回收: %v", err)
	}
}
