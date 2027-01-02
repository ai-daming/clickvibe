package intake

// Permanent evidence for every actual Intake model call (#641).
//
// Each model invocation is captured into a durable local spool under the
// Intake data directory: original prompt, raw output, tool calls and
// results, material references with the digest of the exact bytes read,
// obtainable native session bytes, usage, judgment and outcome. The spool is
// group-addressed by the original private conversation identity and keyed to
// the triggering message/draft so a restart or archive retry can hand the
// same bytes off without re-running the model or creating another Issue.
//
// The user-visible response is fail-open to a remote archive outage: a
// Server outage never fails the discussion and never drops the local
// original. Local evidence durability itself is fail-closed: the model is
// not launched until the raw input is durably persisted, an output that
// cannot be persisted is not reported as success, and cleanup keeps the
// private CLI state directory and spool until the captured bytes are safely
// persisted locally and, after a successful handoff, the Server confirms
// every attachment and the call record.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	tw "github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

type archiveWriter interface {
	Archive(context.Context, protocol.IntakeRecord) error
	ArchiveAttachment(context.Context, string, protocol.IntakeAttachmentMeta, io.Reader) (protocol.IntakeAttachment, error)
}

// roundCapture carries the per-request call identity and links. It is
// attached to a per-request copy of modelRunner, never shared across turns.
type roundCapture struct {
	spool        *callSpool
	sink         archiveWriter
	server       string
	token        string
	scope        protocol.IntakeScope
	archiveToken string
	messageID    string
	confirmTag   string
	seqBase      int64

	mu      sync.Mutex
	calls   []*captureCall
	last    *captureCall
	current *captureCall
	callSeq int
	issue   string
}

type captureCall struct {
	key  string
	seq  int64
	dir  string
	root string
	mu   sync.Mutex
	env  spoolEnvelope
	// occupancy holds the cross-process lock of the call directory from
	// the claimed begin until the round handoff; nil once released.
	occupancy *os.File
}

// release drops the call's occupancy lock: idempotent, the lock is
// released by the close itself — the kernel never needs an explicit
// unlock. Older records without occupancy release as nil.
func (c *captureCall) release() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	f := c.occupancy
	c.occupancy = nil
	c.mu.Unlock()
	if f == nil {
		return nil
	}
	return f.Close()
}

func newRoundCapture(cfg Config, token string, q dialog.Request, sink archiveWriter) *roundCapture {
	scope := protocol.IntakeScope{}
	if q.IntakeScope != nil && q.IntakeScope.Valid() == nil {
		scope = *q.IntakeScope
	} else {
		// Backward-compatible fallback for an older Connector that does
		// not send the stable conversation identity yet. New Connectors
		// always supply q.IntakeScope; the Server still resolves the
		// authoritative scope from the archive credential/binding.
		scope = protocol.IntakeScope{
			Channel:      protocol.IntakeChannelWeb,
			Conversation: "round:" + protocol.RunSession(q.Scope),
			Project:      q.Project,
		}
	}
	// The call evidence keys to the triggering event (#949): an explicit
	// triggering message uses its ID; a start operation round has no
	// triggering message and anchors on its decision sequence instead of
	// whatever message the window happens to end with.
	messageID := q.TriggerMessageID()
	if messageID == "" && q.Trigger.Kind == "" {
		// Legacy inference: the window's last message keyed the evidence.
		if n := len(q.Messages); n > 0 {
			messageID = q.Messages[n-1].ID
			if messageID == "" && q.Messages[n-1].Seq > 0 {
				messageID = fmt.Sprintf("mseq-%d", q.Messages[n-1].Seq)
			}
		}
	}
	confirmTag := ""
	if messageID == "" && q.Event() == dialog.TriggerStart && q.ArchiveSeq > 0 {
		confirmTag = fmt.Sprintf("start:%d", q.ArchiveSeq)
	}
	if messageID == "" && confirmTag == "" {
		if q.Pending != nil && q.Pending.RequestID != "" {
			confirmTag = q.Pending.RequestID
		} else if q.Pending != nil && q.Pending.Version > 0 {
			confirmTag = fmt.Sprintf("v%d", q.Pending.Version)
		} else {
			confirmTag = "round"
		}
	}
	seqBase := q.ArchiveSeq
	if seqBase == 0 && len(q.Messages) > 0 {
		seqBase = q.Messages[len(q.Messages)-1].Seq
	}
	return &roundCapture{
		spool: newCallSpool(cfg), sink: sink, server: cfg.Server, token: token,
		scope: scope, archiveToken: q.ArchiveToken, messageID: messageID,
		confirmTag: confirmTag, seqBase: seqBase,
	}
}

