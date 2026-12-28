// Package intake executes one private, pre-issue turn at a time. The
// connector owns the journal. No local repository or channel state lives here.
package intake

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type Config struct {
	Listen string `json:"listen"`
	// DataDir optionally pins the Intake state root (durable call-evidence
	// spool). Empty uses the per-user configuration directory; old configs
	// need no manual change.
	DataDir      string   `json:"data_dir,omitempty"`
	Server       string   `json:"server"`
	Model        []string `json:"model"`
	ModelTimeout int      `json:"model_timeout"`
	// Transcribe 是可选的语音转写后端命令行；留空时保持无转写能力缺口，
	// 配置后按段转写作为有来源与覆盖的非可信材料反馈给讨论。
	Transcribe []string `json:"transcribe"`
}

var errConflict = errors.New("同一轮不能同时提交草稿和工单操作")

// validRequest reports the structural request checks shared by every
// caller. A ProposalScope is a versioned snapshot from a previous response:
// callers must declare the proposal-scope capability to send one. A
// discussion-context scope (version 0) may round-trip into a normal
// discussion or Start round, but only a confirmable preview (version >= 1)
// is valid for a confirm round.
func validRequest(q dialog.Request) bool {
	if q.ProposalScope != nil && (!q.SupportsProposalScope() || q.ProposalScope.Version < 0 || (q.Confirm && q.ProposalScope.Version < 1)) {
		return false
	}
	return q.Scope != "" && q.Project != "" && q.NextVersion >= 1 &&
		!(q.Confirm && q.Pending == nil && q.ProposalScope == nil) &&
		!(q.Confirm && q.Start) &&
		(q.Confirm || len(q.Messages) > 0)
}

