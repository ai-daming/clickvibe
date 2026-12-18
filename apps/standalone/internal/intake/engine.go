package intake

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

//go:embed issue-contract.md
var issueContract string

// TalkInput is one user message into the shared intake dialogue.
type TalkInput struct {
	ConversationID string       `json:"conversation_id"`
	Project        string       `json:"project"`
	User           string       `json:"-"`
	Text           string       `json:"text"`
	Attachments    []Attachment `json:"attachments,omitempty"`
}

// Turn is the assistant-side result of one talk round.
type Turn struct {
	Attachments    []Attachment `json:"attachments,omitempty"`
	ConversationID string       `json:"conversation_id"`
	Question       string       `json:"question,omitempty"`
	Draft          *DraftView   `json:"draft,omitempty"`
	Reply          string       `json:"reply"`
}

// DraftView is what the Web/Feishu channels show for one draft version.
type DraftView struct {
	Version    int         `json:"version"`
	Title      string      `json:"title"`
	Body       string      `json:"body"`
	Duplicates []Duplicate `json:"duplicates,omitempty"`
}

// ConvView is an owner-readable snapshot of a conversation.
type ConvView struct {
	ID        string                `json:"id"`
	Kind      string                `json:"kind"`
	User      string                `json:"-"`
	Project   string                `json:"project"`
	IssueID   string                `json:"issue_id,omitempty"`
	IssueURL  string                `json:"issue_url,omitempty"`
	Reused    bool                  `json:"reused"`
	Messages  []message             `json:"messages"`
	Drafts    []draft               `json:"drafts"`
	Confirms  map[int]confirmRecord `json:"confirms"`
	UpdatedAt time.Time             `json:"updated_at"`
}

// Engine is the shared Web/Feishu intake dialogue state machine. It is the
// only component allowed to call desk.Create; the model can only propose.
type Engine struct {
	desk    protocol.Desk
	cfg     Config
	st      *store
	model   *modelRunner
	secrets []string
	mu      sync.Mutex
	now     func() time.Time
}

func newEngine(desk protocol.Desk, cfg Config) (*Engine, error) {
	if desk == nil {
		return nil, failf("intake", "Desk 未提供")
	}
	if err := cfg.Feishu.validate(); err != nil {
		return nil, err
	}
	st, err := newStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	secrets := []string{cfg.Feishu.AppSecret, cfg.Feishu.VerificationToken}
	return &Engine{
		desk: desk,
		cfg:  cfg,
		st:   st,
		model: &modelRunner{
			argv:    cfg.Model,
			timeout: cfg.modelTimeout(),
			secrets: secrets,
		},
		secrets: secrets,
		now:     time.Now,
	}, nil
}

// Talk appends one user message and runs one model round (when configured).
func (e *Engine) Talk(ctx context.Context, in TalkInput) (Turn, error) {
	if err := validateConversationInput(in.Project, in.Text, in.Attachments); err != nil {
		return Turn{}, failStatus(400, "input", "%v", err)
	}
	e.mu.Lock()
	conv := e.lockedConversation(in.ConversationID, in.Project, in.User, "", "")
	if conv == nil {
		e.mu.Unlock()
		return Turn{}, failStatus(403, "query", "会话不存在或当前用户无权操作")
	}
	if conv.Project != in.Project {
		e.mu.Unlock()
		return Turn{}, failStatus(403, "query", "会话属于其他项目，禁止跨项目操作")
	}
	return e.talkLocked(ctx, conv, in.Text, in.Attachments)
}

