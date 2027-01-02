package connector

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/buildinfo"
	"github.com/ai-daming/clickvibe/apps/internal/consolepath"
	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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
	app, err := newAppAssets()
	if err != nil {
		return nil, err
	}
	h := &Handler{eng: eng, cfg: cfg, app: app}
	if cfg.Feishu.enabled() {
		h.feishu = newFeishuHub(eng, cfg.Feishu)
	}
	// #958 startup recovery — the single recovery entry, started only
	// after every delivery notifier is registered (the Web adapter inside
	// newEngine, the Feishu hub inside newFeishuHub): unsettled groups
	// settle through the same facts (an issue closed before the restart
	// settles at first read); settled groups' summaries re-dispatch once
	// for the channel's own slot/version gating to deduplicate.
	go eng.RecoverDeliveries(context.Background())
	mux := http.NewServeMux()
	// API and Feishu webhook routes keep their own mux so ServeMux owns
	// their dispatch: path-specific routes keep precedence, GET matches HEAD,
	// wrong methods answer 405 with the route's Allow set, and unknown paths
	// stay 404. The console fallback below can then never shadow them.
	api := http.NewServeMux()
	api.HandleFunc("GET /api/projects", h.api(h.projects))
	api.HandleFunc("GET /api/items", h.api(h.items))
	api.HandleFunc("GET /api/items/runtime", h.api(h.itemsRuntime))
	api.HandleFunc("GET /api/items/history", h.api(h.itemsHistory))
	api.HandleFunc("GET /api/conversations", h.api(h.conversations))
	api.HandleFunc("GET /api/conversations/{id}", h.api(h.conversation))
	api.HandleFunc("GET /api/conversations/{id}/materials/{mid}", h.api(h.material))
	api.HandleFunc("GET /api/conversations/{id}/archive", h.api(h.archiveRecords))
	api.HandleFunc("GET /api/conversations/{id}/archive/attachments/{ref}", h.api(h.archiveAttachment))
	api.HandleFunc("POST /api/conversations/talk", h.api(h.talk))
	api.HandleFunc("POST /api/conversations/confirm", h.api(h.confirm))
	api.HandleFunc("POST /api/conversations/start", h.api(h.start))
	api.HandleFunc("GET /api/issues/discussion", h.api(h.discussion))
	api.HandleFunc("POST /api/issues/body", h.api(h.bodyDecision))
	api.HandleFunc("POST /api/actions", h.api(h.actions))
	api.HandleFunc("GET /api/logs", h.api(h.logs))
	api.HandleFunc("GET /api/logs/event", h.api(h.logEvent))
	api.HandleFunc("GET /api/logs/export", h.api(h.logsExport))
	api.HandleFunc("GET /api/logs/export/manifest", h.api(h.logsExportManifest))
	api.HandleFunc("GET /api/logs/export/bundle", h.api(h.logsExportBundle))
	api.HandleFunc("GET /api/logs/index/status", h.api(h.logIndexStatus))
	api.HandleFunc("POST /api/logs/index/rebuild", h.api(h.logIndexRebuild))
	api.HandleFunc("POST /api/logs/artifact/pin", h.api(h.artifactPin))
	api.HandleFunc("GET /api/posts", h.api(h.posts))
	api.HandleFunc("POST /api/posts/pin", h.api(h.postPin))
	api.HandleFunc("POST /api/posts/topic", h.api(h.postTopic))
	api.HandleFunc("GET /api/board-reads", h.api(h.boardReads))
	api.HandleFunc("GET /api/board-reads/export", h.api(h.boardReadsExport))
	api.HandleFunc("POST /feishu/webhook", h.feishuWebhook)
	api.HandleFunc("GET /feishu/webhook", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "webhook 仅接受 POST"})
	})
	// The Web Console is the embedded Vite/React build served at the root.
	// Its fallback only covers paths outside the API/webhook prefixes. No
	// method pattern: non-GET methods must reach the handler so the 405
	// carries the console security headers instead of the mux's bare 405.
	mux.Handle("/api", api)
	mux.Handle("/api/", api)
	mux.Handle("/feishu", api)
	mux.Handle("/feishu/", api)
	mux.HandleFunc("/", h.app.serve)
	// Illegal console paths are rejected on the first response before the
	// mux can clean and redirect them; /api, /feishu and /healthz keep their
	// own dispatch.
	h.Handler = limitBody(consolepath.GuardPaths(mux))
	return h, nil
}

