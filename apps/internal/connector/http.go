package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

//go:embed console.html
var consoleHTML []byte

//go:embed console.css
var consoleCSS []byte

//go:embed console.js
var consoleJS []byte

//go:embed snapshot.js
var snapshotJS []byte

//go:embed collaboration.js
var collaborationJS []byte

//go:embed status.js
var statusJS []byte

//go:embed storage.js
var storageJS []byte

// versionPlaceholder in console.html is replaced at serve time with the
// build-injected deployment version (buildinfo.Version).
const versionPlaceholder = "__CV_VERSION__"

const (
	sidCookie = "cv_intake_sid"
	maxBody   = 2 << 20 // 2 MiB request body cap

	maxAttachmentNameRunes = 200
	maxAttachmentRefRunes  = 2000
)

// New builds the standalone intake handler mounted at the parent server's
// root. The parent performs Bearer/Basic authentication on everything except
// /feishu/webhook, whose verification token this package checks itself.
func New(desk protocol.Desk, cfg Config) (*Handler, error) {
	cfg.health = newChannelHealth(cfg)
	eng, err := newEngine(desk, cfg)
	if err != nil {
		return nil, err
	}
	h := &Handler{eng: eng, cfg: cfg}
	if d, ok := eng.desk.(interface {
		OnIssueMessageDeferred(func(protocol.Item, protocol.Comment))
	}); ok {
		d.OnIssueMessageDeferred(eng.notifyWeb)
	} else {
		eng.desk.OnIssueMessage(eng.notifyWeb)
	}
	if cfg.Feishu.enabled() {
		h.feishu = newFeishuHub(eng, cfg.Feishu)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.console)
	mux.HandleFunc("GET /console.css", h.asset("text/css; charset=utf-8", consoleCSS))
	mux.HandleFunc("GET /console.js", h.asset("text/javascript; charset=utf-8", consoleJS))
	mux.HandleFunc("GET /snapshot.js", h.asset("text/javascript; charset=utf-8", snapshotJS))
	mux.HandleFunc("GET /collaboration.js", h.asset("text/javascript; charset=utf-8", collaborationJS))
	mux.HandleFunc("GET /status.js", h.asset("text/javascript; charset=utf-8", statusJS))
	mux.HandleFunc("GET /storage.js", h.asset("text/javascript; charset=utf-8", storageJS))
	mux.HandleFunc("GET /api/projects", h.api(h.projects))
	mux.HandleFunc("GET /api/items", h.api(h.items))
	mux.HandleFunc("GET /api/conversations", h.api(h.conversations))
	mux.HandleFunc("GET /api/conversations/{id}", h.api(h.conversation))
	mux.HandleFunc("GET /api/conversations/{id}/materials/{mid}", h.api(h.material))
	mux.HandleFunc("POST /api/conversations/talk", h.api(h.talk))
	mux.HandleFunc("POST /api/conversations/confirm", h.api(h.confirm))
	mux.HandleFunc("POST /api/conversations/start", h.api(h.start))
	mux.HandleFunc("GET /api/issues/discussion", h.api(h.discussion))
	mux.HandleFunc("POST /api/issues/body", h.api(h.bodyDecision))
	mux.HandleFunc("POST /api/actions", h.api(h.actions))
	mux.HandleFunc("GET /api/logs", h.api(h.logs))
	mux.HandleFunc("GET /api/logs/export", h.api(h.logsExport))
	mux.HandleFunc("POST /api/logs/artifact/pin", h.api(h.artifactPin))
	mux.HandleFunc("GET /api/posts", h.api(h.posts))
	mux.HandleFunc("POST /feishu/webhook", h.feishuWebhook)
	mux.HandleFunc("GET /feishu/webhook", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "webhook 仅接受 POST"})
	})
	h.Handler = limitBody(mux)
	return h, nil
}

// Handler serves the Web console and the Feishu webhook on shared engine
// state.
type Handler struct {
	http.Handler
	eng    *Engine
	cfg    Config
	feishu *feishuHub // nil when the Feishu channel is disabled
}