// TalkByFeishu routes a Feishu message into the conversation bound to
// (chat, sender); the topic root follows the first message of the chat.
func (e *Engine) TalkByFeishu(ctx context.Context, ref FeishuRef, user, text string, atts ...Attachment) (Turn, error) {
	if err := validateConversationInput(e.cfg.Feishu.Project, text, atts); err != nil {
		return Turn{}, failStatus(400, "input", "%v", err)
	}
	e.mu.Lock()
	conv := e.lockedConversation("", e.cfg.Feishu.Project, user, ref.Chat, ref.Root)
	if conv == nil {
		e.mu.Unlock()
		return Turn{}, failStatus(403, "query", "会话不存在或当前用户无权操作")
	}
	// A bound p2p chat never reopens its old conversation: the next natural
	// language need starts a fresh one. The old conversation keeps its
	// drafts and confirm records; the version counter is inherited so a
	// stale confirm of the old draft can never create a new issue.
	if strings.HasPrefix(user, fsIDPre+fsChatP2P+":") && conv.IssueID != "" {
		nc := e.st.newConversation("feishu", user, e.cfg.Feishu.Project, ref.Chat)
		nc.Root = ref.Root
		nc.NextVersion = conv.NextVersion
		e.st.evict()
		conv = nc
	}
	return e.talkLocked(ctx, conv, text, atts)
}

// FeishuRef locates a Feishu topic for replies.
type FeishuRef struct {
	Chat string
	Root string // root message id; empty on the very first message
}

// talkLocked runs one model round. Callers enter holding e.mu. The talk lock
// is released across the slow model call: a second message for the same
// conversation is refused as busy instead of queueing, and no mutable
// conversation field is read outside the lock. Any new user message
// immediately invalidates the previously drafted version, even when this
// round ends in a question or an error.
func (e *Engine) talkLocked(ctx context.Context, conv *conversation, text string, atts []Attachment) (Turn, error) {
	if conv.busy {
		e.mu.Unlock()
		return Turn{}, failStatus(409, "talk", "会话正在处理上一条消息，请稍后再试")
	}
	// A bound conversation takes no further talk rounds at all: return the
	// existing error before touching history, Confirmable or the model.
	if conv.IssueID != "" {
		e.mu.Unlock()
		return Turn{}, failStatus(409, "talk", "会话已绑定 Issue #%s，不允许再提交新版本", conv.IssueID)
	}
	if err := e.saveFiles(conv.ID, atts); err != nil {
		e.mu.Unlock()
		return Turn{}, err
	}
	conv.busy = true
	conv.Messages = append(conv.Messages, message{At: e.st.now(), Role: "user", Text: text, Attachments: atts})
	conv.Confirmable = 0
	conv.UpdatedAt = e.st.now()
	trimMessages(conv)
	release := func(err error) (Turn, error) {
		conv.busy = false
		e.mu.Unlock()
		return Turn{}, err
	}
	if len(e.cfg.Model) == 0 {
		saveErr := e.st.save()
		conv.busy = false
		e.mu.Unlock()
		if saveErr != nil {
			return Turn{}, saveErr
		}
		return Turn{ConversationID: conv.ID}, failStatus(400, "model", "模型未配置，无法自动起草；请使用直接建单")
	}
	items, err := e.desk.Items(ctx, conv.Project)
	if err != nil {
		return release(causef("desk", e.secrets, err))
	}
	prompt := buildPrompt(conv, items, text, atts, issueContract, e.cfg.Sources[conv.Project])
	open := e.source(conv.Project)
	media := &materialTurn{engine: e, inputs: materialIndex(conv.Messages), limit: webMaterialBytes}
	if conv.Kind == "feishu" {
		media.limit = fsMaterialBytes
	}
	if err := e.st.save(); err != nil {
		return release(err)
	}
	// Slow phase: the model runs without the talk lock held.
	e.mu.Unlock()
	out, runErr := e.model.discuss(ctx, prompt, text, open, media)

	e.mu.Lock()
	defer e.mu.Unlock()
	conv.busy = false
	if runErr != nil {
		return Turn{}, runErr
	}
	turn := Turn{ConversationID: conv.ID, Attachments: media.result()}
	if err := e.saveFiles(conv.ID, turn.Attachments); err != nil {
		return Turn{}, err
	}
	var preview int
	switch {
	case strings.TrimSpace(out.Question) != "":
		turn.Question = strings.TrimSpace(out.Question)
		turn.Reply = turn.Question
	case strings.TrimSpace(out.Title) != "" || strings.TrimSpace(out.Body) != "":
		if conv.IssueID != "" {
			return Turn{}, failStatus(409, "talk", "会话已绑定 Issue #%s，不允许再提交新版本", conv.IssueID)
		}
		if err := validateIssueDraft(out.Title, out.Body); err != nil {
			return Turn{}, failStatus(422, "model", "草稿不完整: %v", err)
		}
		dups := similarIssues(items, "", out.Title, out.Body)
		d := draft{
			Version:    conv.NextVersion,
			RequestID:  rand.Text(),
			Title:      strings.TrimSpace(out.Title),
			Body:       strings.TrimSpace(out.Body),
			At:         e.st.now(),
			Duplicates: dups,
		}
		conv.NextVersion++
		conv.Confirmable = d.Version
		conv.Drafts = append(conv.Drafts, d)
		trimDrafts(conv)
		if out.Create && len(dups) == 0 {
			// Persist the request identity before attempting the external write.
			if err := e.st.save(); err != nil {
				return Turn{}, err
			}
			issue, err := e.confirmLocked(ctx, conv.User, conv.ID, d.Version, nil)
			if err == nil {
				turn.Reply = "已创建 Issue " + issueRef(confirmRecord{IssueID: issue.ID, URL: issue.URL}) + " · " + issue.Title
				break
			}
			// Another matching issue may have appeared during the discussion.
			d = conv.Drafts[len(conv.Drafts)-1]
			if len(d.Duplicates) == 0 {
				return Turn{}, err
			}
		}
		preview = d.Version
		turn.Draft = &DraftView{Version: d.Version, Title: d.Title, Body: d.Body, Duplicates: d.Duplicates}
		turn.Reply = draftReplyText(turn.Draft)
	case len(turn.Attachments) > 0:
	default:
		return Turn{}, failStatus(422, "model", "模型未返回回复或提案")
	}
	conv.Messages = append(conv.Messages, message{At: e.st.now(), Role: "assistant", Text: turn.Reply, DraftVersion: preview, Attachments: turn.Attachments})
	trimMessages(conv)
	conv.UpdatedAt = e.st.now()
	if err := e.st.save(); err != nil {
		return Turn{}, err
	}
	return turn, nil
}

