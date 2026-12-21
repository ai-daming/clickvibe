package connector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TalkInput is one user message into the shared intake dialogue.
type TalkInput struct {
	Issue          string       `json:"issue,omitempty"`
	ConversationID string       `json:"conversation_id"`
	Project        string       `json:"project"`
	User           string       `json:"-"`
	Text           string       `json:"text"`
	Attachments    []Attachment `json:"attachments,omitempty"`
}

// Turn is the assistant-side result of one talk round.
type Turn struct {
	Attachments    []Attachment   `json:"attachments,omitempty"`
	ConversationID string         `json:"conversation_id"`
	Question       string         `json:"question,omitempty"`
	Draft          *DraftView     `json:"draft,omitempty"`
	Item           *protocol.Item `json:"item,omitempty"`
	Reply          string         `json:"reply"`
	// ReadyToDevelop carries this round's convergence marker; DevRound is
	// the matching one-round button token. Empty DevRound means there is
	// no valid「开始开发」button right now.
	ReadyToDevelop bool   `json:"ready_to_develop,omitempty"`
	DevRound       string `json:"dev_round,omitempty"`
}

// ConvView is an owner-readable snapshot of a conversation.
type ConvView struct {
	Item       *protocol.Item        `json:"item,omitempty"`
	ID         string                `json:"id"`
	Kind       string                `json:"kind"`
	User       string                `json:"-"`
	Project    string                `json:"project"`
	IssueID    string                `json:"issue_id,omitempty"`
	IssueURL   string                `json:"issue_url,omitempty"`
	Reused     bool                  `json:"reused"`
	ArchivedAt time.Time             `json:"archived_at,omitzero"`
	Messages   []message             `json:"messages"`
	Drafts     []draft               `json:"drafts"`
	Confirms   map[int]confirmRecord `json:"confirms"`
	// DevRound exposes the still-valid start-development token; empty means
	// the channel must not render the button (new message or restart).
	DevRound string `json:"dev_round,omitempty"`
	// Round is the last intake round's live action stream, including its
	// terminal state; nil when no round ran in this process. Runtime-only:
	// a restart mid-round leaves nothing running, so no channel can stay
	// stuck in a loading state.
	Round     *RoundState `json:"round,omitempty"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// Engine is the Server-side Web/Feishu conversation router.
type Engine struct {
	desk protocol.Desk
	cfg  Config
	st   *store
	// rounds delivers ordered round-update notifications outside the
	// engine lock; nil until first use.
	rounds *roundHub

	secrets  []string
	mu       sync.Mutex
	directMu sync.Mutex // serialize direct submissions without locking channel state

	// freshMats 是本轮 registerMaterialsLocked 新登记的附件 ID：写盘冲突
	// 时据此撤销本轮失败登记，绝不触碰更早的有效材料引用。仅在 e.mu 内使用。
	freshMats map[string]bool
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
	secrets := []string{cfg.Feishu.AppSecret, cfg.Feishu.VerificationToken, cfg.Token}
	e := &Engine{
		desk:    desk,
		cfg:     cfg,
		st:      st,
		secrets: secrets,
	}
	if cfg.OnRoundUpdate != nil {
		e.rounds = newRoundHub(cfg.OnRoundUpdate)
	}
	return e, nil
}

// Talk appends one user message and runs one model round (when configured).
// A conversation already bound to an issue never reaches the model: the
// words go to the desk as a comment and the reply is the status template.
func (e *Engine) Talk(ctx context.Context, in TalkInput) (Turn, error) {
	if err := validateConversationInput(in.Project, in.Text, in.Attachments); err != nil {
		return Turn{}, failStatus(400, "input", "%v", err)
	}
	if in.Issue != "" {
		return e.webDevelopment(ctx, in)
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
	if err := e.st.restoreConv(conv); err != nil {
		e.mu.Unlock()
		return Turn{}, err
	}
	if conv.IssueID != "" {
		// An old Web private conversation never turns later words into a
		// public comment: the issue page address is the only Web route that
		// delivers them to the desk.
		e.mu.Unlock()
		return Turn{}, failStatus(409, "talk", "会话已绑定 Issue #%s，请在工单中继续讨论开发", conv.IssueID)
	}
	return e.talkLocked(ctx, conv, in.Text, in.Attachments)
}

// Caller holds e.mu. Membership in an Issue topic does not grant access
// to the original proposer's conversation or their materials.
func (e *Engine) topicBinding(chat, root, user string) *conversation {
	if c := e.st.st.Convs[e.st.st.Feishu[chat+"\x00"+user]]; c != nil && c.Project == e.cfg.Feishu.Project && c.IssueID != "" {
		return c
	}
	if root != "" && strings.HasPrefix(user, fsIDPre+fsChatGrp+":") {
		for _, owner := range e.st.st.Convs {
			if owner.Kind == "feishu" && owner.Project == e.cfg.Feishu.Project && owner.Chat == chat && owner.Root == root && owner.IssueID != "" {
				return owner
			}
		}
	}
	return nil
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
	// Group participants keep separate private drafts and uploads, but
	// once the topic is bound an addressed follow-up belongs to that Issue.
	if err := e.st.restoreConv(conv); err != nil {
		e.mu.Unlock()
		return Turn{}, err
	}
	if conv.IssueID == "" {
		if owner := e.topicBinding(ref.Chat, ref.Root, user); owner != nil {
			conv.IssueID, conv.IssueURL, conv.Reused = owner.IssueID, owner.IssueURL, true
		}
	}
	if conv.IssueID != "" {
		return e.boundTurnLocked(ctx, conv, text, atts, nil)
	}
	return e.talkLocked(ctx, conv, text, atts)
}

// FeishuRef locates a Feishu topic for replies.
type FeishuRef struct {
	OpenID string // authenticated sender from Feishu
	Chat   string
	Root   string // root message id; empty on the very first message
}

// After binding only the original words are posted. Keep attachment
// references and Server replies private to the sender. Enter with e.mu held.
func (e *Engine) boundTurnLocked(ctx context.Context, conv *conversation, text string, atts []Attachment, known *protocol.Item) (Turn, error) {
	if conv.busy {
		e.mu.Unlock()
		return Turn{}, failStatus(409, "talk", "会话正在处理上一条消息，请稍后再试")
	}
	conv.busy = true
	id, project, issue := conv.ID, conv.Project, conv.IssueID
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		conv.busy = false
		e.mu.Unlock()
	}()
	if err := e.saveFiles(id, atts); err != nil {
		return Turn{}, err
	}
	if strings.TrimSpace(text) == "" && len(atts) > 0 {
		text = "[附件]"
	}
	round := rand.Text()
	if err := e.desk.Comment(ctx, project, issue, protocol.Comment{Role: "user", Text: text, RequestID: round}); err != nil {
		return Turn{}, causef("发送评论", e.secrets, err)
	}
	var err error
	if known == nil {
		var current protocol.Item
		current, err = e.desk.Item(ctx, project, issue)
		known = &current
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// A delivered comment is true reactivation: the archived marker goes
	// away with the new message, never on a mere view.
	conv.ArchivedAt = time.Time{}
	if len(atts) > 0 {
		conv.Messages = append(conv.Messages, message{At: e.st.now(), Role: "user", RequestID: round, Attachments: atts})
	}
	reply := known.Reply()
	if err == nil && conv.Kind != "feishu" && reply != "" {
		conv.Messages = append(conv.Messages, message{At: e.st.now(), Role: "server", Text: reply})
	}
	trimMessages(conv)
	conv.UpdatedAt = e.st.now()
	if saveErr := e.st.save(); saveErr != nil {
		return Turn{}, causef("评论已发送，本地记录", e.secrets, saveErr)
	}
	if err != nil {
		return Turn{}, causef("评论已发送，读取工单状态", e.secrets, err)
	}
	return Turn{ConversationID: id, Item: known, Reply: reply}, nil
}

// statusItem reads the desk's current item for one issue. A failed read
// never invents a status: the returned item keeps an empty status, so the
// fixed replies say the status is unconfirmed instead of guessing.
func (e *Engine) statusItem(ctx context.Context, project string, issue protocol.Issue) protocol.Item {
	it, err := e.desk.Item(ctx, project, issue.ID)
	if err != nil {
		return protocol.Item{Project: project, Issue: issue}
	}
	return it
}

// DirectCreate creates an issue without the model. Content-hash request IDs
// make repeated submissions of identical content idempotent.
func (e *Engine) DirectCreate(ctx context.Context, project, title, body string) (protocol.Issue, error) {
	return e.directCreate(ctx, project, title, body, "")
}

func (e *Engine) directCreate(ctx context.Context, project, title, body, user string) (protocol.Issue, error) {
	if err := validateIssueDraft(title, body); err != nil {
		return protocol.Issue{}, failStatus(400, "input", "%v", err)
	}
	if strings.TrimSpace(project) == "" {
		return protocol.Issue{}, failStatus(400, "input", "缺少项目")
	}
	sum := sha256.Sum256([]byte(project + "\x00" + title + "\x00" + body))
	reqID := "direct-" + fmt.Sprintf("%x", sum[:12])
	e.directMu.Lock()
	defer e.directMu.Unlock()
	e.mu.Lock()
	if rec, ok := e.st.st.Creates[reqID]; ok {
		e.mu.Unlock()
		return protocol.Issue{ID: rec.IssueID, Title: rec.Title, Body: rec.Body, URL: rec.URL}, nil
	}
	e.mu.Unlock()
	issue, err := e.desk.Create(ctx, project, strings.TrimSpace(title), strings.TrimSpace(body), reqID)
	if err != nil {
		return protocol.Issue{}, causef("建单", e.secrets, err)
	}
	var receipt string
	if user != "" {
		receipt = e.statusItem(ctx, project, issue).Created()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if user != "" {
		c := e.st.newConversation("web", user, project, "")
		c.IssueID, c.IssueURL = issue.ID, issue.URL
		c.Messages = []message{{Role: "server", At: e.st.now(), Text: receipt}}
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
	// Authenticated owners get the on-demand validated restore; a corrupt
	// archive is reported and kept, never silently replaced or recreated.
	// Read-only views restore on a shallow copy: the real store keeps the
	// archive untouched, so an unrelated save can never seal away or lose
	// online content. Continuing the talk, confirming or reusing restores
	// the conversation in place.
	if conv.Archived != nil {
		view := *conv
		if err := e.st.restoreConv(&view); err != nil {
			return nil, err
		}
		return convView(&view), nil
	}
	return convView(conv), nil
}

// Conversations lists the caller's conversations, newest first.
func (e *Engine) Conversations(user string) []ConvView {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []ConvView
	for _, c := range e.st.st.Convs {
		if c.User == user && c.Kind != "development" {
			out = append(out, *convView(c))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

func convView(c *conversation) *ConvView {
	v := &ConvView{
		ID:         c.ID,
		Kind:       c.Kind,
		User:       c.User,
		Project:    c.Project,
		IssueID:    c.IssueID,
		IssueURL:   c.IssueURL,
		Reused:     c.Reused,
		ArchivedAt: c.ArchivedAt,
		UpdatedAt:  c.UpdatedAt,
		Confirms:   map[int]confirmRecord{},
	}
	if c.round != nil {
		snap := c.round.snapshot()
		v.Round = &snap
	}
	v.Messages = append(v.Messages, c.Messages...)
	// Only the confirmable draft or already confirmed drafts are visible;
	// older expired versions must not keep showing a confirm button.
	for _, d := range c.Drafts {
		d.RequestID = ""
		d.IssueDigest = ""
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
	v.DevRound = c.DevRound
	return v
}

// itemOf fetches one issue's current item through the desk's single-issue
// query — never a project-wide scan. found is false only when the desk says
// the issue is unknown; any other read failure is returned as an error.
func (e *Engine) itemOf(ctx context.Context, project, issueID string) (protocol.Item, bool, error) {
	it, err := e.desk.Item(ctx, project, issueID)
	if err != nil {
		if errors.Is(err, protocol.ErrIssueNotFound) {
			return protocol.Item{}, false, nil
		}
		return protocol.Item{}, false, causef("desk", e.secrets, err)
	}
	return it, true, nil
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
	// On-demand validated restore for the Feishu routing view, on a shallow
	// copy: the real archive stays in place and only a continuing message
	// restores the conversation. A corrupt archive keeps the conversation
	// visible with its identity and marker (empty content) and never blocks
	// other conversations.
	if conv.Archived != nil {
		view := *conv
		if err := e.st.restoreConv(&view); err != nil {
			return convView(conv), true
		}
		return convView(&view), true
	}
	return convView(conv), true
}

// ResolveApprove finds the candidate shown in the Web Console.
func (e *Engine) ResolveApprove(ctx context.Context, project, issueID string) (protocol.Item, error) {
	item, found, err := e.itemOf(ctx, project, issueID)
	if err != nil {
		return protocol.Item{}, err
	}
	if !found {
		return protocol.Item{}, failStatus(404, "approve", "未找到该 Issue")
	}
	return item, checkCandidate(item)
}

// Both chat and explicit approvals bind the version the user is acting on.
// Server.Act checks the same candidate again at write time.
func checkCandidate(it protocol.Item) error {
	if it.Status != "approval" {
		return failStatus(409, "approve", "当前状态 %s 不支持批准", statusText(it.Status))
	}
	if it.PR.Head == "" || it.PR.Merged || it.PR.Closed {
		return failStatus(409, "approve", "没有可批准的候选版本")
	}
	return nil
}

// SeeEvent records channel event ids; true means all keys were first
// sightings (any repeat returns false). All keys are persisted in one save:
// on failure the in-memory sightings are undone and the error is reported.
func (e *Engine) SeeEvent(eventIDs ...string) (bool, error) {
	return e.accept(nil, eventIDs...)
}
func (e *Engine) accept(job *fsJob, eventIDs ...string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.acceptLocked(job, eventIDs...)
}

func (e *Engine) acceptLocked(job *fsJob, eventIDs ...string) (bool, error) {
	var keys []string
	for _, id := range eventIDs {
		if id != "" {
			keys = append(keys, id)
		}
	}
	if len(keys) == 0 {
		return true, nil
	}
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
		// Reserve room for bound topics even when discussion is unavailable.
		if len(prev) >= fsQueueSize && (len(prev) >= 2*fsQueueSize || e.topicBinding(job.Chat, job.Root, job.Who) == nil) {
			for _, k := range fresh {
				delete(e.st.st.Events, k)
			}
			return false, failf("queue", "飞书队列已满")
		}
		e.st.st.Queue = append(prev, *job)
		// Bind the first mentioned message before ACK. An unmentioned upload
		// can follow immediately, while this job is queued or downloading.
		if e.cfg.Feishu.socketChat != "" && e.st.st.Feishu[job.Chat+"\x00"+job.Who] == "" {
			started = e.st.newConversation("feishu", job.Who, job.Project, job.Chat)
			started.Root = job.Root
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
	case "adopt_body", "reject_body":
		return fmt.Errorf("正文修改须由原提出人通过工单确认入口处理")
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
			if conv != nil && conv.Project == project {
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

// commentMessages converts desk comments into history messages, merging the
// reader's own local attachment bytes onto their comment round by the unique
// request ID. Returned messages carry no request ID: attachments are attached
// in place and private identities are never exposed.
// Private Server replies appear only in their owner’s Web thread.
func commentMessages(cs []protocol.Comment, local []message) []message {
	atts := map[string][]Attachment{}
	for _, m := range local {
		if m.RequestID != "" && len(m.Attachments) > 0 {
			atts[m.RequestID] = append(atts[m.RequestID], m.Attachments...)
		}
	}
	out := make([]message, 0, len(cs))
	for _, c := range cs {
		if strings.TrimSpace(c.Text) == "" {
			continue
		}
		out = append(out, message{At: c.At, Role: c.Role, Text: c.Text, Attachments: atts[c.RequestID]})
	}
	for _, m := range local {
		if m.Role == "server" {
			out = append(out, message{At: m.At, Role: m.Role, Text: m.Text})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// Reuse binds the conversation to an open similar candidate the proposer
// explicitly claims instead of creating a new issue. It only records the
// binding on the proposer's own conversation; it never acts on the issue and
// therefore never takes control of someone else's problem.
func (e *Engine) Reuse(ctx context.Context, user, convID string, version int, issueID string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c := e.st.st.Convs[convID]; c != nil && c.User == user && (c.busy || c.Pending != nil) {
		return protocol.Issue{}, busy
	}
	item, err := e.reuseLocked(ctx, user, convID, version, issueID)
	return item.Issue, err
}

func (e *Engine) reuseLocked(ctx context.Context, user, convID string, version int, issueID string) (protocol.Item, error) {
	conv := e.st.st.Convs[convID]
	if conv == nil || conv.User != user {
		return protocol.Item{}, failStatus(403, "reuse", "会话不存在或当前用户无权操作")
	}
	// Permission is checked first; only then is the archive validated and
	// restored, so the draft versions are readable at all.
	if err := e.st.restoreConv(conv); err != nil {
		return protocol.Item{}, err
	}
	var d *draft
	for i := range conv.Drafts {
		if conv.Drafts[i].Version == version {
			d = &conv.Drafts[i]
		}
	}
	if d == nil || version != conv.Confirmable {
		return protocol.Item{}, failStatus(409, "reuse", "草稿版本不存在或已过期")
	}
	if conv.IssueID != "" {
		return protocol.Item{}, failStatus(409, "reuse", "会话已绑定 Issue #%s", conv.IssueID)
	}
	candidate := false
	for _, dup := range d.Duplicates {
		if dup.ID == issueID {
			candidate = true
			break
		}
	}
	if !candidate {
		return protocol.Item{}, failStatus(409, "reuse", "该 Issue 不在本版相似候选中，请核对后选择或确认新建")
	}
	item, found, err := e.itemOf(ctx, conv.Project, issueID)
	if err != nil {
		return protocol.Item{}, err
	}
	if !found {
		return protocol.Item{}, failStatus(404, "reuse", "未找到该 Issue")
	}
	if item.Issue.Closed {
		return protocol.Item{}, failStatus(409, "reuse", "该 Issue 已关闭，不能再沿用")
	}
	conv.IssueID = item.Issue.ID
	conv.IssueURL = item.Issue.URL
	conv.Reused = true
	conv.ArchivedAt = time.Time{} // 绑定是真正的重新激活
	conv.UpdatedAt = e.st.now()
	if err := e.st.save(); err != nil {
		return protocol.Item{}, err
	}
	return item, nil
}