func (r *roundCapture) prefix() string {
	if r.messageID != "" {
		return r.messageID
	}
	return "confirm:" + r.confirmTag
}

func (r *roundCapture) sessionMarker() string {
	s := r.scope
	return protocol.RunSession(strings.Join([]string{s.Channel, s.Conversation, s.User, s.Project, s.Chat, s.Bot, s.Root}, "\x00"))
}

func (r *roundCapture) nextKey(kind string) (key string, seq int64, dir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.callSeq++
	n := r.callSeq
	seq = r.seqBase + int64(n)
	if r.seqBase == 0 {
		seq = int64(n)
	}
	key = fmt.Sprintf("%s:call:%02d:%s", r.prefix(), n, kind)
	dir = spoolDirFor(r.spool.root, r.scope, key)
	return key, seq, dir
}

// begin claims and durably persists the spool directory for one model call
// before the model is allowed to run. Evidence capture is a mandatory
// precondition of a production authorized session (#641): any failure here
// is returned as an error so the caller aborts instead of launching an
// uncaptured model. A claim that finds the call directory already occupied
// fails closed instead of moving to a fresh slot: retrying a request whose
// call evidence already exists must never launch a second model call.
func (r *roundCapture) begin(kind, prompt, cli, model string) (*captureCall, error) {
	key, seq, dir := r.nextKey(kind)
	if _, err := os.Stat(dir); err == nil {
		return nil, fmt.Errorf("调用留证目录已存在，拒绝重复启动模型: %w", os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("无法检查调用留证目录: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, fmt.Errorf("无法创建调用留证目录: %w", err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("调用留证目录已存在，拒绝重复启动模型: %w", err)
		}
		return nil, fmt.Errorf("无法认领调用留证目录: %w", err)
	}
	occ, err := occupySpool(dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("无法认领调用留证目录: %w", err)
	}
	rec := protocol.IntakeRecord{
		Scope: r.scope,
		Key:   key,
		Kind:  protocol.IntakeKindCall,
		Time:  time.Now().UTC().Format(time.RFC3339Nano),
		Seq:   seq,
		Call: &protocol.IntakeCall{
			Kind: "discussion", Session: r.sessionMarker(), Launch: int(seq), Attempt: 1,
			CLI: cli, Model: model, Input: prompt, Outcome: "running",
		},
	}
	rec.Call.Kind = kind
	clearLast := func() {
		r.mu.Lock()
		r.last = nil
		r.mu.Unlock()
	}
	env := spoolEnvelope{Record: rec, ArchiveToken: r.archiveToken}
	if err := persistSpoolEnvelope(dir, env); err != nil {
		_ = occ.Close()
		os.RemoveAll(dir)
		clearLast()
		return nil, fmt.Errorf("无法持久化调用留证记录: %w", err)
	}
	c := &captureCall{key: key, seq: seq, dir: dir, root: r.spool.root, env: env, occupancy: occ}
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.last = c
	r.current = c
	r.mu.Unlock()
	return c, nil
}

func (r *roundCapture) endCurrent(c *captureCall) {
	if c == nil {
		return
	}
	r.mu.Lock()
	if r.current == c {
		r.current = nil
	}
	r.mu.Unlock()
}

func (r *roundCapture) setLastDecision(decision string) {
	r.mu.Lock()
	c := r.last
	r.mu.Unlock()
	if c == nil {
		return
	}
	c.mu.Lock()
	c.env.Record.Call.Decision = decision
	c.mu.Unlock()
}

func (r *roundCapture) setIssue(issue string) {
	if issue == "" {
		return
	}
	r.mu.Lock()
	r.issue = issue
	r.mu.Unlock()
}

func (r *roundCapture) observeMaterial(a Attachment, b []byte) {
	r.mu.Lock()
	c := r.current
	r.mu.Unlock()
	if c == nil {
		return
	}
	sum := sha256.Sum256(b)
	ref := a.ID
	if ref == "" {
		ref = a.Ref
	}
	if ref == "" {
		ref = a.Name
	}
	if ref == "" {
		return
	}
	m := protocol.IntakeMaterial{Ref: ref, Digest: hex.EncodeToString(sum[:])}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, old := range c.env.Record.Call.Material {
		if old.Ref == m.Ref && old.Digest == m.Digest && old.Version == m.Version {
			return
		}
	}
	c.env.Record.Call.Material = append(c.env.Record.Call.Material, m)
}

// snapshot returns a deep copy of the envelope. The copy happens under
// the mutex so a caller serializing the snapshot cannot race with a late
// callback still mutating the live record (for example addTool appending
// to Record.Call.Tools while finalize persists the call).
func (c *captureCall) snapshot() (spoolEnvelope, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked()
}

// snapshotLocked requires c.mu held. A JSON round trip gives a fully
// independent copy: the live Call pointer stays shared with late mutators.
func (c *captureCall) snapshotLocked() (spoolEnvelope, error) {
	raw, err := json.Marshal(c.env)
	if err != nil {
		return spoolEnvelope{}, fmt.Errorf("snapshot call record: %w", err)
	}
	var env spoolEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return spoolEnvelope{}, fmt.Errorf("snapshot call record: %w", err)
	}
	return env, nil
}