// draftReplyText renders a draft preview for plain-text channels (Feishu).
// It carries the full body and version-explicit commands.
func draftReplyText(d *DraftView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【草稿 v%d】\n标题：%s\n正文：\n%s\n", d.Version, d.Title, d.Body)
	if len(d.Duplicates) > 0 {
		ids := make([]string, 0, len(d.Duplicates))
		for _, dup := range d.Duplicates {
			ids = append(ids, "#"+dup.ID+" "+clipRunes(dup.Title, 40))
		}
		fmt.Fprintf(&b, "相似 Issue：%s\n如确为同一需求，请回复「沿用 v%d <Issue编号>」；若仍要新建，请回复「确认新建 v%d」。\n", strings.Join(ids, "、"), d.Version, d.Version)
	} else {
		fmt.Fprintf(&b, "可以继续讨论，或直接说可以开工。要按预览原文建单，可回复「确认 v%d」。\n", d.Version)
	}
	return b.String()
}

// Confirm creates the issue for one draft version. The same version always
// maps to the same desk request ID, so retries, double clicks and restarts
// converge on one creation. ack must name every stored duplicate.
func (e *Engine) Confirm(ctx context.Context, user, convID string, version int, ack []string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.confirmLocked(ctx, user, convID, version, ack)
}

func (e *Engine) confirmLocked(ctx context.Context, user, convID string, version int, ack []string) (protocol.Issue, error) {
	conv := e.st.st.Convs[convID]
	if conv == nil || conv.User != user {
		return protocol.Issue{}, failStatus(403, "confirm", "会话不存在或当前用户无权操作")
	}
	var d *draft
	for i := range conv.Drafts {
		if conv.Drafts[i].Version == version {
			d = &conv.Drafts[i]
		}
	}
	if d == nil || version != conv.Confirmable {
		return protocol.Issue{}, failStatus(409, "confirm", "草稿版本不存在或已过期")
	}
	if rec, ok := conv.Confirms[version]; ok && rec.IssueID != "" {
		return protocol.Issue{ID: rec.IssueID, Title: rec.Title, Body: rec.Body, URL: rec.URL}, nil
	}
	if conv.IssueID != "" {
		return protocol.Issue{}, failStatus(409, "confirm", "会话已绑定 Issue #%s，不允许再提交新版本", conv.IssueID)
	}
	if err := ackDuplicates(d, ack); err != nil {
		return protocol.Issue{}, err
	}
	// Re-run duplicate detection right before creating: candidates that
	// appeared after the draft are only allowed with an explicit ack.
	items, err := e.desk.Items(ctx, conv.Project)
	if err != nil {
		return protocol.Issue{}, causef("desk", e.secrets, err)
	}
	if fresh := similarIssues(items, "", d.Title, d.Body); len(fresh) > 0 {
		d.Duplicates = mergeDuplicates(d.Duplicates, fresh)
	}
	if err := ackDuplicates(d, ack); err != nil {
		return protocol.Issue{}, err
	}
	// Separate channel stores can each have a c1:v1. Keep the old key
	// only for pre-upgrade drafts, in case a write already reached the host.
	key := d.RequestID
	if key == "" {
		key = conv.ID + ":v" + strconv.Itoa(version)
	}
	issue, err := e.desk.Create(ctx, conv.Project, d.Title, d.Body, key)
	if err != nil {
		return protocol.Issue{}, causef("建单", e.secrets, err)
	}
	conv.Confirms[version] = confirmRecord{IssueID: issue.ID, URL: issue.URL, Title: issue.Title, Body: issue.Body, At: e.st.now()}
	conv.IssueID = issue.ID
	conv.IssueURL = issue.URL
	conv.UpdatedAt = e.st.now()
	if err := e.st.save(); err != nil {
		return issue, err
	}
	return issue, nil
}