// Handler serves the Web console and the Feishu webhook on shared engine
// state.
type Handler struct {
	http.Handler
	eng    *Engine
	cfg    Config
	feishu *feishuHub // nil when the Feishu channel is disabled
	app    *appAssets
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
	body := map[string]string{}
	var pe *phaseErr
	if errors.As(err, &pe) {
		if pe.Status > 0 {
			status = pe.Status
		}
		// Additive machine-readable phase so clients can distinguish failure
		// kinds (e.g. an accepted-but-unanswerable message, #952) without
		// parsing the localized text.
		phase := pe.Phase()
		body["phase"] = phase
		// The browser must classify the applying-body refusal without reading
		// the error body (which may not complete): the header carries the
		// bounded token for this one refusal only; the JSON phase above stays
		// for compatibility with older clients.
		if phase == "body-applying" {
			w.Header().Set("X-Error-Phase", phase)
		}
	}
	body["error"] = redact(obs.HTTPError(w, err.Error()), nil)
	writeJSON(w, status, body)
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

// The browser starts its timer before the upload, while the handler starts
// this budget only after parsing the request body.
func (h *Handler) roundTimeout() time.Duration {
	return h.eng.cfg.timeout() + 10*time.Second
}

func (h *Handler) projects(w http.ResponseWriter, r *http.Request, _ string) {
	writeJSON(w, 200, map[string]any{
		"projects":         h.eng.desk.Projects(),
		"version":          buildinfo.Version,
		"model_enabled":    h.eng.cfg.Intake.URL != "",
		"round_timeout_ms": h.roundTimeout().Milliseconds(),
	})
}

// statusDesk is the optional lightweight-list capability (#1005): a Desk
// that serves host list, decision and lease facts without the runtime
// statistics wiring. The Server implements it; older desks and test mocks
// simply do not, and the callers fall back to the full Items read.
type statusDesk interface {
	ItemStatuses(context.Context, string) ([]protocol.Item, error)
}

// runtimeDesk is the optional runtime-projection capability (#1005): the
// first-start / missing-start / usage facts per listed issue, read
// independently of the status list.
type runtimeDesk interface {
	ItemRuntime(context.Context, string) ([]protocol.ItemRuntime, error)
}

// items serves GET /api/items?project=<项目>[&runtime=omit]. Without the
// parameter this is the existing full list, unchanged for existing
// callers. With runtime=omit the same response shape carries the
// lightweight status list only: no statistics wiring, so a history scan
// holding the archive lock can never block the todo view. A desk without
// the lightweight capability keeps the old full read (its statistics
// fields are stripped, never served stale).
func (h *Handler) items(w http.ResponseWriter, r *http.Request, _ string) {
	project := r.URL.Query().Get("project")
	var items []protocol.Item
	var err error
	if r.URL.Query().Get("runtime") == "omit" {
		if sd, ok := h.eng.desk.(statusDesk); ok {
			items, err = sd.ItemStatuses(r.Context(), project)
		} else {
			items, err = h.eng.desk.Items(r.Context(), project)
			for j := range items {
				items[j].FirstStart, items[j].StartMissing, items[j].Usage = nil, "", nil
			}
		}
	} else {
		items, err = h.eng.desk.Items(r.Context(), project)
	}
	if err != nil {
		writeErr(w, causef("desk", nil, err))
		return
	}
	items = hideIgnoredItems(items)
	if items == nil {
		items = []protocol.Item{}
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// itemsRuntime serves GET /api/items/runtime?project=<项目> (#1005): the
// per-issue runtime statistics projection {items:[{project,issue_id,
// first_start?,start_missing?,usage?}]}, read independently of the status
// list so a statistics failure or an archive-scan stall never withholds
// the statuses. The ignore boundary matches GET /api/items: the visible
// issue set comes from the lightweight status list when the desk offers
// one, otherwise from one full Items read whose facts are reused instead
// of a second expensive scan. The endpoints fail independently — a
// statistics read failure here is this endpoint's own desk-stage error
// and never touches the status list callers already received.
func (h *Handler) itemsRuntime(w http.ResponseWriter, r *http.Request, _ string) {
	project := r.URL.Query().Get("project")
	visible := map[string]bool{}
	sd, hasStatus := h.eng.desk.(statusDesk)
	rd, hasRuntime := h.eng.desk.(runtimeDesk)
	if hasStatus && hasRuntime {
		statuses, err := sd.ItemStatuses(r.Context(), project)
		if err != nil {
			writeErr(w, causef("desk", nil, err))
			return
		}
		for _, it := range hideIgnoredItems(statuses) {
			visible[it.Project+"#"+it.Issue.ID] = true
		}
		rows, err := rd.ItemRuntime(r.Context(), project)
		if err != nil {
			writeErr(w, causef("desk", nil, err))
			return
		}
		out := make([]protocol.ItemRuntime, 0, len(rows))
		for _, row := range rows {
			if visible[row.Project+"#"+row.IssueID] {
				out = append(out, row)
			}
		}
		writeJSON(w, 200, map[string]any{"items": out})
		return
	}
	// Legacy desk: the full Items read already carries every runtime fact
	// and the labels the ignore boundary needs, so one read serves both.
	items, err := h.eng.desk.Items(r.Context(), project)
	if err != nil {
		writeErr(w, causef("desk", nil, err))
		return
	}
	out := []protocol.ItemRuntime{}
	for _, it := range hideIgnoredItems(items) {
		out = append(out, protocol.ItemRuntime{
			Project:      it.Project,
			IssueID:      it.Issue.ID,
			FirstStart:   it.FirstStart,
			StartMissing: it.StartMissing,
			Usage:        it.Usage,
		})
	}
	writeJSON(w, 200, map[string]any{"items": out})
}

const historyUnavailable = "此部署不支持历史工单查询"

// itemsHistory serves GET /api/items/history?project=<项目>&cursor=<续页>
// [&outcome=delivered|closed|cancelled]. It reuses the console's existing
// authorization (the parent server's Bearer/Basic gate and this handler's
// identify) and the same project boundary as GET /api/items: the project is
// passed through to the desk's HistoryReader, which scopes every record it
// returns. cursor is an opaque NextCursor token handed back verbatim — this
// endpoint never interprets or rewrites it. outcome narrows the result to one
// existing terminal state: omitted, empty or blank keeps the unfiltered
// compatibility shape; any other non-empty value is a locatable 400 (#977).
// outcome=delivered uses the Server's global delivered ordering when the
// desk offers it (#978), and otherwise scans source pages in their own
// order (#977); the cursor, partial notes and error contract stay the
// source's own.
func (h *Handler) itemsHistory(w http.ResponseWriter, r *http.Request, _ string) {
	project := r.URL.Query().Get("project")
	if project == "" {
		writeErr(w, failStatus(http.StatusBadRequest, "history", "缺少 project 参数"))
		return
	}
	outcome, err := historyOutcomeFilter(r.URL.Query().Get("outcome"))
	if err != nil {
		writeErr(w, failStatus(http.StatusBadRequest, "history:project="+project, err.Error()))
		return
	}
	reader, ok := h.eng.desk.(protocol.HistoryReader)
	if !ok {
		writeErr(w, failStatus(http.StatusNotImplemented, "history:project="+project, historyUnavailable))
		return
	}
	cursor := r.URL.Query().Get("cursor")
	var page protocol.HistoryPage
	switch {
	case outcome == protocol.OutcomeDelivered:
		// A Server that can order the whole project's delivered issues by
		// their verifiable completed-delivery time serves the delivered
		// view directly (#978): the newest delivery leads page one even
		// when it sits on a later source page. Without that narrow
		// capability the #977 source-order scan stays, so existing
		// deployments keep their behavior unchanged.
		if dh, ok := h.eng.desk.(protocol.DeliveredHistoryReader); ok {
			page, err = dh.DeliveredHistory(r.Context(), project, cursor)
			break
		}
		page, err = scanHistoryOutcome(r.Context(), reader, project, cursor, outcome)
	case outcome != "":
		// The scan starts at the requested cursor and follows the source's
		// own cursor until the requested outcome hits or the source is
		// exhausted (#977). It stops at the first page with a visible match,
		// so continuation keeps the source order and the source cursor
		// verbatim.
		page, err = scanHistoryOutcome(r.Context(), reader, project, cursor, outcome)
	default:
		page, err = reader.History(r.Context(), project, cursor)
	}
	if err != nil {
		// The failure carries both the request and the project so a partial
		// source is locatable; the cursor stays out of the diagnostic and the
		// whole line is bounded and redacted by the shared pipeline. A scan
		// that fails mid-way answers with this error alone: the caller keeps
		// its already loaded records client-side and can retry the same cursor.
		writeErr(w, causef(fmt.Sprintf("history:project=%s", project), nil, err))
		return
	}
	// The ignore boundary matches GET /api/items, applied inside the page:
	// the continuation cursor comes from the source, so filtering rows here
	// never drops or rewrites next_cursor and paging keeps its place.
	items := hideIgnoredItems(page.Items)
	items = filterHistoryOutcome(items, outcome)
	writeJSON(w, 200, protocol.HistoryPage{
		Items:      items,
		NextCursor: page.NextCursor,
		Partial:    page.Partial,
		Reason:     page.Reason,
	})
}

// historyOutcomeFilter validates the request's outcome filter: empty or
// blank means no filter (the unchanged compatibility shape) and one of the
// three existing terminal states names it; anything else is an error the
// handler answers with a locatable 400.
func historyOutcomeFilter(raw string) (protocol.HistoryOutcome, error) {
	switch o := protocol.HistoryOutcome(strings.TrimSpace(raw)); o {
	case "", protocol.OutcomeDelivered, protocol.OutcomeClosed, protocol.OutcomeCancelled:
		return o, nil
	default:
		return "", fmt.Errorf("未知的 outcome 筛选 %q：可用值为 delivered、closed、cancelled", string(o))
	}
}

// filterHistoryOutcome keeps only the items whose verified terminal outcome
// matches the requested one; an empty outcome returns the page unchanged.
// A page whose source rows carry no outcome (an empty Outcome field never
// reaches this endpoint's items today) simply yields no matches — the
// filter never invents or rewrites a state.
func filterHistoryOutcome(items []protocol.Item, outcome protocol.HistoryOutcome) []protocol.Item {
	if outcome == "" {
		return items
	}
	kept := make([]protocol.Item, 0, len(items))
	for _, it := range items {
		if it.Outcome == outcome {
			kept = append(kept, it)
		}
	}
	return kept
}

// scanHistoryOutcome follows the source's own opaque cursor across pages
// while a filtered request has found no visible match yet, and returns the
// first page whose visible rows contain the requested outcome — or the final
// exhausted page with no items. Ignore filtering applies inside every page
// before the match check, so an ignored item never reads as a hit and the
// scan never returns a hidden row. Partial coverage notes from skipped pages
// stay: any scanned page marked partial marks the answer partial with the
// merged reasons, because rows the source could not verify may have held
// matches. A failed continuation returns the error alone so the caller can
// retry the same cursor; a cursor that comes back a second time (or a
// cancelled context) stops the scan with an explicit error instead of
// spinning.
func scanHistoryOutcome(ctx context.Context, reader protocol.HistoryReader, project, cursor string, outcome protocol.HistoryOutcome) (protocol.HistoryPage, error) {
	seen := map[string]bool{cursor: true}
	partial := false
	var reasons []string
	for {
		page, err := reader.History(ctx, project, cursor)
		if err != nil {
			return protocol.HistoryPage{}, err
		}
		if page.Partial {
			partial = true
			if page.Reason != "" {
				reasons = append(reasons, page.Reason)
			}
		}
		matches := filterHistoryOutcome(hideIgnoredItems(page.Items), outcome)
		if len(matches) > 0 || page.NextCursor == "" {
			page.Items = matches
			page.Partial = partial
			if len(reasons) > 0 {
				page.Reason = strings.Join(reasons, " ")
			}
			return page, nil
		}
		if seen[page.NextCursor] {
			return protocol.HistoryPage{}, errors.New("历史来源游标未推进，已停止跨页扫描")
		}
		if err := ctx.Err(); err != nil {
			return protocol.HistoryPage{}, err
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
}

// hideIgnoredItems keeps issues explicitly deferred with clickvibe:ignore
// out of the Web Console's item list. The label data comes from the same
// desk read; admission, detail routes and channels keep their own behavior.
func hideIgnoredItems(items []protocol.Item) []protocol.Item {
	visible := make([]protocol.Item, 0, len(items))
	for _, it := range items {
		ignored := false
		for _, label := range it.Issue.Labels {
			if strings.EqualFold(label, "clickvibe:ignore") {
				ignored = true
				break
			}
		}
		if !ignored {
			visible = append(visible, it)
		}
	}
	return visible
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
	// RequestID is the optional idempotency key of one development send on
	// an already bound issue (JSON body or multipart payload); absent means
	// the legacy behaviour: every send is a new one.
	ClientRef string `json:"client_ref"`
	RequestID string `json:"request_id"`
	// ExpectedWaitID binds an issue-bound development send to the waiting
	// instance the console showed (#876). Missing keeps nil legacy
	// behaviour; an explicit empty string stays a non-nil pointer so it
	// is verified like any other expectation. Private intake
	// conversations never set an issue, so the field is simply absent
	// there and their behaviour is unchanged.
	ExpectedWaitID optionalString `json:"expected_wait_id"`
	Attachments    []attachment   `json:"attachments"`
	// Record is the optional exact ticket-record reference carried with an
	// assistant question (#953, protocol.TicketRecordRef); accepted on the
	// conversation path only, in both JSON and multipart payloads. An
	// unknown or unassociated identity fails explicitly before the round.
	Record *protocol.TicketRecordRef `json:"record"`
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
	ctx, cancel := context.WithTimeout(r.Context(), h.roundTimeout())
	defer cancel()
	// Pointer semantics (#876): missing keeps nil legacy behaviour, an
	// explicit (possibly empty) value stays a non-nil pointer.
	var waitID *string
	if req.ExpectedWaitID.Set {
		v := strings.TrimSpace(req.ExpectedWaitID.Value)
		waitID = &v
	}
	turn, err := h.eng.Talk(ctx, TalkInput{
		ConversationID: req.ConversationID,
		Issue:          strings.TrimSpace(req.Issue),
		Project:        strings.TrimSpace(req.Project),
		User:           user,
		Text:           req.Text,
		ClientRef:      req.ClientRef,
		RequestID:      strings.TrimSpace(req.RequestID),
		ExpectedWaitID: waitID,
		Attachments:    append(atts, files...),
		Record:         req.Record,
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
	ctx, cancel := context.WithTimeout(r.Context(), h.roundTimeout())
	defer cancel()
	turn, err := h.eng.StartDevelopment(ctx, user, strings.TrimSpace(req.ConversationID), strings.TrimSpace(req.Round), "")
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

// optionalString distinguishes an absent JSON field from an explicitly
// supplied empty or null value. A present question_id must never degrade an
// option answer into an ordinary free-form reply.
type optionalString struct {
	Set   bool
	Value string
}

func (o *optionalString) UnmarshalJSON(raw []byte) error {
	o.Set = true
	if string(bytes.TrimSpace(raw)) == "null" {
		o.Value = ""
		return nil
	}
	return json.Unmarshal(raw, &o.Value)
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
	// Base is the optional candidate baseline the user saw in the console.
	// When supplied, approve is only executed if it exactly matches the
	// current candidate baseline; absent keeps the old head-only binding.
	Base string `json:"base"`
	// ExpectedWaitID binds the action to the waiting instance the user
	// saw in the console (#876). Missing keeps nil (legacy callers keep
	// their behaviour); an explicit empty string stays a non-nil pointer,
	// so it is verified against the desk like any other expectation
	// instead of silently degrading into no expectation.
	ExpectedWaitID optionalString `json:"expected_wait_id"`
	// RequestID is the console-generated correlation id for this one
	// manual operation; absent means the connector assigns a fresh one.
	RequestID string `json:"request_id"`
	// VerifyRequestID is the env_reverify binding to the exact verify
	// record the offer showed (#1027); every other action ignores it.
	VerifyRequestID string `json:"verify_request_id,omitempty"`
	// QuestionID binds a direct option answer to the exact Lead question
	// whose options the user saw. Absent keeps the ordinary free-form reply.
	QuestionID optionalString `json:"question_id"`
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
	// The Server's management authentication, not the client, decides admin
	// authority: only an identity the Server stamped after verifying the
	// console credentials may decide across channels and without the
	// original Web proposer session.
	managed := false
	if admin, ok := protocol.AdminUser(r.Context()); ok {
		user, managed = prefixBasic+admin, true
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.roundTimeout())
	defer cancel()
	var err error
	if managed {
		err = h.eng.DecideBodyManaged(ctx, user, req.Project, req.Issue, *req.Accept, strings.TrimSpace(req.Digest), req.Text, strings.TrimSpace(req.RequestID))
	} else {
		err = h.eng.DecideBodyWithRequest(ctx, user, req.Project, req.Issue, *req.Accept, strings.TrimSpace(req.Digest), req.Text, strings.TrimSpace(req.RequestID))
	}
	if err != nil {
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
	a := protocol.Action{
		Project: strings.TrimSpace(req.Project),
		Issue:   strings.TrimSpace(req.Issue),
		Action:  strings.TrimSpace(req.Action),
		Text:    req.Text, ExpectedStatus: req.ExpectedStatus,
		RequestID: requestID, Source: "web", Actor: user,
	}
	if req.ExpectedWaitID.Set {
		waitID := strings.TrimSpace(req.ExpectedWaitID.Value)
		a.ExpectedWaitID = &waitID
	}
	a.VerifyRequestID = strings.TrimSpace(req.VerifyRequestID)
	if req.QuestionID.Set {
		questionID := strings.TrimSpace(req.QuestionID.Value)
		if questionID == "" {
			writeErr(w, failStatus(400, "action", "question_id 不能为空；手写答复请不要传 question_id"))
			return
		}
		if a.Action != "reply" {
			writeErr(w, failStatus(400, "action", "只有 reply 操作可以绑定 question_id"))
			return
		}
		if requestID == "" {
			writeErr(w, failStatus(400, "action", "选项答复需要提供 request_id，以便核对原请求"))
			return
		}
		a.QuestionID = questionID
	}
	if requestID == "" {
		requestID = newManualRequestID()
		a.RequestID = requestID
	}
	// Capture the pending action-card generation before the desk write, so
	// the fold targets exactly the card the Feishu side was looking at; a
	// card announced after the write is never folded by mistake.
	fold := (*actionCardRef)(nil)
	if h.feishu != nil {
		fold = h.feishu.captureActionCard(a.Project, a.Issue, requestID)
	}
	if a.Action == "approve" {
		seen := strings.TrimSpace(req.Head)
		seenBase := strings.TrimSpace(req.Base)
		a.Head = seen
		item, err := h.eng.ResolveApprove(r.Context(), a.Project, a.Issue)
		if err != nil {
			h.eng.recordManualAudit(r.Context(),
				manualAuditEvent(a, "rejected", errMessage(err, h.eng.secrets), "批准未执行"))
			writeErr(w, err)
			return
		}
		if seen != item.PR.Head {
			conflict := failStatus(409, "approve", "提交的 head 与当前候选不一致（候选 %s），请刷新后重试", clipRunes(item.PR.Head, 12))
			h.eng.recordManualAudit(r.Context(),
				manualAuditEvent(a, "rejected", errMessage(conflict, h.eng.secrets), "当前候选 "+item.PR.Head+"；未写入"))
			writeErr(w, conflict)
			return
		}
		if seenBase != "" && seenBase != item.PR.Base {
			conflict := failStatus(409, "approve", "提交的 base 与当前候选基线不一致（基线 %s），请刷新后重试", clipRunes(item.PR.Base, 12))
			h.eng.recordManualAudit(r.Context(),
				manualAuditEvent(a, "rejected", errMessage(conflict, h.eng.secrets), "当前候选 "+item.PR.Head+"；当前基线 "+item.PR.Base+"；未写入"))
			writeErr(w, conflict)
			return
		}
		a.Head = item.PR.Head
		if seenBase != "" {
			a.Base = item.PR.Base
		}
	} else {
		a.Head = strings.TrimSpace(req.Head)
	}
	if a.Action == protocol.ActionEnvReverify {
		res, err := h.eng.ActEnvReverify(r.Context(), a)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, res)
		return
	}
	if err := h.eng.Act(r.Context(), a); err != nil {
		writeErr(w, err)
		return
	}
	if fold != nil {
		// Side channel: the Feishu closure is bounded best effort with its
		// own timeout and audits; it never blocks, fails or repeats the
		// action's response.
		go h.feishu.webActionFold(fold, a)
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// logQuery parses every log endpoint's shared filter
// (protocol.ParseLogQuery). An invalid parameter is a client error: one
// bounded 400 diagnostic that names the parameter without echoing the
// raw input.
func logQuery(r *http.Request) (protocol.LogQuery, error) {
	q, err := protocol.ParseLogQuery(r.URL.Query())
	if err != nil {
		return q, failStatus(http.StatusBadRequest, "logs", "%v", err)
	}
	return q, nil
}

// writeLogErr maps the log read failure classes to their explicit
// bounded responses: a bad/mismatched cursor is a 400, cancellation and
// timeout stay distinct, and every desk/archive failure is redacted and
// bounded. A partial result with an explicit incomplete gap is returned
// as a 200 page by the caller instead of being mapped here.
func writeLogErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, protocol.ErrLogCursor):
		writeErr(w, failStatus(http.StatusBadRequest, "logs", "%v", protocol.ErrLogCursor))
	case errors.Is(err, context.Canceled):
		writeErr(w, failStatus(499, "logs", "日志读取已取消"))
	case errors.Is(err, context.DeadlineExceeded):
		writeErr(w, failStatus(http.StatusGatewayTimeout, "logs", "日志读取超时"))
	default:
		var pe *phaseErr
		if errors.As(err, &pe) {
			writeErr(w, err)
			return
		}
		writeErr(w, causef("desk", nil, err))
	}
}

func normalizeLogPage(page protocol.LogPage) protocol.LogPage {
	if page.Events == nil {
		page.Events = []protocol.LogItem{}
	}
	return page
}

// logIndexPage serves one explicit index/body-search request. A search
// canceled after producing an explicit incomplete page keeps that
// diagnostic (never a complete-looking empty result); otherwise the
// cancellation/deadline maps to its distinct error status.
func (h *Handler) logIndexPage(r *http.Request, q protocol.LogQuery) (protocol.LogPage, error) {
	if q.Text != "" {
		if searcher, ok := h.eng.desk.(protocol.LogSearcher); ok {
			page, err := searcher.SearchLogs(r.Context(), q)
			if err != nil {
				if !errors.Is(err, protocol.ErrLogCursor) && !page.Complete && len(page.Incomplete) > 0 {
					return normalizeLogPage(page), nil
				}
				return page, err
			}
			return normalizeLogPage(page), nil
		}
	}
	reader, ok := h.eng.desk.(protocol.LogReader)
	if !ok {
		return protocol.LogPage{}, failStatus(http.StatusNotImplemented, "logs", "此部署不支持日志索引")
	}
	page, err := reader.LogsPage(r.Context(), q)
	if err != nil && !errors.Is(err, protocol.ErrLogCursor) && !page.Complete && len(page.Incomplete) > 0 {
		// A scoped failure that still produced an explicit incomplete page
		// keeps its range and diagnostic visible instead of collapsing to
		// one unstructured error.
		return normalizeLogPage(page), nil
	}
	return normalizeLogPage(page), err
}

// legacyLogs keeps the existing {events:[...]} full-body response for
// requests carrying only the old parameter set.
func (h *Handler) legacyLogs(w http.ResponseWriter, r *http.Request, q protocol.LogQuery) {
	events, err := h.eng.desk.LogsQuery(r.Context(), q)
	if err != nil {
		writeLogErr(w, err)
		return
	}
	if events == nil {
		events = []protocol.Event{}
	}
	writeJSON(w, 200, map[string]any{"events": events})
}

func (h *Handler) logs(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := logQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !q.UsesIndex() {
		h.legacyLogs(w, r, q)
		return
	}
	_, hasReader := h.eng.desk.(protocol.LogReader)
	_, hasSearcher := h.eng.desk.(protocol.LogSearcher)
	if !hasReader && !(q.Text != "" && hasSearcher) {
		// An older Desk without the index capability still serves the
		// newly added metadata filters through its legacy full read, but
		// a cursor or body search can never be silently ignored.
		if q.Page > 0 || q.Cursor != "" || q.Text != "" {
			writeErr(w, failStatus(http.StatusNotImplemented, "logs", "此部署不支持日志索引"))
			return
		}
		h.legacyLogs(w, r, q)
		return
	}
	page, err := h.logIndexPage(r, q)
	if err != nil {
		writeLogErr(w, err)
		return
	}
	writeJSON(w, 200, page)
}

func writeLogsNDJSON(w http.ResponseWriter, events []protocol.Event) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range events {
		_ = enc.Encode(&events[i])
	}
}

func setLogExportHeaders(w http.ResponseWriter, res protocol.LogExport) {
	hdr := w.Header()
	hdr.Set("Content-Type", "application/x-ndjson; charset=utf-8")
	hdr.Set("Content-Disposition", `attachment; filename="clickvibe-logs.ndjson"`)
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("X-ClickVibe-Logs-Mode", "index")
	if res.Coverage.Snapshot != "" {
		hdr.Set("X-ClickVibe-Logs-Snapshot", res.Coverage.Snapshot)
	}
	if !res.Coverage.Through.IsZero() {
		hdr.Set("X-ClickVibe-Logs-Coverage-Through", res.Coverage.Through.UTC().Format(time.RFC3339Nano))
	}
	if res.Complete {
		hdr.Set("X-ClickVibe-Logs-Complete", "true")
	} else {
		hdr.Set("X-ClickVibe-Logs-Complete", "false")
	}
	if res.NextCursor != "" {
		hdr.Set("X-ClickVibe-Logs-Next-Cursor", res.NextCursor)
	}
	hdr.Set("X-ClickVibe-Logs-Incomplete", strconv.Itoa(len(res.Incomplete)))
}

// logsExport streams the filter selection as NDJSON for download. The
// legacy request form streams full events exactly as before; the
// explicit index path streams the same selection, order and snapshot as
// the index query, with bounded coverage/completeness headers.
func (h *Handler) logsExport(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := logQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if !q.UsesIndex() {
		events, err := h.eng.desk.LogsQuery(r.Context(), q)
		if err != nil {
			writeLogErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="clickvibe-logs.ndjson"`)
		w.Header().Set("Cache-Control", "no-store")
		writeLogsNDJSON(w, events)
		return
	}
	exporter, ok := h.eng.desk.(protocol.LogExporter)
	if !ok {
		if q.Page > 0 || q.Cursor != "" || q.Text != "" {
			writeErr(w, failStatus(http.StatusNotImplemented, "logs", "此部署不支持日志索引"))
			return
		}
		events, err := h.eng.desk.LogsQuery(r.Context(), q)
		if err != nil {
			writeLogErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="clickvibe-logs.ndjson"`)
		w.Header().Set("Cache-Control", "no-store")
		writeLogsNDJSON(w, events)
		return
	}
	res, err := exporter.ExportLogs(r.Context(), q)
	if err != nil {
		writeLogErr(w, err)
		return
	}
	setLogExportHeaders(w, res)
	writeLogsNDJSON(w, res.Events)
}

// logsExportManifest serves the manifest of exactly one export
// selection: its events, coverage/completeness and deduplicated
// originals with their authenticated download entries.
func (h *Handler) logsExportManifest(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := logQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var manifest protocol.LogExportManifest
	if q.UsesIndex() {
		exporter, ok := h.eng.desk.(protocol.LogExporter)
		if !ok {
			if q.Page > 0 || q.Cursor != "" || q.Text != "" {
				writeErr(w, failStatus(http.StatusNotImplemented, "logs", "此部署不支持日志索引"))
				return
			}
			events, err := h.eng.desk.LogsQuery(r.Context(), q)
			if err != nil {
				writeLogErr(w, err)
				return
			}
			manifest = protocol.LogManifestFromEvents(events)
		} else {
			manifest, err = exporter.ExportManifest(r.Context(), q)
			if err != nil {
				writeLogErr(w, err)
				return
			}
		}
	} else {
		events, err := h.eng.desk.LogsQuery(r.Context(), q)
		if err != nil {
			writeLogErr(w, err)
			return
		}
		manifest = protocol.LogManifestFromEvents(events)
	}
	if manifest.Events == nil {
		manifest.Events = []protocol.LogManifestEvent{}
	}
	writeJSON(w, 200, manifest)
}

func writeTarFile(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: time.Unix(0, 0).UTC()}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// logsExportBundle packages the same NDJSON export, its manifest and
// every deduplicated published original into one gzip tar. Every
// original is opened and verified before any response byte is written,
// so a missing/corrupt original fails as an explicit HTTP error rather
// than a silently truncated archive.
func (h *Handler) logsExportBundle(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := logQuery(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var events []protocol.Event
	var manifest protocol.LogExportManifest
	if q.UsesIndex() {
		exporter, ok := h.eng.desk.(protocol.LogExporter)
		if !ok {
			writeErr(w, failStatus(http.StatusNotImplemented, "logs", "此部署不支持日志索引"))
			return
		}
		res, err := exporter.ExportLogs(r.Context(), q)
		if err != nil {
			writeLogErr(w, err)
			return
		}
		events = res.Events
		manifest = protocol.LogManifestFromExport(res)
	} else {
		events, err = h.eng.desk.LogsQuery(r.Context(), q)
		if err != nil {
			writeLogErr(w, err)
			return
		}
		manifest = protocol.LogManifestFromEvents(events)
	}
	var ndjson bytes.Buffer
	enc := json.NewEncoder(&ndjson)
	enc.SetEscapeHTML(false)
	for i := range events {
		if err := enc.Encode(&events[i]); err != nil {
			writeLogErr(w, err)
			return
		}
	}
	var manifestJSON []byte
	var streams []protocol.LogOriginalStream
	var bundled []protocol.LogManifestOriginal
	defer func() {
		for _, s := range streams {
			if s.Body != nil {
				_ = s.Body.Close()
			}
		}
	}()
	if len(manifest.Originals) > 0 {
		opener, ok := h.eng.desk.(protocol.LogOriginalOpener)
		if !ok {
			writeErr(w, failStatus(http.StatusNotImplemented, "logs", "此部署不支持原件导出"))
			return
		}
		for _, o := range manifest.Originals {
			st, err := opener.OpenLogOriginal(r.Context(), protocol.LogOriginalRef{
				Project: o.Project, Issue: o.Issue, Digest: o.Digest, Kind: o.Kind, Path: o.Path,
			})
			if errors.Is(err, protocol.ErrOriginalPrivate) {
				// #1194: an original this caller cannot read by its write-time
				// admin visibility stays out of the bundle entirely — the
				// archive neither truncates nor names the private entry, and
				// a management caller still bundles every original.
				continue
			}
			if err != nil {
				writeLogErr(w, err)
				return
			}
			streams = append(streams, st)
			bundled = append(bundled, o)
		}
		manifest.Originals = bundled
	}
	// The bundle manifest is serialized only after the private-entry
	// filtering above, so the written manifest matches the bundled bytes.
	manifestJSON, err = json.Marshal(manifest)
	if err != nil {
		writeLogErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="clickvibe-logs.tar.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	if err := writeTarFile(tw, "logs.ndjson", ndjson.Bytes()); err != nil {
		return
	}
	if err := writeTarFile(tw, "manifest.json", append(manifestJSON, '\n')); err != nil {
		return
	}
	for i, st := range streams {
		o := manifest.Originals[i]
		hdr := &tar.Header{Name: "originals/" + o.Digest, Mode: 0o600, Size: st.Size, ModTime: time.Unix(0, 0).UTC()}
		if err := tw.WriteHeader(hdr); err != nil {
			return
		}
		if _, err := io.Copy(tw, st.Body); err != nil {
			return
		}
		_ = st.Body.Close()
	}
	if err := tw.Close(); err != nil {
		return
	}
	_ = gz.Close()
}

// logEvent expands one event from its authoritative storage (online,
// archive or the one segment that holds its body) and locates the
// published attachments it directly references. Missing or foreign
// events share one 404 so no other scope's existence or body leaks.
func (h *Handler) logEvent(w http.ResponseWriter, r *http.Request, _ string) {
	q := r.URL.Query()
	project, issue, id := q.Get("project"), q.Get("issue"), q.Get("id")
	if project == "" || issue == "" || id == "" {
		writeErr(w, failStatus(http.StatusBadRequest, "logs", "事件定位需要 project、issue 和 id"))
		return
	}
	ref := protocol.LogOriginalRef{Project: project, Issue: issue, ID: id}
	if reader, ok := h.eng.desk.(protocol.LogReader); ok {
		out, err := reader.LocateLogOriginal(r.Context(), ref)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到该日志记录"})
				return
			}
			writeLogErr(w, err)
			return
		}
		writeJSON(w, 200, out)
		return
	}
	events, err := h.eng.desk.LogsQuery(r.Context(), protocol.LogQuery{Project: project, Issue: issue})
	if err != nil {
		writeLogErr(w, err)
		return
	}
	for _, e := range events {
		if e.ID != id {
			continue
		}
		out := protocol.LogOriginal{Event: e, Origin: protocol.LogOrigin{Storage: "online", Phase: e.ArchivePhase}}
		switch e.ArchivePhase {
		case "compressed":
			out.Origin.Storage = "archive"
		case "compacted":
			out.Origin.Storage = "archive"
			if e.Text == "" {
				out.Origin.Storage = "missing"
			}
		}
		m := protocol.LogManifestFromEvents([]protocol.Event{e})
		if len(m.Events) == 1 {
			out.Attachments = m.Events[0].Attachments
		}
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到该日志记录"})
}

func (h *Handler) logIndexStatus(w http.ResponseWriter, r *http.Request, _ string) {
	idx, ok := h.eng.desk.(protocol.LogIndexer)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "此部署不支持日志索引"})
		return
	}
	writeJSON(w, 200, idx.LogIndexStatus(r.Context()))
}

func (h *Handler) logIndexRebuild(w http.ResponseWriter, r *http.Request, _ string) {
	idx, ok := h.eng.desk.(protocol.LogIndexer)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "此部署不支持日志索引"})
		return
	}
	st, err := idx.RebuildLogIndex(r.Context())
	if err != nil {
		writeLogErr(w, err)
		return
	}
	writeJSON(w, 200, st)
}

type boardPinner interface {
	PinPost(ctx context.Context, id string, pinned bool) (protocol.Post, error)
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

// postPin sets or clears the admin pin on one visible board post. It rides
// the same authenticated, same-site JSON contract as other state-changing
// console endpoints; Agents have no write route for pin state.
func (h *Handler) postPin(w http.ResponseWriter, r *http.Request, _ string) {
	pinner, ok := h.eng.desk.(boardPinner)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "此部署不支持留言精选置顶"})
		return
	}
	var req struct {
		ID     string `json:"id"`
		Pinned *bool  `json:"pinned"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求参数无效"})
		return
	}
	if !protocol.ValidBoardPostID(req.ID) || req.Pinned == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的留言 ID 或精选状态"})
		return
	}
	post, err := pinner.PinPost(r.Context(), req.ID, *req.Pinned)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"post": post})
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到该留言"})
	case errors.Is(err, os.ErrPermission):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "人类话题不支持重新置顶或续期"})
	default:
		writeErr(w, causef("board", nil, err))
	}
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