// ApprovedMaterial 转发引擎的按 ID 材料读取，供父 Server 的受 claim 与
// 确认记录约束的交接证据入口使用；不暴露其它会话或材料。
func (h *Handler) ApprovedMaterial(id string) (dialog.Attachment, []byte, error) {
	return h.eng.ApprovedMaterial(id)
}

// ApprovedGrant 转发引擎的确认记录授权事实：工单确认时的来源会话、项目、
// 版本与正文。工单正文只用于展示，授权事实以确认记录为准。
func (h *Handler) ApprovedGrant(issueID string) (intake.EvidenceGrant, error) {
	return h.eng.ApprovedGrant(issueID)
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			limit := int64(maxBody)
			if isUpload(r) {
				limit += webMaterialBytes
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// console serves the embedded single-page console. Its stylesheet and
// scripts are embedded assets served beside it, so no page grows into one
// unmaintainable file.
func (h *Handler) console(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// The footer shows the deployed version: the same build-time identifier
	// injected into every binary by apps/build.sh (git describe), so the page
	// always matches the running build.
	w.Write(bytes.Replace(consoleHTML, []byte(versionPlaceholder), []byte(html.EscapeString(buildinfo.Version)), 1))
}

// asset serves one embedded console asset. The console hot-upgrades with the
// server, so assets reload on every navigation and are never sniffed.
func (h *Handler) asset(contentType string, b []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(b)
	}
}

// api wraps an authenticated-by-parent API endpoint: it resolves the caller's
// identity (Basic username, Bearer digest or a random HttpOnly sid cookie) and
// enforces the same-site, JSON-content-type contract for state-changing
// requests.
func (h *Handler) api(fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := identify(w, r)
		if r.Method == http.MethodPost {
			if !sameSiteOK(r) {
				writeErr(w, failStatus(403, "http", "拒绝跨站请求"))
				return
			}
			ct := r.Header.Get("Content-Type")
			mediaType, _, err := mime.ParseMediaType(ct)
			if err != nil || mediaType != "application/json" && !isUpload(r) {
				writeErr(w, failStatus(415, "http", "请求体必须为 application/json"))
				return
			}
		}
		fn(w, r, user)
	}
}

// identify resolves the web user from the parent server's preserved Basic
// username, a Bearer token digest, or a server-issued sid cookie. The client
// can never claim an identity. Identity keys carry distinct prefixes
// (web:basic: / web:bearer: / web:sid:) so Basic users, token callers and
// browser sessions can never collide with each other or with feishu:
// identities.
const (
	prefixBasic  = "web:basic:"
	prefixBearer = "web:bearer:"
	prefixSID    = "web:sid:"
)

func identify(w http.ResponseWriter, r *http.Request) (user string, setCookie bool) {
	if user, _, ok := r.BasicAuth(); ok && user != "" {
		return prefixBasic + user, false
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		token := strings.TrimPrefix(auth, "Bearer ")
		if token != "" {
			sum := sha256.Sum256([]byte(token))
			return prefixBearer + hex.EncodeToString(sum[:6]), false
		}
	}
	if c, err := r.Cookie(sidCookie); err == nil && validSID(c.Value) {
		return prefixSID + c.Value, false
	}
	sid, err := newSID()
	if err != nil {
		return "", false
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sidCookie,
		Value:    sid,
		Path:     "/",
		MaxAge:   180 * 24 * 3600,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	return sid, true
}

func newSID() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func validSID(s string) bool {
	if len(s) != 48 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// sameSiteOK rejects cross-site state-changing requests: browsers send
// Sec-Fetch-Site, non-browser JSON callers usually send a same-origin Origin
// or none at all.
func sameSiteOK(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
	default:
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return true
}

// artifactPinner is the small desk capability the pin action delegates
// to: the Server implements it; other Desk implementers simply do not.
type artifactPinner interface {
	PinArtifact(project, issue, digest string) error
}

// artifactPin marks one artifact digest for explicit long-term keep. The
// action rides the same authenticated, same-site, JSON contract as every
// other state-changing endpoint; the console posts {}. Each artifact
// state answers distinctly: success 200, gone 410, a damaged archive 500,
// an unknown digest 404 — each with one bounded, redacted reason.
func (h *Handler) artifactPin(w http.ResponseWriter, r *http.Request, _ string) {
	pin, ok := h.eng.desk.(artifactPinner)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "此部署不支持长期保留标记"})
		return
	}
	q := r.URL.Query()
	digest := q.Get("digest")
	if len(digest) != 64 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "无效的成果摘要"})
		return
	}
	if _, err := hex.DecodeString(digest); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "无效的成果摘要"})
		return
	}
	err := pin.PinArtifact(q.Get("project"), q.Get("issue"), digest)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到该成果"})
	case errors.Is(err, protocol.ErrArtifactGone):
		writeJSON(w, http.StatusGone, map[string]string{"error": "成果已过期"})
	default:
		writeErr(w, err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	if pe, ok := err.(*phaseErr); ok && pe.Status > 0 {
		status = pe.Status
	}
	writeJSON(w, status, map[string]string{"error": redact(obs.HTTPError(w, err.Error()), nil)})
}