func (c *captureCall) addTool(name string, args json.RawMessage, res modeltools.Result) {
	if c == nil {
		return
	}
	out, err := json.Marshal(res)
	if err != nil {
		out = []byte(err.Error())
	}
	c.mu.Lock()
	c.env.Record.Call.Tools = append(c.env.Record.Call.Tools, protocol.IntakeToolCall{
		Name: name, Input: string(args), Output: string(out),
	})
	c.mu.Unlock()
}

func (c *captureCall) update(fn func(*protocol.IntakeCall)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.env.Record.Call != nil {
		fn(c.env.Record.Call)
	}
	c.mu.Unlock()
}

// refreshSelection recomputes the call's credential-selection outcome and
// launch totals from the call's current outcome and observed request facts
// (#1194). A call without a selection (no recognized credential evidence)
// stays without one.
func (c *captureCall) refreshSelection() {
	c.update(refreshCallCredentialSelection)
}

func (c *captureCall) addMissing(gap string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	appendMissingRecord(&c.env.Record, gap)
	c.mu.Unlock()
}

func (c *captureCall) setOutcome(outcome, cause string) {
	c.update(func(call *protocol.IntakeCall) {
		call.Outcome = outcome
		if cause != "" {
			call.Cause = cause
		}
	})
}

func (c *captureCall) persist() error {
	if c == nil {
		return nil
	}
	env, envErr := c.snapshot()
	if envErr != nil {
		return envErr
	}
	if env.Record.Call != nil && env.Record.Call.Kind == "" {
		return errors.New("call record without kind")
	}
	perr := persistSpoolEnvelope(c.dir, env)
	if perr == nil {
		if c.root != "" {
			// A successful primary write supersedes any deferred copy from
			// an earlier transient persistence failure.
			_ = removePendingEnvelope(c.root, c.dir)
		}
		return nil
	}
	if c.root == "" {
		return perr
	}
	// The call directory itself may be temporarily unwritable (or its
	// rename blocked) while the spool root is still writable. Keep the
	// complete latest record in a durable pending sidecar so a later drain
	// can merge it into the call directory without re-running the model.
	if ferr := persistPendingEnvelope(c.root, c.dir, env); ferr != nil {
		return fmt.Errorf("persist call record: %w (pending sidecar: %v)", perr, ferr)
	}
	return nil
}

// salvage copies any allowlisted native session bytes out of the private CLI
// state inside this call's spool directory into the durable call files. It
// leaves the state directory in place when copying fails (fail-closed).
func (c *captureCall) salvage() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	env, err := c.snapshotLocked()
	c.mu.Unlock()
	if err != nil {
		return err
	}
	_, err = salvageCLIState(c.dir, &env)
	c.mu.Lock()
	c.env.Record = env.Record
	c.mu.Unlock()
	return err
}

// observeTools wraps the outermost tool handler so every real tool call and
// result from all composed layers (project, material, draft, authorization,
// ready) is captured with the call it belonged to.
func observeTools(h modeltools.Handler, c *captureCall) modeltools.Handler {
	if c == nil {
		return h
	}
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		res := next(id, name, args)
		c.addTool(name, args, res)
		return res
	}
	return h
}