func Handler(cfg Config, token string) http.Handler {
	timeout := time.Duration(cfg.ModelTimeout) * time.Second
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	model := modelRunner{argv: cfg.Model, timeout: timeout, secrets: []string{token}, transcriber: speechTranscriberFor(cfg.Transcribe), requireEvidence: true, sessionManager: newNativeSessionManager(filepath.Join(intakeDataRoot(cfg), "native-sessions"))}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /v1/discuss", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(401)
			return
		}
		var q dialog.Request
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&q) != nil || decoder.Decode(new(any)) != io.EOF || !validRequest(q) {
			w.WriteHeader(400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*timeout+time.Minute)
		defer cancel()
		start := time.Now()
		// Streamed rounds negotiate NDJSON explicitly; the plain JSON path
		// stays byte-for-byte compatible with an old Connector.
		stream := strings.Contains(r.Header.Get("Accept"), "application/x-ndjson")
		var enc *json.Encoder
		var flusher http.Flusher
		if stream {
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(200)
			enc = json.NewEncoder(w)
			flusher = w.(http.Flusher)
			flusher.Flush()
		}
		var emit func(dialog.Event)
		if stream {
			emit = func(ev dialog.Event) {
				_ = enc.Encode(dialog.Frame{Event: &ev})
				flusher.Flush()
			}
		}
		desk := intakeapi.NewClient(cfg.Server, token, q.Scope)
		var sink archiveWriter = desk
		if q.ArchiveToken != "" {
			sink = intakeapi.NewArchiveClient(cfg.Server, token, q.ArchiveToken)
		}
		mr := model
		mr.capture = newRoundCapture(cfg, token, q, sink)
		result, err := mr.turn(ctx, desk, q, emit)
		mr.capture.finalize(q, result)
		mr.capture.handoff(ctx)
		if errors.Is(err, errConflict) {
			result = dialog.Response{Conflict: "mixed"}
		} else if err != nil {
			phase, cause := turnDiagnostic(err)
			slog.Error("discussion failed", "phase", phase, "project", q.Project, "req_id", rand.Text(), "session", protocol.RunSession(q.Scope), "status", 502, "duration_ms", time.Since(start).Milliseconds(), "err", cause)
			if stream {
				_ = enc.Encode(dialog.Frame{Error: redact("失败："+phase, []string{token})})
				flusher.Flush()
				return
			}
			w.WriteHeader(502)
			return
		}
		if stream {
			_ = enc.Encode(dialog.Frame{Result: &result})
			flusher.Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	return mux
}

func turnDiagnostic(err error) (string, string) {
	var upstream *intakeapi.Failure
	var cli *modelFailure
	switch {
	case errors.As(err, &upstream):
		return upstream.Operation, upstream.Reason
	case errors.As(err, &cli):
		return "model", cli.reason
	case errors.Is(err, context.DeadlineExceeded):
		return "discuss", "timeout"
	default:
		return "discuss", err.Error()
	}
}

func (m *modelRunner) turn(ctx context.Context, desk *intakeapi.Client, q dialog.Request, emit func(dialog.Event)) (dialog.Response, error) {
	var result dialog.Response
	projects, err := desk.Projects(ctx)
	if err != nil {
		return result, err
	}
	if !slices.Contains(projects, q.Project) {
		return result, errors.New("project unavailable")
	}
	if q.Confirm {
		if q.ProposalScope != nil {
			// Capable caller confirming a versioned scope: single item reuses
			// the legacy confirm path, a group is refused without writes.
			err = m.confirmScope(ctx, desk, q, &result)
			return result, err
		}
		result.Draft = q.Pending
		items, err := desk.Items(ctx, q.Project)
		if err != nil {
			return result, err
		}
		err = m.confirm(ctx, desk, q, items, &result)
		return result, err
	}
	// Issue facts load on demand through cv_issues / cv_prepare_issue; a
	// failing list read no longer ends the round. The access is fixed to
	// the authenticated project and carries the round context.
	// An explicit start trigger is the click operation itself; the legacy
	// Start flag remains the compatibility equivalent through Event().
	actions := &chatActions{pending: q.Pending, pendingScope: q.ProposalScope, scopeCapable: q.SupportsProposalScope(), authorized: q.Event() == dialog.TriggerStart, issues: newIssueAccess(ctx, q.Project, desk, q.AssociatedIssues())}
	// 受控自然语言转交（#999）：仅带关联工单的轮次注入 cv_ticket_note。
	// 共享话题轮（#999 review fix）的可写目标集收窄为已在话题内由
	// Connector 确认送达的系统绑定事实（SharedIssues 卡片回执）∩ 本轮
	// 个人关联：个人关联本身不能证明目标已在群内公开或无歧义。歧义的
	// 判定基准则保持整个已公开集（disclosed）：权限过滤只决定「能否写」，
	// 永不替用户消解「该写哪个」的真实歧义（#999）。
	roundTargets := q.AssociatedIssues()
	disclosed := roundTargets
	if sharedSessionRound(q) {
		disclosed = q.SharedIssues
		roundTargets = intersectIDs(roundTargets, disclosed)
	}
	if len(roundTargets) > 0 {
		actions.note = newRelayAccess(roundTargets, disclosed)
	}
	// The current event is resolved explicitly (#949): a start round has no
	// fresh user speech, so its last message — even the assistant's own
	// suggestion — never renders as the user's current utterance. An
	// explicit trigger whose message is missing or not from the user fails
	// closed with no draft or write; a trigger overtaken by a newer user
	// message is stale and produces no stale draft or reply. Long
	// conversations recover dropped turns and prior repository tool
	// evidence from this conversation's own archive on demand.
	res := resolveRoundMessages(q)
	if res.Stale {
		return dialog.Response{Question: "本轮触发消息已被更新的用户消息取代，没有生成草稿或建单；请以最新消息为准继续。"}, nil
	}
	if res.Gap != "" {
		return dialog.Response{Question: res.Gap}, nil
	}
	open := func(ctx context.Context) (protocol.Source, error) { return desk.IntakeSource(ctx, q.Project) }
	// Native CLI session lifecycle (#998): after the project and the current
	// round event are resolved, begin the round's discussion session. A
	// usable explicit resume returns a native-transport plan and a context
	// whose CLI invocation rides the conversation's own durable session; a
	// new, rebuilt or incapable caller returns a prompt-transport plan whose
	// prompt carries the full scoped main-discussion archive bootstrap. The
	// release func holds the per-scope serialization lock through the final
	// model/tool work of the round. Fail closed on error: no silent
	// stateless fallback, the bounded redacted diagnostic is returned as-is.
	// The isolated intent-qualification invokes inside discuss never ride the
	// session: their contexts are detached by the session layer itself.
	currentID := ""
	if res.Current != nil {
		currentID = res.Current.ID
	}
	sctx, plan, release, err := m.beginDiscussionSession(ctx, q)
	if err != nil {
		return result, err
	}
	defer release()
	native := plan.Transport == dialog.HistoryTransportNative
	// Bootstrap feeds the full history into the round's prompt: the first
	// round of a wired native session, a rebuilt one, and every round of a
	// deployment without a native session manager (plain prompt transport).
	bootstrap := !native
	var recovered recoveredContext
	if sharedSessionRound(q) {
		// Shared group-topic round (#999): the caller's private archive
		// never feeds the shared topic context, with or without a native
		// session manager. The prompt/native bootstrap rides only the
		// Connector-rendered disclosable transcript; a resumed shared
		// session skips the per-member catch-up read entirely.
		recovered = sharedSessionRecovery(q, bootstrap)
	} else {
		recovered = recoverConversation(ctx, desk, open, q, res.Hist, native, bootstrap, m.sessionSeen(), currentID)
	}
	// Bootstrap completeness (#998): a round that starts or rebuilds a
	// native session must not spawn the CLI with an incomplete archive
	// bootstrap, and a resumed session must not advance past a catch-up it
	// could not read completely. Both fail before spawn/advancement, keeping
	// the user input; the bounded diagnostic names the phase.
	if !recovered.Complete {
		if native {
			return result, errors.New("会话补读不完整，未启动模型；本轮输入已保留，请稍后重试")
		}
		if bootstrapRound(plan, m.session) {
			return result, errors.New("会话引导历史不完整，未启动模型；本轮输入已保留，请稍后重试")
		}
	}
	guard := newRoundGuard()
	// A resumed native session already carries the conversation memory, so
	// the prompt sends only the current event; the system-provided verified
	// evidence and recovery notes stay, and the history section is omitted.
	// Catch-up messages a live session never saw ride once as history.
	promptHist := recovered.Hist
	if native {
		promptHist = recovered.CatchUp
		if len(promptHist) > 0 {
			recovered.Notes = append(recovered.Notes, boundedNote(fmt.Sprintf("（本会话尚未见过以下 %d 条早前对话，已在本次一并补入。）", len(promptHist))))
		}
	}
	// Shared group-topic round (#999): only provably disclosable topic
	// content may enter the shared native session. The sender's own
	// labelled words and same-topic quote context ride the prompt, and the
	// per-sender issue-association and discussion context sections never
	// enter a session another member resumes. Authorization still judges
	// exactly this sender's own words below — the boundary stays per-sender
	// even though the memory is shared.
	shared := sharedSessionRound(q)
	prompt := buildDiscussPromptWithContext(q.Project, promptHist, res.Current, recovered)
	if !shared {
		prompt += actions.issues.associatedContext(actions.issues.roundIDs()) + actions.context()
	} else {
		// Shared group-topic round (#999 review fix): the association section
		// narrows to the binding facts the Connector itself confirmed
		// disclosed to this topic (structured SharedIssues card-receipt IDs
		// intersected with this member's associations) — chat transcript
		// text is never scanned for a binding, and private association
		// details never enter the shared session. The same disclosed set is
		// the relay target set built above, so a handoff target is grounded
		// in a confirmed system binding fact, in topic scope, before any
		// write. The per-sender discussion context (pending draft etc.)
		// stays out entirely; authorization still judges exactly this
		// sender's own words.
		disclosed := intersectIDs(q.AssociatedIssues(), q.SharedIssues)
		prompt += actions.issues.topicDisclosedContext(disclosed)
	}
	media := &materialTurn{inputs: map[string]Attachment{}, limit: dialog.WebMaterialBytes, readFile: func(a Attachment) ([]byte, error) { return desk.Material(ctx, a.ID) }, transcriber: m.transcriber}
	media.observe = func(a Attachment, b []byte) {
		if m.capture != nil {
			m.capture.observeMaterial(a, b)
		}
	}
	if q.Feishu {
		media.limit = dialog.FsMaterialBytes
	}
	addInputs := func(msgs []message) {
		for _, msg := range msgs {
			for _, a := range msg.Attachments {
				if a.ID != "" {
					media.inputs[a.ID] = a
				}
			}
		}
	}
	// A shared round exposes only the current message's own attachments
	// through the round's media tools (#999): they were posted by the
	// sender into the shared topic, so they are provably topic material,
	// and the reply that analyzes them is delivered to the topic (a failed
	// delivery flags the shared session for rebuild). Attachments from the
	// member's own carried history never enter the shared session's tools:
	// anything a tool returns persists there and would reach the next
	// member's resume.
	if shared {
		if res.Current != nil {
			addInputs([]message{*res.Current})
		}
	} else {
		addInputs(q.Messages)
		addInputs(recovered.Hist)
		// Catch-up messages ride this round's prompt, so their attachments
		// must be readable through the round's cv_material tool like any
		// other input.
		addInputs(recovered.CatchUp)
		if res.Current != nil {
			addInputs([]message{*res.Current})
		}
	}
	// A trigger the window has already overtaken cannot authorize anything:
	// with a newer user message on record, the triggering words are not the
	// proposer's latest intent. resolveRoundMessages already refused stale
	// rounds before the model runs; text carries only the resolved current
	// user utterance for the round's authorization checks.
	text := ""
	if res.Current != nil && !res.Stale {
		// #953: a record reference rides the current message as a Connector-
		// rendered quote block ahead of the user's words, with the trusted
		// boundary recorded at the Connector's construction site. The quote
		// stays in the discussion context, but authorization judges only the
		// words the user actually typed this round — quoted ticket content
		// never counts as the sender's utterance. A legacy Record-bearing
		// message has no verified boundary: it keeps its discussion role but
		// yields no judgable input, so nothing quoted can reach the verifier.
		var judgable bool
		text, judgable = spokenWords(res.Current, q.Feishu)
		if !judgable {
			if q.Feishu && res.Current != nil && res.Current.Record == nil && res.Current.SpokenFrom == nil {
				prompt += fsLegacyNotice
			} else {
				prompt += boundaryNotice
			}
		}
	}
	// 受控转交的授权只能来自当前发言（#999）：引用块、历史消息或无验证
	// 边界的旧消息不能代替本轮发言授权。可判定且非空的原话是必需条件：
	// 开始轮次（res.Current==nil）、不可判定发言或仅有引用的空发言一律
	// 禁用转交工具；工具收到的内容也必须逐字取自这段可信原话。
	if actions.note != nil {
		spoken := ""
		if res.Current != nil {
			if s, judgable := spokenWords(res.Current, q.Feishu); judgable {
				spoken = s
			}
		}
		actions.note.setSpoken(spoken)
		if !actions.note.enabled() {
			actions.note = nil
		}
	}
	out, err := m.discuss(sctx, prompt, text, open, media, actions, emit, guard)
	if err != nil {
		return result, err
	}
	// Session advancement (#998): only a successful round moves the
	// session's seen boundary, and only when this round's required context
	// was fully recovered — an incomplete bootstrap or catch-up never
	// advances the boundary, so the next round re-reads the same range and
	// no accepted message is skipped. The round's own result (reply, draft
	// or created issue) still stands and stays available for reconciliation;
	// a persistence failure of the boundary itself is surfaced as a bounded
	// phase diagnostic without failing the delivered outcome, and the
	// boundary is never blind-retried here.
	if m.session != nil {
		seq := recovered.MaxSeq
		if q.ArchiveSeq > seq {
			seq = q.ArchiveSeq
		}
		if recovered.Complete {
			if serr := m.session.NoteSeen(seq); serr != nil {
				slog.Error("session boundary persist failed", "phase", "session", "project", q.Project, "reason", redact(serr.Error(), m.secrets))
			}
		} else {
			slog.Warn("session boundary not advanced", "phase", "session", "project", q.Project, "reason", "本轮所需上下文未完整恢复，会话进度保持原边界")
		}
	}
	// 受控自然语言转交（#999）：本轮记录的转交请求原样带出，只含用户
	// 指定的内容；与草稿、沿用或范围提交并存视为同一轮混合提交，拒绝
	// 而不落任何写入。普通提问轮次没有记录，Note 保持空（零评论）。
	if actions.note != nil {
		if n := actions.note.note(); n != nil {
			if out.Title != "" || out.Scope != nil || actions.request.Action != "" {
				return result, errConflict
			}
			// 独立隔离意图核验（#999）：即使工具已按逐字约束登记，发送前仍用
			// 与开工/草稿授权同一套隔离意图核验判定本轮原话是否明确要求向该
			// 工单转交该内容作为公开评论；目标、内容或可见范围有歧义时不发送，
			// 给出可操作的澄清请求，零写入。
			granted, gerr := m.relayAuthorized(ctx, actions.note.spoken, n, actions.note.disclosedTargets())
			if gerr != nil {
				return result, gerr
			}
			if !granted {
				// 歧义：不发送，把可操作的澄清请求作为本轮答复（零写入）。
				out.Question = relayClarification(n.Issue)
				out.ModelReply = false
			} else {
				result.Note = n
				if strings.TrimSpace(out.Question) == "" {
					out.Question = "已登记转交请求，等待系统校验权限与发送结果。"
					out.ModelReply = false
				}
			}
		}
	}
	result.Files = media.result()
	for _, file := range result.Files {
		result.Content = append(result.Content, file.Data)
	}
	switch {
	case out.Scope != nil:
		err = m.scopeTurn(ctx, desk, q, text, actions, out, &result)
		if err != nil {
			return result, err
		}
	case strings.TrimSpace(out.Question) != "":
		result.Question = strings.TrimSpace(out.Question)
		result.Ready = out.Ready
		// Native shared-session output provenance (#999): carry the raw
		// model-output marker only when this response still returns exactly
		// that text (no relay/draft/scope substitution or extra file
		// result). Old Intake responses omit the field and stay false.
		result.ModelReply = out.ModelReply && result.Note == nil && len(result.Files) == 0 &&
			result.Question == out.Question
	case actions.request.Action == "reuse":
		result.Reuse = actions.request.Issue
	case actions.request.Action == "confirm":
		result.Draft = q.Pending
		for _, dup := range q.Pending.Duplicates {
			q.Ack = append(q.Ack, dup.ID)
		}
		items, err := desk.Items(ctx, q.Project)
		if err == nil {
			err = m.confirm(ctx, desk, q, items, &result)
		}
	case out.Title != "":
		// Drafting requires this round's prepared contract snapshot; without
		// it the model's duplicate judgment has no verified basis and the
		// submission is blocked instead of written.
		snap := (*preparedSnapshot)(nil)
		if actions.issues != nil {
			snap = actions.issues.snapshot()
		}
		if snap == nil {
			return result, failStatus(422, "model", "模型未调用 cv_prepare_issue 获取契约与查重快照，已阻止提交")
		}
		items, err := desk.Items(ctx, q.Project)
		if err != nil {
			return result, err
		}
		d := &draft{Version: q.NextVersion, RequestID: rand.Text(), Title: strings.TrimSpace(out.Title), Body: strings.TrimSpace(out.Body), At: time.Now(), IssueDigest: snap.Digest}
		if issueDigest(items) == snap.Digest {
			dups, e := validateDuplicates(items, out.Duplicates)
			if e != nil {
				return result, e
			}
			d.Duplicates = dups
		} else {
			// A changed open set invalidates the model's comparison against
			// the prepared snapshot; recheck against the live list before
			// exposing or writing the draft.
			if err := m.recheckStaleDuplicates(ctx, desk, q.Project, items, d, &result); err != nil {
				return result, err
			}
			if result.Conflict != "" {
				return result, nil
			}
		}
		// The complete-scope constraint applies before anything actionable is
		// exposed — preview, confirmable draft with duplicates, or immediate
		// write — so no single item of a pending agreed scope can escape as an
		// independently confirmable draft, and a refusal never carries a
		// leftover draft alongside the preserved scope.
		if actions.pendingScope != nil {
			sub := &dialog.ProposalScope{Items: []dialog.Proposal{{LocalID: "submitted", Title: d.Title, Body: d.Body}}}
			ok, gerr := m.guardScopeWrite(ctx, text, sub, actions.pendingScope, actions.authorized, &result)
			if gerr != nil {
				return result, gerr
			}
			if !ok {
				return result, nil
			}
		}
		result.Draft = d
		if out.Create && len(d.Duplicates) == 0 {
			latest, err := desk.Items(ctx, q.Project)
			if err == nil {
				err = m.confirm(ctx, desk, q, latest, &result)
			}
		}
	case len(result.Files) == 0:
		return result, errors.New("empty result")
	}
	// Typed round-scope disposition (#957): a text round over a carried scope
	// with no accepted scope submission gets one isolated semantic check so an
	// explicit deferral or an explicit contradiction reaches the Connector as
	// a typed outcome instead of being re-derived from message shapes. Every
	// other round emits nothing: absence of an outcome is the keep signal, and
	// the Connector keeps its exact scope and start entry unchanged. Verifier
	// failure keeps the scope unchanged too — a failed check never invents a
	// change.
	if result.Scope == nil && err == nil && out.Scope == nil && q.SupportsProposalScope() &&
		actions != nil && actions.pendingScope != nil && !actions.authorized && !q.Confirm &&
		q.Pending == nil && result.Draft == nil && result.Reuse == "" && result.Note == nil &&
		out.ScopeDisposition != "" {
		if d, ok, derr := m.scopeDisposition(ctx, text, actions.pendingScope); derr != nil {
			slog.Warn("scope disposition check failed", "phase", "scope", "project", q.Project, "reason", redact(derr.Error(), m.secrets))
		} else if ok {
			switch d {
			case dialog.ScopePaused:
				// Paused with a nil echo per the locked Connector contract: the
				// Connector pauses its stored durable exact scope (recoverable,
				// start entry invalidated); a version-0 context echo would trip
				// its exact-scope comparison.
				result.Scope = &dialog.ScopeOutcome{Disposition: dialog.ScopePaused}
			case dialog.ScopeInvalid:
				result.Scope = &dialog.ScopeOutcome{Disposition: dialog.ScopeInvalid}
			}
		}
	}
	return result, err
}

// recheckStaleDuplicates revalidates a draft's duplicate judgment when the
// live open set no longer matches its recorded snapshot digest. A changed
// open set invalidates the earlier comparison: an independent model check
// identifies duplicates from the current list, and a list that keeps moving
// yields Conflict "changed" without writing.
func (m *modelRunner) recheckStaleDuplicates(ctx context.Context, desk *intakeapi.Client, project string, items []protocol.Item, d *draft, result *dialog.Response) error {
	digest := issueDigest(items)
	if digest == d.IssueDigest {
		return nil
	}
	ids, err := m.recheckDuplicates(ctx, project, d.Title, d.Body, items)
	if err != nil {
		return err
	}
	latest, err := desk.Items(ctx, project)
	if err != nil {
		return err
	}
	if issueDigest(latest) != digest {
		result.Conflict = "changed"
		return nil
	}
	d.Duplicates, err = validateDuplicates(latest, ids)
	if err != nil {
		return err
	}
	d.IssueDigest = digest
	return nil
}

// A changed open set invalidates the model's earlier comparison. Recheck
// without write tools and ensure the snapshot is still current before create.
func (m *modelRunner) confirm(ctx context.Context, desk *intakeapi.Client, q dialog.Request, items []protocol.Item, result *dialog.Response) error {
	d := result.Draft
	if err := m.recheckStaleDuplicates(ctx, desk, q.Project, items, d, result); err != nil {
		return err
	}
	if result.Conflict != "" {
		return nil
	}
	for _, dup := range d.Duplicates {
		if !slices.Contains(q.Ack, dup.ID) {
			result.Conflict = "duplicates"
			return nil
		}
	}
	iss, err := desk.Create(ctx, q.Project, d.Title, d.Body, d.RequestID)
	if err == nil && m.capture != nil {
		m.capture.setIssue(iss.ID)
	}
	return err
}