// mergeDuplicates unions stored and freshly discovered candidates by ID,
// preserving the stored order first.
func mergeDuplicates(stored, fresh []Duplicate) []Duplicate {
	out := stored
	seen := map[string]bool{}
	for _, d := range stored {
		seen[d.ID] = true
	}
	for _, d := range fresh {
		if !seen[d.ID] {
			out = append(out, d)
			seen[d.ID] = true
		}
	}
	return out
}

func ackDuplicates(d *draft, ack []string) error {
	if len(d.Duplicates) == 0 {
		return nil
	}
	got := map[string]bool{}
	for _, id := range ack {
		got[id] = true
	}
	var missing []string
	for _, dup := range d.Duplicates {
		if !got[dup.ID] {
			missing = append(missing, "#"+dup.ID)
		}
	}
	if len(missing) > 0 {
		return failStatus(409, "confirm", "存在相似 Issue %s，请先核对后明确选择再建单", strings.Join(missing, "、"))
	}
	return nil
}

// DirectCreate creates an issue without the model. Content-hash request IDs
// make repeated submissions of identical content idempotent.
func (e *Engine) DirectCreate(ctx context.Context, project, title, body string) (protocol.Issue, error) {
	if err := validateIssueDraft(title, body); err != nil {
		return protocol.Issue{}, failStatus(400, "input", "%v", err)
	}
	if strings.TrimSpace(project) == "" {
		return protocol.Issue{}, failStatus(400, "input", "缺少项目")
	}
	sum := sha256.Sum256([]byte(project + "\x00" + title + "\x00" + body))
	reqID := "direct-" + fmt.Sprintf("%x", sum[:12])
	e.mu.Lock()
	defer e.mu.Unlock()
	if rec, ok := e.st.st.Creates[reqID]; ok {
		return protocol.Issue{ID: rec.IssueID, Title: rec.Title, Body: rec.Body, URL: rec.URL}, nil
	}
	issue, err := e.desk.Create(ctx, project, strings.TrimSpace(title), strings.TrimSpace(body), reqID)
	if err != nil {
		return protocol.Issue{}, causef("建单", e.secrets, err)
	}
	e.st.st.Creates[reqID] = createRecord{IssueID: issue.ID, URL: issue.URL, Title: issue.Title, Body: issue.Body, At: e.st.now()}
	e.st.evict()
	if err := e.st.save(); err != nil {
		return issue, err
	}
	return issue, nil
}