// finalize links every call of the round to the draft version and Issue it
// contributed to (when any), then persists the finalized records locally.
func (r *roundCapture) finalize(q dialog.Request, result dialog.Response) {
	if r == nil {
		return
	}
	draftVersion := 0
	if result.Draft != nil {
		draftVersion = result.Draft.Version
	} else if q.Pending != nil && (result.Reuse != "" || q.Confirm) {
		draftVersion = q.Pending.Version
	} else if q.Pending != nil {
		r.mu.Lock()
		hasDraftAuth := false
		for _, c := range r.calls {
			c.mu.Lock()
			if c.env.Record.Call != nil && c.env.Record.Call.Kind == "draft_authorize" {
				hasDraftAuth = true
			}
			c.mu.Unlock()
		}
		r.mu.Unlock()
		if hasDraftAuth {
			draftVersion = q.Pending.Version
		}
	}
	issue := result.Reuse
	r.mu.Lock()
	if issue == "" {
		issue = r.issue
	}
	calls := append([]*captureCall(nil), r.calls...)
	r.mu.Unlock()
	for _, c := range calls {
		c.update(func(call *protocol.IntakeCall) {
			if call.DraftVersion == 0 && draftVersion > 0 {
				call.DraftVersion = draftVersion
			}
			if call.Issue == "" && issue != "" {
				call.Issue = issue
			}
		})
		if err := persistCallRetry(c); err != nil {
			slog.Warn("intake call archive pending", "reason", "cannot persist finalized call record")
		}
	}
}

func (r *roundCapture) handoff(ctx context.Context) {
	if r == nil {
		return
	}
	r.mu.Lock()
	calls := append([]*captureCall(nil), r.calls...)
	r.mu.Unlock()
	if len(calls) == 0 {
		return
	}
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, c := range calls {
		sink := r.sink
		// A per-entry archive token is authoritative and survives restarts.
		if c.env.ArchiveToken != "" {
			sink = intakeapi.NewArchiveClient(r.server, r.token, c.env.ArchiveToken)
		}
		// Every call drops its own occupancy before handoff; archiveSpoolEntry
		// re-claims the same non-blocking lock for the actual handoff, so all
		// calls release even when this round has no archive sink.
		_ = c.release()
		if sink == nil {
			continue
		}
		if err := archiveSpoolEntry(hctx, sink, c.dir); err != nil {
			if errors.Is(err, tw.ErrOccupied) {
				continue
			}
			slog.Warn("intake call archive pending", "kind", c.env.Record.Call.Kind, "reason", archiveReason(err))
		}
	}
	// Retry other pending calls of this same original conversation while an
	// authenticated archive client for it is live. Each entry carries its
	// own persisted archive token, so a retry never needs a new model call.
	r.drainScope(hctx)
}

func (r *roundCapture) drainScope(ctx context.Context) {
	entries, err := os.ReadDir(r.spool.entriesDir())
	if err != nil {
		return
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(r.spool.entriesDir(), ent.Name())
		env, err := readSpoolEnvelope(dir)
		if err != nil || env.Record.Scope != r.scope {
			continue
		}
		var sink archiveWriter
		if env.ArchiveToken != "" {
			sink = intakeapi.NewArchiveClient(r.server, r.token, env.ArchiveToken)
		} else if r.archiveToken == "" {
			continue
		} else {
			sink = r.sink
		}
		if sink == nil {
			continue
		}
		// archiveSpoolEntry takes the same non-blocking occupancy lock, so
		// concurrent requests can never race the same spool directory.
		if err := archiveSpoolEntry(ctx, sink, dir); err != nil {
			if errors.Is(err, tw.ErrOccupied) {
				continue
			}
			slog.Warn("intake call archive pending", "reason", archiveReason(err))
		}
	}
}

func archiveReason(err error) string {
	if err == nil {
		return ""
	}
	var f *intakeapi.Failure
	if errors.As(err, &f) {
		if strings.Contains(f.Reason, "HTTP 409") {
			return "archive conflict"
		}
		return f.Operation + ": " + f.Reason
	}
	msg := err.Error()
	if strings.Contains(msg, "intake archive key conflict") || strings.Contains(msg, "HTTP 409") {
		return "archive conflict"
	}
	if strings.Contains(msg, "spool") {
		return "local spool error"
	}
	return "archive unavailable"
}