func decodeJSON(r *http.Request, v any) error {
	return decodeSingle(r.Body, v)
}
func decodeSingle(rd io.Reader, v any) error {
	dec := json.NewDecoder(rd)
	if err := dec.Decode(v); err != nil {
		return failStatus(400, "http", "请求体不是有效 JSON")
	}
	// A second Decode must hit EOF: dec.More() alone lets trailing "]" or
	// "}" through because they look like the start of another value.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return failStatus(400, "http", "请求体在 JSON 之后有多余内容")
	}
	return nil
}

// ---- API handlers ----

func (h *Handler) projects(w http.ResponseWriter, r *http.Request, _ string) {
	writeJSON(w, 200, map[string]any{
		"projects":      h.eng.desk.Projects(),
		"model_enabled": h.eng.cfg.Intake.URL != "",
	})
}

func (h *Handler) items(w http.ResponseWriter, r *http.Request, _ string) {
	items, err := h.eng.desk.Items(r.Context(), r.URL.Query().Get("project"))
	if err != nil {
		writeErr(w, causef("desk", nil, err))
		return
	}
	if items == nil {
		items = []protocol.Item{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

func (h *Handler) conversations(w http.ResponseWriter, r *http.Request, user string) {
	writeJSON(w, 200, map[string]any{"conversations": h.eng.Conversations(user)})
}

func (h *Handler) conversation(w http.ResponseWriter, r *http.Request, user string) {
	conv, err := h.eng.Conversation(user, r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, conv)
}

type talkRequest struct {
	Issue          string `json:"issue"`
	Project        string `json:"project"`
	ConversationID string `json:"conversation_id"`
	Text           string `json:"text"`
	// ClientRef is the new conversation's first-round correlation reference
	// generated by the Web console; the engine echoes it back on the round.
	ClientRef   string       `json:"client_ref"`
	Attachments []attachment `json:"attachments"`
}

type attachment struct {
	Name string `json:"name"`
	Ref  string `json:"ref"`
}

func (h *Handler) talk(w http.ResponseWriter, r *http.Request, user string) {
	var req talkRequest
	files, err := parseTalk(r, &req)
	if err != nil {
		writeErr(w, err)
		return
	}
	// Attachment names and refs are validated, never silently clipped: an
	// over-long or over-many submission is rejected so the user can fix it.
	if len(req.Attachments)+len(files) > maxAttachments {
		writeErr(w, failStatus(400, "input", "附件引用最多 %d 个", maxAttachments))
		return
	}
	atts := make([]Attachment, 0, len(req.Attachments))
	for _, a := range req.Attachments {
		name, ref := strings.TrimSpace(a.Name), strings.TrimSpace(a.Ref)
		if name == "" || ref == "" {
			writeErr(w, failStatus(400, "input", "附件引用必须同时包含名称与可核实地址"))
			return
		}
		if len([]rune(name)) > maxAttachmentNameRunes {
			writeErr(w, failStatus(400, "input", "附件名称超过 %d 字上限", maxAttachmentNameRunes))
			return
		}
		if len([]rune(ref)) > maxAttachmentRefRunes {
			writeErr(w, failStatus(400, "input", "附件引用超过 %d 字上限", maxAttachmentRefRunes))
			return
		}
		atts = append(atts, Attachment{Name: name, Ref: ref})
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.eng.cfg.timeout()+10*time.Second)
	defer cancel()
	turn, err := h.eng.Talk(ctx, TalkInput{
		ConversationID: req.ConversationID,
		Issue:          strings.TrimSpace(req.Issue),
		Project:        strings.TrimSpace(req.Project),
		User:           user,
		Text:           req.Text,
		ClientRef:      req.ClientRef,
		Attachments:    append(atts, files...),
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, turn)
}

// startRequest is one explicit「开始开发」button click: the round token
// binds the click to the exact discussion round the button was shown for.
type startRequest struct {
	ConversationID string `json:"conversation_id"`
	Round          string `json:"round"`
}

func (h *Handler) start(w http.ResponseWriter, r *http.Request, user string) {
	var req startRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if strings.TrimSpace(req.ConversationID) == "" || strings.TrimSpace(req.Round) == "" {
		writeErr(w, failStatus(400, "input", "缺少会话或按钮标识"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.eng.cfg.timeout()+10*time.Second)
	defer cancel()
	turn, err := h.eng.StartDevelopment(ctx, user, strings.TrimSpace(req.ConversationID), strings.TrimSpace(req.Round))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, turn)
}

type confirmRequest struct {
	ConversationID string   `json:"conversation_id"`
	Version        int      `json:"version"`
	Ack            []string `json:"ack"`
	// Reuse selects an existing duplicate issue to adopt instead of creating
	// a new one. Empty means explicit new creation.
	Reuse string `json:"reuse"`
}

func (h *Handler) confirm(w http.ResponseWriter, r *http.Request, user string) {
	var req confirmRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	var (
		issue protocol.Issue
		err   error
	)
	if strings.TrimSpace(req.Reuse) != "" {
		issue, err = h.eng.Reuse(r.Context(), user, req.ConversationID, req.Version, strings.TrimSpace(req.Reuse))
	} else {
		issue, err = h.eng.Confirm(r.Context(), user, req.ConversationID, req.Version, req.Ack)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"issue": issue})
}

type actionRequest struct {
	Project string `json:"project"`
	Issue   string `json:"issue"`
	Action  string `json:"action"`
	Text    string `json:"text"`
	// Head is the candidate head the user saw in the console. Approve is
	// only executed when it exactly matches the current desk head.
	ExpectedStatus string `json:"expected_status"`
	Head           string `json:"head"`
	// RequestID is the console-generated correlation id for this one
	// manual operation; absent means the connector assigns a fresh one.
	RequestID string `json:"request_id"`
}

// bodyDecision is the explicit Web entry for the original proposer's body
// proposal decision. Identity comes from the authenticated session, never
// from the request body. Accept must be explicit: a request that does not
// clearly say accept or reject is refused, never defaulted.
type bodyDecisionRequest struct {
	Project string `json:"project"`
	Issue   string `json:"issue"`
	Accept  *bool  `json:"accept"`
	// Digest is the proposal token the user saw; it binds the decision to
	// that exact proposal.
	Digest string `json:"digest"`
	Text   string `json:"text"`
	// RequestID is the console-generated correlation id for this decision.
	RequestID string `json:"request_id"`
}

func (h *Handler) bodyDecision(w http.ResponseWriter, r *http.Request, user string) {
	var req bodyDecisionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.Accept == nil {
		writeErr(w, failStatus(400, "body", "缺少明确的接受或拒绝"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.eng.cfg.timeout()+10*time.Second)
	defer cancel()
	if err := h.eng.DecideBodyWithRequest(ctx, user, req.Project, req.Issue, *req.Accept, strings.TrimSpace(req.Digest), req.Text, strings.TrimSpace(req.RequestID)); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// actions performs one desk action. Approve requires the head the user saw
// to still be the desk's actual candidate head; any mismatch is rejected
// before desk.Act runs.
func (h *Handler) actions(w http.ResponseWriter, r *http.Request, user string) {
	var req actionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	requestID := strings.TrimSpace(req.RequestID)
	if requestID == "" {
		requestID = newManualRequestID()
	}
	a := protocol.Action{
		Project: strings.TrimSpace(req.Project),
		Issue:   strings.TrimSpace(req.Issue),
		Action:  strings.TrimSpace(req.Action),
		Text:    req.Text, ExpectedStatus: req.ExpectedStatus,
		RequestID: requestID, Source: "web", Actor: user,
	}
	if a.Action == "approve" {
		seen := strings.TrimSpace(req.Head)
		a.Head = seen
		item, err := h.eng.ResolveApprove(r.Context(), a.Project, a.Issue)
		if err != nil {
			recordManualAudit(r.Context(), h.eng.desk,
				manualAuditEvent(a, "rejected", errMessage(err, h.eng.secrets), "批准未执行"),
				h.eng.secrets, h.eng.logf)
			writeErr(w, err)
			return
		}
		if seen != item.PR.Head {
			conflict := failStatus(409, "approve", "提交的 head 与当前候选不一致（候选 %s），请刷新后重试", clipRunes(item.PR.Head, 12))
			recordManualAudit(r.Context(), h.eng.desk,
				manualAuditEvent(a, "rejected", errMessage(conflict, h.eng.secrets), "当前候选 "+item.PR.Head+"；未写入"),
				h.eng.secrets, h.eng.logf)
			writeErr(w, conflict)
			return
		}
		a.Head = item.PR.Head
	} else {
		a.Head = strings.TrimSpace(req.Head)
	}
	if err := h.eng.Act(r.Context(), a); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// logQuery parses the two log endpoints' shared filter (protocol.ParseLogQuery).
// An invalid since or limit is a client error: one bounded 400 diagnostic
// that names the parameter without echoing the raw input.
func logQuery(r *http.Request) (protocol.LogQuery, error) {
	q, err := protocol.ParseLogQuery(r.URL.Query())
	if err != nil {
		return q, failStatus(http.StatusBadRequest, "logs", "%v", err)
	}
	return q, nil
}

func (h *Handler) logs(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := logQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	events, err := h.eng.desk.LogsQuery(r.Context(), q)
	if err != nil {
		writeErr(w, causef("desk", nil, err))
		return
	}
	if events == nil {
		events = []protocol.Event{}
	}
	writeJSON(w, 200, map[string]any{"events": events})
}

// logsExport streams the same filtered log as NDJSON for download: the
// exact /api/logs selection, one event per line.
func (h *Handler) logsExport(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := logQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	events, err := h.eng.desk.LogsQuery(r.Context(), q)
	if err != nil {
		writeErr(w, causef("desk", nil, err))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="clickvibe-logs.ndjson"`)
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range events {
		_ = enc.Encode(&events[i])
	}
}

func (h *Handler) posts(w http.ResponseWriter, r *http.Request, _ string) {
	posts, err := h.eng.desk.Posts(r.Context(), r.URL.Query().Get("q"))
	if err != nil {
		writeErr(w, causef("desk", nil, err))
		return
	}
	if posts == nil {
		posts = []protocol.Post{}
	}
	writeJSON(w, 200, map[string]any{"posts": posts})
}

// feishuWebhook dispatches to the hub; explicit rejection when disabled.
func (h *Handler) feishuWebhook(w http.ResponseWriter, r *http.Request) {
	if h.feishu == nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "飞书入口未启用"})
		return
	}
	h.feishu.ServeHTTP(w, r)
}