// Conversation returns the owner's view of one conversation, or nil when it
// does not belong to the caller.
func (e *Engine) Conversation(user, id string) (*ConvView, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	conv := e.st.st.Convs[id]
	if conv == nil || conv.User != user {
		return nil, failStatus(403, "query", "会话不存在或当前用户无权查看")
	}
	return convView(conv), nil
}

// Conversations lists the caller's conversations, newest first.
func (e *Engine) Conversations(user string) []ConvView {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []ConvView
	for _, c := range e.st.st.Convs {
		if c.User == user {
			out = append(out, *convView(c))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func convView(c *conversation) *ConvView {
	v := &ConvView{
		ID:        c.ID,
		Kind:      c.Kind,
		User:      c.User,
		Project:   c.Project,
		IssueID:   c.IssueID,
		IssueURL:  c.IssueURL,
		Reused:    c.Reused,
		UpdatedAt: c.UpdatedAt,
		Confirms:  map[int]confirmRecord{},
	}
	v.Messages = append(v.Messages, c.Messages...)
	// Only the confirmable draft or already confirmed drafts are visible;
	// older expired versions must not keep showing a confirm button.
	for _, d := range c.Drafts {
		d.RequestID = ""
		d.Duplicates = append([]Duplicate(nil), d.Duplicates...)
		if d.Version == c.Confirmable {
			v.Drafts = append(v.Drafts, d)
			continue
		}
		if rec, ok := c.Confirms[d.Version]; ok && rec.IssueID != "" {
			v.Drafts = append(v.Drafts, d)
		}
	}
	for k, r := range c.Confirms {
		v.Confirms[k] = r
	}
	return v
}

// items lists one project's items.
func (e *Engine) items(ctx context.Context, project string) ([]protocol.Item, error) {
	list, err := e.desk.Items(ctx, project)
	if err != nil {
		return nil, causef("desk", e.secrets, err)
	}
	return list, nil
}

// itemOf finds one item by issue id within a project.
func (e *Engine) itemOf(ctx context.Context, project, issueID string) (protocol.Item, bool, error) {
	list, err := e.items(ctx, project)
	if err != nil {
		return protocol.Item{}, false, err
	}
	for _, it := range list {
		if it.Issue.ID == issueID {
			return it, true, nil
		}
	}
	return protocol.Item{}, false, nil
}

// ConversationByFeishu returns the conversation bound to (chat, sender).
func (e *Engine) ConversationByFeishu(chat, user string) (*ConvView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	id, ok := e.st.st.Feishu[chat+"\x00"+user]
	if !ok {
		return nil, false
	}
	conv := e.st.st.Convs[id]
	if conv == nil || conv.User != user {
		return nil, false
	}
	return convView(conv), true
}

// ResolveApprove finds the current candidate head for one issue. Both the Web
// console and Feishu approvals must pass this actual head, never user input.
func (e *Engine) ResolveApprove(ctx context.Context, project, issueID string) (protocol.Item, error) {
	items, err := e.desk.Items(ctx, project)
	if err != nil {
		return protocol.Item{}, causef("desk", e.secrets, err)
	}
	for _, it := range items {
		if it.Issue.ID == issueID {
			if it.Status != "approval" {
				return protocol.Item{}, failStatus(409, "approve", "当前状态 %s 不支持批准", statusText(it.Status))
			}
			if it.PR.Head == "" || it.PR.Merged || it.PR.Closed {
				return protocol.Item{}, failStatus(409, "approve", "没有可批准的候选版本")
			}
			return it, nil
		}
	}
	return protocol.Item{}, failStatus(404, "approve", "未找到该 Issue")
}

// SeeEvent records channel event ids; true means all keys were first
// sightings (any repeat returns false). All keys are persisted in one save:
// on failure the in-memory sightings are undone and the error is reported.
func (e *Engine) SeeEvent(eventIDs ...string) (bool, error) {
	return e.accept(nil, eventIDs...)
}
func (e *Engine) accept(job *fsJob, eventIDs ...string) (bool, error) {
	var keys []string
	for _, id := range eventIDs {
		if id != "" {
			keys = append(keys, id)
		}
	}
	if len(keys) == 0 {
		return true, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var fresh []string
	for _, k := range keys {
		if _, ok := e.st.st.Events[k]; ok {
			return false, nil
		}
		fresh = append(fresh, k)
	}
	for _, k := range fresh {
		e.st.st.Events[k] = eventRecord{At: e.st.now()}
	}
	prev := e.st.st.Queue
	var started *conversation
	if job != nil {
		e.st.st.Queue = append(prev, *job)
		// Bind the first mentioned message before ACK. An unmentioned upload
		// can follow immediately, while this job is queued or downloading.
		if e.cfg.Feishu.socketChat != "" && e.st.st.Feishu[job.Chat+"\x00"+job.Who] == "" {
			if cmd, _ := parseCommand(job.Text); cmd == "" || len(job.Resources) > 0 {
				started = e.st.newConversation("feishu", job.Who, job.Project, job.Chat)
				started.Root = job.Root
			}
		}
	}
	e.st.evict()
	if err := e.st.save(); err != nil {
		e.st.st.Queue = prev
		if started != nil {
			e.st.dropConv(started.ID)
		}
		for _, k := range fresh {
			delete(e.st.st.Events, k)
		}
		return true, err
	}
	return true, nil
}

// Reuse binds the conversation to an open similar candidate the proposer
// explicitly claims instead of creating a new issue. It only records the
// binding on the proposer's own conversation; it never acts on the issue and
// therefore never takes control of someone else's problem.
func (e *Engine) Reuse(ctx context.Context, user, convID string, version int, issueID string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	conv := e.st.st.Convs[convID]
	if conv == nil || conv.User != user {
		return protocol.Issue{}, failStatus(403, "reuse", "会话不存在或当前用户无权操作")
	}
	var d *draft
	for i := range conv.Drafts {
		if conv.Drafts[i].Version == version {
			d = &conv.Drafts[i]
		}
	}
	if d == nil || version != conv.Confirmable {
		return protocol.Issue{}, failStatus(409, "reuse", "草稿版本不存在或已过期")
	}
	if conv.IssueID != "" {
		return protocol.Issue{}, failStatus(409, "reuse", "会话已绑定 Issue #%s", conv.IssueID)
	}
	candidate := false
	for _, dup := range d.Duplicates {
		if dup.ID == issueID {
			candidate = true
			break
		}
	}
	if !candidate {
		return protocol.Issue{}, failStatus(409, "reuse", "该 Issue 不在本版相似候选中，请核对后选择或确认新建")
	}
	item, found, err := e.itemOf(ctx, conv.Project, issueID)
	if err != nil {
		return protocol.Issue{}, err
	}
	if !found {
		return protocol.Issue{}, failStatus(404, "reuse", "未找到该 Issue")
	}
	if item.Issue.Closed {
		return protocol.Issue{}, failStatus(409, "reuse", "该 Issue 已关闭，不能再沿用")
	}
	conv.IssueID = item.Issue.ID
	conv.IssueURL = item.Issue.URL
	conv.Reused = true
	conv.UpdatedAt = e.st.now()
	if err := e.st.save(); err != nil {
		return protocol.Issue{}, err
	}
	return item.Issue, nil
}

// StatusSummary renders one project's open items for plain-text channels.
func (e *Engine) StatusSummary(ctx context.Context, project string) (string, error) {
	items, err := e.desk.Items(ctx, project)
	if err != nil {
		return "", causef("desk", e.secrets, err)
	}
	if len(items) == 0 {
		return "项目 " + project + " 暂无工单", nil
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Issue.ID < items[j].Issue.ID })
	var b strings.Builder
	fmt.Fprintf(&b, "项目 %s 共 %d 张工单：\n", project, len(items))
	for i, it := range items {
		if i >= 8 {
			fmt.Fprintf(&b, "…其余 %d 张略\n", len(items)-8)
			break
		}
		state := statusText(it.Status)
		fmt.Fprintf(&b, "#%s [%s] %s\n", it.Issue.ID, state, clipRunes(it.Issue.Title, 60))
	}
	return strings.TrimSpace(b.String()), nil
}

// Act performs one desk action on behalf of an identified user.
func (e *Engine) Act(ctx context.Context, a protocol.Action) error {
	if err := validAction(a); err != nil {
		return failStatus(400, "action", "%v", err)
	}
	if err := e.desk.Act(ctx, a); err != nil {
		return causef("操作", e.secrets, err)
	}
	return nil
}

func validAction(a protocol.Action) error {
	switch a.Action {
	case "reply", "approve", "pause", "resume", "cancel", "partial":
	default:
		return fmt.Errorf("未知操作 %q", a.Action)
	}
	if a.Action == "approve" && a.Head == "" {
		return fmt.Errorf("approve 需要实际候选 head")
	}
	if (a.Action == "reply" || a.Action == "partial") && strings.TrimSpace(a.Text) == "" {
		return fmt.Errorf("该操作需要文字内容")
	}
	return nil
}

func statusText(s string) string {
	switch s {
	case "available":
		return "待领取"
	case "running":
		return "进行中"
	case "blocked":
		return "受阻"
	case "needs_input":
		return "等待输入"
	case "approval":
		return "待批准"
	case "closed":
		return "已关闭"
	case "paused":
		return "已暂停"
	default:
		return s
	}
}

func trimMessages(conv *conversation) {
	if len(conv.Messages) > maxMessagesPerCov {
		conv.Messages = conv.Messages[len(conv.Messages)-maxMessagesPerCov:]
	}
}

func trimDrafts(conv *conversation) {
	if len(conv.Drafts) > maxDraftsPerConv {
		conv.Drafts = conv.Drafts[len(conv.Drafts)-maxDraftsPerConv:]
	}
}

// lockedConversation finds or creates the caller's conversation. Callers hold
// e.mu. For feishu conversations the key is (chat, sender); root is the topic.
func (e *Engine) lockedConversation(id, project, user, chat, root string) *conversation {
	if id != "" {
		conv := e.st.st.Convs[id]
		if conv == nil || conv.User != user {
			return nil
		}
		if root != "" {
			conv.Root = root
		}
		return conv
	}
	if chat != "" {
		if id, ok := e.st.st.Feishu[chat+"\x00"+user]; ok {
			conv := e.st.st.Convs[id]
			if conv != nil {
				if root != "" && conv.Root == "" {
					conv.Root = root
				}
				return conv
			}
		}
		conv := e.st.newConversation("feishu", user, project, chat)
		conv.Root = root
		e.st.evict()
		return conv
	}
	conv := e.st.newConversation("web", user, project, "")
	e.st.evict()
	return conv
}

// buildPrompt 渲染中文 Markdown 提示词：指令、契约原文、项目、关联 Issue、开放工单、最近 20 条裁剪历史与完整当前消息。
func buildPrompt(conv *conversation, items []protocol.Item, text string, atts []Attachment, contract string, sources ...SourceConfig) string {
	var b strings.Builder
	quote := func(s string) string { return "> " + strings.ReplaceAll(s, "\n", "\n> ") }
	role := func(r string) string {
		if r == "assistant" {
			return "助手"
		}
		return "用户"
	}
	writeMsg := func(label string, m message) {
		b.WriteString(label + "：\n" + quote(m.Text) + "\n")
		for _, a := range m.Attachments {
			if a.ID != "" {
				b.WriteString(quote(fmt.Sprintf("[附件] %s (%s, %d bytes) material_id=%s %s", a.Name, a.ContentType, a.Size, a.ID, a.Description)) + "\n")
			} else {
				b.WriteString(quote("[附件] "+a.Name+"="+a.Ref) + "\n")
			}
		}
		b.WriteString("\n")
	}

	b.WriteString(modelInstructions)
	b.WriteString("\n\n# 背景\n\n## 契约\n\n" + contract + "\n\n")
	b.WriteString("## 项目\n\n" + conv.Project + "\n\n")
	if len(sources) > 0 {
		src := sources[0]
		if src.Revision != "" {
			b.WriteString("这里看到的是部署提交 " + src.Revision + "，可能尚未合入任务执行分支。涉及部署版本时，在工单中注明版本。\n")
		}
		if src.Entry != "" {
			b.WriteString("当前运行的应用入口在 " + src.Entry + "。以这个入口的实际引用为准。\n")
		}
	}
	if conv.IssueID != "" {
		b.WriteString("## 关联 Issue\n\n" + conv.IssueID + "\n\n")
	}
	first := true
	for _, it := range items {
		if it.Issue.Closed {
			continue
		}
		if first {
			b.WriteString("## 开放工单\n\n")
			first = false
		}
		b.WriteString("### Issue " + it.Issue.ID + "\n")
		b.WriteString(quote("标题："+it.Issue.Title) + "\n")
		if len(it.Issue.Labels) > 0 {
			b.WriteString(quote("标签："+strings.Join(it.Issue.Labels, ", ")) + "\n")
		}
		b.WriteString(quote(clipRunes(it.Issue.Body, 300)) + "\n\n")
	}
	hist := conv.Messages
	if len(hist) > 0 {
		hist = hist[:len(hist)-1] // 最新一条已作为当前消息写入
	}
	if len(hist) > 20 {
		hist = hist[len(hist)-20:]
	}
	if len(hist) > 0 {
		b.WriteString("## 最近对话\n\n")
	}
	for _, m := range hist {
		m.Text = clipRunes(m.Text, 2000)
		writeMsg(role(m.Role), m)
	}
	b.WriteString("## 当前消息\n\n")
	writeMsg("用户", message{Role: "user", Text: text, Attachments: atts})
	return b.String()
}

// similarIssues flags open issues whose title/body overlap the draft enough
// to plausibly be the same need. The draft's own created issue is skipped.
func similarIssues(items []protocol.Item, ownIssueID, title, body string) []Duplicate {
	dt := tokens(title + " " + clipRunes(body, 300))
	if len(dt) == 0 {
		return nil
	}
	var out []Duplicate
	seen := map[string]bool{}
	for _, it := range items {
		if it.Issue.Closed || it.Issue.ID == ownIssueID || seen[it.Issue.ID] {
			continue
		}
		it2 := tokens(it.Issue.Title + " " + clipRunes(it.Issue.Body, 300))
		if jaccard(dt, it2) >= 0.3 ||
			(it.Issue.Title != "" && (strings.Contains(title, it.Issue.Title) || strings.Contains(it.Issue.Title, title))) {
			out = append(out, Duplicate{ID: it.Issue.ID, Title: it.Issue.Title})
			seen[it.Issue.ID] = true
		}
	}
	if len(out) > 5 {
		out = out[:5]
	}
	return out
}

// tokens lowercases and splits text into CJK single runes plus latin/digit
// word runs, so both Chinese and English titles compare sensibly.
func tokens(s string) map[string]bool {
	out := map[string]bool{}
	var word []rune
	flush := func() {
		if len(word) > 0 {
			out[string(word)] = true
			word = word[:0]
		}
	}
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.Is(unicode.Han, r):
			flush()
			out[string(r)] = true
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			word = append(word, r)
		default:
			flush()
		}
	}
	flush()
	return out
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for t := range a {
		if b[t] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
