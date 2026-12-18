package intake

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

//go:embed issue-contract.md
var issueContract string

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
	Item      *protocol.Item        `json:"item,omitempty"`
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
	if conv.IssueID != "" {
		// An old Web private conversation never turns later words into a
		// public comment: the issue page address is the only Web route that
		// delivers them to the desk.
		e.mu.Unlock()
		return Turn{}, failStatus(409, "talk", "会话已绑定 Issue #%s，请在工单中继续讨论开发", conv.IssueID)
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
	// Group participants keep separate private drafts and uploads, but
	// once the topic is bound an addressed follow-up belongs to that Issue.
	if conv.IssueID == "" && ref.Root != "" && strings.HasPrefix(user, fsIDPre+fsChatGrp+":") {
		for _, owner := range e.st.st.Convs {
			if owner.Kind == "feishu" && owner.Project == conv.Project && owner.Chat == conv.Chat && owner.Root == ref.Root && owner.IssueID != "" {
				conv.IssueID, conv.IssueURL, conv.Reused = owner.IssueID, owner.IssueURL, true
				break
			}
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

// talkLocked runs one model round for an unbound conversation. Callers enter
// holding e.mu. The talk lock is released across the slow model call: a
// second message for the same conversation is refused as busy instead of
// queueing, and no mutable conversation field is read outside the lock. Any
// new user message immediately invalidates the previously drafted version,
// even when this round ends in a question or an error.
func (e *Engine) talkLocked(ctx context.Context, conv *conversation, text string, atts []Attachment) (Turn, error) {
	if conv.busy {
		e.mu.Unlock()
		return Turn{}, failStatus(409, "talk", "会话正在处理上一条消息，请稍后再试")
	}
	if err := e.saveFiles(conv.ID, atts); err != nil {
		e.mu.Unlock()
		return Turn{}, err
	}
	conv.busy = true
	pending := conv.Confirmable
	conv.Confirmable = 0
	conv.UpdatedAt = e.st.now()
	release := func(err error) (Turn, error) {
		conv.busy = false
		e.mu.Unlock()
		return Turn{}, err
	}
	conv.Messages = append(conv.Messages, message{At: e.st.now(), Role: "user", Text: text, Attachments: atts})
	trimMessages(conv)
	if len(e.cfg.Model) == 0 {
		saveErr := e.st.save()
		conv.busy = false
		e.mu.Unlock()
		if saveErr != nil {
			return Turn{}, saveErr
		}
		return Turn{ConversationID: conv.ID}, failStatus(400, "model", "模型未配置，无法自动起草；请使用直接建单")
	}
	items, err := e.items(ctx, conv.Project)
	if err != nil {
		return release(err)
	}
	actions := newChatActions(conv, pending)
	var hist []message
	if n := len(conv.Messages); n > 0 {
		hist = conv.Messages[:n-1] // 最新一条已作为当前消息写入
	}
	prompt := buildPrompt(conv, items, hist, text, atts, issueContract) + actions.context()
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
	out, runErr := e.model.discuss(ctx, prompt, text, open, media, actions)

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
	case actions.request.Action != "" && strings.TrimSpace(out.Question) == "":
		item, reply, aerr := actions.apply(ctx, e, conv)
		if aerr != nil {
			return Turn{}, aerr
		}
		turn.Item, turn.Reply = item, reply
	case strings.TrimSpace(out.Question) != "":
		turn.Question = strings.TrimSpace(out.Question)
		turn.Reply = turn.Question
	case strings.TrimSpace(out.Title) != "" || strings.TrimSpace(out.Body) != "":
		if err := validateIssueDraft(out.Title, out.Body); err != nil {
			return Turn{}, failStatus(422, "model", "草稿不完整: %v", err)
		}
		dups, derr := validateDuplicates(items, out.Duplicates)
		if derr != nil {
			return Turn{}, derr
		}
		d := draft{
			Version:     conv.NextVersion,
			RequestID:   rand.Text(),
			Title:       strings.TrimSpace(out.Title),
			Body:        strings.TrimSpace(out.Body),
			At:          e.st.now(),
			Duplicates:  dups,
			IssueDigest: issueDigest(items),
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
				// The create already succeeded; one status read keeps the reply
				// honest, and a failed read still reports the created issue.
				item := e.statusItem(ctx, conv.Project, issue)
				turn.Item = &item
				turn.Reply = item.Created()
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
	role := "assistant"
	if turn.Item != nil {
		role = "server"
	}
	conv.Messages = append(conv.Messages, message{At: e.st.now(), Role: role, Text: turn.Reply, DraftVersion: preview, Attachments: turn.Attachments})
	trimMessages(conv)
	conv.UpdatedAt = e.st.now()
	if err := e.st.save(); err != nil {
		return Turn{}, err
	}
	return turn, nil
}

func draftHint(d *DraftView) string {
	if len(d.Duplicates) == 0 {
		return "\n可以继续讨论，确定后直接告诉我是否开工。"
	}
	var ids []string
	for _, dup := range d.Duplicates {
		ids = append(ids, "#"+dup.ID+" "+clipRunes(dup.Title, 40))
	}
	return "\n相似 Issue：" + strings.Join(ids, "、") + "。是沿用已有工单，还是单独新建？"
}

func draftReplyText(d *DraftView) string {
	return fmt.Sprintf("【草稿 v%d】\n标题：%s\n正文：\n%s%s", d.Version, d.Title, d.Body, draftHint(d))
}

// Confirm creates the issue for one draft version. The same version always
// maps to the same desk request ID, so retries, double clicks and restarts
// converge on one creation. ack must name every stored duplicate.
func (e *Engine) Confirm(ctx context.Context, user, convID string, version int, ack []string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[convID]
	fresh := c != nil && c.IssueID == ""
	issue, err := e.confirmLocked(ctx, user, convID, version, ack)
	if err == nil && fresh {
		e.createdWeb(ctx, c, issue)
		err = e.st.save()
	}
	return issue, err
}

func (e *Engine) confirmLocked(ctx context.Context, user, convID string, version int, ack []string) (protocol.Issue, error) {
	conv := e.st.st.Convs[convID]
	if conv == nil || conv.User != user {
		return protocol.Issue{}, failStatus(403, "confirm", "会话不存在或当前用户无权操作")
	}
	if conv.busy {
		return protocol.Issue{}, failStatus(409, "confirm", "正在复核查重结果，请稍后重试")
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
	items, err := e.desk.Items(ctx, conv.Project)
	if err != nil {
		return protocol.Issue{}, causef("desk", e.secrets, err)
	}
	if digest := issueDigest(items); digest != d.IssueDigest {
		project, title, body := conv.Project, d.Title, d.Body
		conv.busy = true
		e.mu.Unlock()
		ids, err := e.recheckDuplicates(ctx, project, title, body, items)
		e.mu.Lock()
		if e.st.st.Convs[convID] != conv {
			return protocol.Issue{}, failStatus(409, "confirm", "复核期间会话发生变化，请稍后重试")
		}
		conv.busy = false
		if err != nil {
			return protocol.Issue{}, err
		}
		if version != conv.Confirmable || conv.IssueID != "" {
			return protocol.Issue{}, failStatus(409, "confirm", "草稿版本不存在或已过期")
		}
		latest, err := e.desk.Items(ctx, conv.Project)
		if err != nil {
			return protocol.Issue{}, causef("desk", e.secrets, err)
		}
		latestDigest := issueDigest(latest)
		if latestDigest != digest {
			return protocol.Issue{}, failStatus(409, "confirm", "复核期间工单列表再次变化，请稍后重试")
		}
		dups, err := validateDuplicates(latest, ids)
		if err != nil {
			return protocol.Issue{}, err
		}
		d.Duplicates = dups
		d.IssueDigest = latestDigest
		if err := e.st.save(); err != nil {
			return protocol.Issue{}, err
		}
		if err := ackDuplicates(d, ack); err != nil {
			return protocol.Issue{}, err
		}
	}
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
	// The create is the answer here; callers that need the current status
	// read it once through statusItem and report a failed read honestly.
	return issue, nil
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
	e.mu.Lock()
	defer e.mu.Unlock()
	if rec, ok := e.st.st.Creates[reqID]; ok {
		return protocol.Issue{ID: rec.IssueID, Title: rec.Title, Body: rec.Body, URL: rec.URL}, nil
	}
	issue, err := e.desk.Create(ctx, project, strings.TrimSpace(title), strings.TrimSpace(body), reqID)
	if err != nil {
		return protocol.Issue{}, causef("建单", e.secrets, err)
	}
	if user != "" {
		c := e.st.newConversation("web", user, project, "")
		c.IssueID, c.IssueURL = issue.ID, issue.URL
		e.createdWeb(ctx, c, issue)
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
		if c.User == user && c.Kind != "development" {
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

func findItem(list []protocol.Item, issueID string) (protocol.Item, bool) {
	for _, it := range list {
		if it.Issue.ID == issueID {
			return it, true
		}
	}
	return protocol.Item{}, false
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

// Reuse binds the conversation to an open similar candidate the proposer
// explicitly claims instead of creating a new issue. It only records the
// binding on the proposer's own conversation; it never acts on the issue and
// therefore never takes control of someone else's problem.
func (e *Engine) Reuse(ctx context.Context, user, convID string, version int, issueID string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	item, err := e.reuseLocked(ctx, user, convID, version, issueID)
	return item.Issue, err
}

func (e *Engine) reuseLocked(ctx context.Context, user, convID string, version int, issueID string) (protocol.Item, error) {
	conv := e.st.st.Convs[convID]
	if conv == nil || conv.User != user {
		return protocol.Item{}, failStatus(403, "reuse", "会话不存在或当前用户无权操作")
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
	conv.UpdatedAt = e.st.now()
	if err := e.st.save(); err != nil {
		return protocol.Item{}, err
	}
	return item, nil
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
	case "starting":
		return "启动中"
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
	case "cancelled":
		return "已取消"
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

// buildPrompt 渲染中文 Markdown 提示词：指令、契约原文、项目、开放工单、最近 20 条裁剪历史与完整当前消息。
// Only unbound conversations reach the model; there is no bound variant.
// hist is the history excluding the current input.
func buildPrompt(conv *conversation, items []protocol.Item, hist []message, text string, atts []Attachment, contract string) string {
	var b strings.Builder
	quote := func(s string) string { return "> " + strings.ReplaceAll(s, "\n", "\n> ") }
	role := func(r string) string {
		switch r {
		case "assistant":
			return "助手"
		case "lead":
			return "开发"
		default:
			return "用户"
		}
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
		b.WriteString(quote(clipRunes(it.Issue.Body, 300)) + "\n")
		b.WriteString(quote("状态："+statusText(it.Status)+" "+it.Status+" "+clipRunes(it.Detail, 1200)) + "\n")
		if it.PR.Head != "" {
			b.WriteString(quote("PR："+it.PR.URL+" 候选 "+it.PR.Head) + "\n")
		}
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
