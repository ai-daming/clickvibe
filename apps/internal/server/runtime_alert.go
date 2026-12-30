package server

// Issue #1085 runtime capability alert wiring (Feishu path). This file owns
// only the alert lifecycle: periodic sampling of the shared
// RuntimeCapability fact (#1085 wave 1), durable per-project dedup so one
// unchanged mismatch sends one business-readable alert across replays and
// restarts, re-arming after recovery, and bounded, non-blocking dispatch to
// the channels registered through OnRuntimeAlert (the Feishu hub). The
// fact, its matcher and its redacted diagnostics live in
// runtime_capability.go / runtime_capability_match.go; claim gating and the
// Web status exposure are separate owners. No silent degradation exists
// here or anywhere else: a blocked project stays blocked until a Runner
// genuinely satisfies the requirement again.
//
// Dispatch contract: the sampler runs on its own maintenance goroutine and
// never holds a project or issue lock, so a slow or wedged channel can
// never block a claim, the Web Console or recovery. Each episode of one
// mismatch carries a durable per-episode request ID: it is generated when
// the episode opens (the first alert after no armed signature or a changed
// signature) and stays stable across send attempts and restarts, so a
// channel's provider-side dedup keys exactly one alert per episode while
// an identical mismatch after observed recovery always alerts again under
// a fresh ID. A send's outcome class decides the retry: a confirmed
// delivery arms the signature durably; a definite non-send keeps the
// signature unarmed and retries on the next bounded round up to a finite
// attempt bound; an unknown outcome stops the episode's retries, because a
// repeat under the same request ID can no longer be proven safe. A
// not-blocked observation clears the episode: after recovery even an
// identical later mismatch alerts again. A channel only ever receives the
// projects it declared it serves.

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// runtimeAlertDirName is the durable dedup directory under the Server
	// root, one file per project.
	runtimeAlertDirName = "runtime-alerts"
	// runtimeAlertInterval is the sampling cadence and the de-facto retry
	// cadence for an undelivered alert.
	runtimeAlertInterval = time.Minute
	// runtimeAlertMaxAttempts is the finite retry bound per mismatch
	// episode: after this many bounded rounds of definite non-send the
	// Server stops retrying that episode (a new mismatch signature, or a
	// recovery plus recurrence, opens a fresh episode and alert).
	runtimeAlertMaxAttempts = 10
	// Display bounds: never more than this many Runner lines and never more
	// than this many runes per line / per full alert text.
	runtimeAlertRunnerLimit = 20
	runtimeAlertLineRunes   = 200
	runtimeAlertTextRunes   = 1200
)

// runtimeAlertSendTimeout bounds one channel's send attempt: it is a var
// only so lifecycle tests can shorten it. The bounded ctx derived from it
// propagates down to the channel's own transport; no send is abandoned on
// a goroutine the Server forgets.
var runtimeAlertSendTimeout = 35 * time.Second

// runtimeAlertSink is one registered alert channel. It declares the
// projects it serves, so an unrelated or non-Feishu project is never
// routed to it (and never turns into a permanent per-round failure log).
// The send callback performs the channel's network I/O under the bounded
// ctx and reports the transport's outcome class: ReceiptConfirmed only on
// a confirmed delivery, ReceiptNotSent on a definite non-send, and
// ReceiptUnknown when the outcome cannot be proven either way.
type runtimeAlertSink struct {
	serves func(project string) bool
	send   func(ctx context.Context, project, requestID, text string) protocol.NoticeReceiptStatus
}

// OnRuntimeAlert registers a channel that receives one deduped,
// redacted, business-readable runtime capability alert per mismatch
// episode (#1085). The callback runs outside every lock on the sampler
// goroutine with a bounded wait; it must report its true outcome class, so
// the Server arms its durable signature only on a confirmed send, retries
// a definite non-send up to the finite bound, and stops on an unknown
// outcome instead of blindly repeating.
func (s *Server) OnRuntimeAlert(serves func(project string) bool, send func(ctx context.Context, project, requestID, text string) protocol.NoticeReceiptStatus) {
	s.runtimeAlertMu.Lock()
	defer s.runtimeAlertMu.Unlock()
	s.runtimeAlerts = append(s.runtimeAlerts, runtimeAlertSink{serves: serves, send: send})
}

// MaintainRuntimeAlerts runs one sampling round at startup and then on a
// bounded interval until ctx ends. It only samples the shared fact and
// sends alerts; it never gates a claim and never writes issue state.
func (s *Server) MaintainRuntimeAlerts(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.runtimeAlertRound(ctx)
	t := time.NewTicker(runtimeAlertInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.runtimeAlertRound(ctx)
		}
	}
}

// runtimeAlertRound samples every project once. A round is sequential by
// design: with the bounded per-send timeout the whole round stays bounded,
// and sequential rounds can never double-send the same episode.
func (s *Server) runtimeAlertRound(ctx context.Context) {
	for _, name := range s.Projects() {
		fact, err := s.RuntimeCapability(name)
		if err != nil {
			slog.Error("runtime capability alert sample", "project", name, "err", Safe(err))
			continue
		}
		if !fact.Blocked {
			s.clearRuntimeAlertState(name)
			continue
		}
		s.emitRuntimeAlert(ctx, fact)
	}
}

// emitRuntimeAlert sends at most one alert per mismatch episode. The
// durable state check suppresses replays and restarts for an unchanged
// episode; with no channel serving the project nothing is sent and nothing
// is armed (a channel registering later must still see the first alert of
// the ongoing mismatch). The episode's request ID is journalled before any
// send, so a restart keeps both the provider dedup key and the finite
// attempt count exactly as the on-disk episode left them.
func (s *Server) emitRuntimeAlert(ctx context.Context, fact RuntimeCapabilityFact) {
	st := s.readRuntimeAlertState(fact.Project)
	if st.Signature == fact.Signature && (st.ArmedAt != "" || st.Unresolved || st.Attempts >= runtimeAlertMaxAttempts) {
		return
	}
	s.runtimeAlertMu.Lock()
	var sinks []runtimeAlertSink
	for _, sink := range s.runtimeAlerts {
		if sink.serves != nil && sink.send != nil && sink.serves(fact.Project) {
			sinks = append(sinks, sink)
		}
	}
	s.runtimeAlertMu.Unlock()
	if len(sinks) == 0 {
		return
	}
	if st.Signature != fact.Signature {
		// A new mismatch episode: a fresh durable request ID, distinct from
		// every earlier episode, so provider-side dedup can never suppress
		// a required fresh alert after observed recovery.
		st = runtimeAlertState{Signature: fact.Signature, RequestID: token()}
	}
	// Journal the episode and this attempt before any send: a crash or
	// restart resumes the same request ID and attempt count.
	st.Attempts++
	if err := s.writeRuntimeAlertState(fact.Project, st); err != nil {
		slog.Error("persist runtime alert episode", "project", fact.Project, "err", Safe(err))
		return
	}
	if ctx.Err() != nil {
		return
	}
	text := runtimeCapabilityAlertText(fact)
	confirmed, unknown := 0, 0
	for _, sink := range sinks {
		sctx, cancel := context.WithTimeout(ctx, runtimeAlertSendTimeout)
		status := sink.send(sctx, fact.Project, st.RequestID, text)
		cancel()
		switch status {
		case protocol.ReceiptConfirmed:
			confirmed++
		case protocol.ReceiptUnknown:
			unknown++
		}
	}
	if ctx.Err() != nil {
		// The Server is shutting down mid-round: the attempt stays
		// journalled and the episode resumes on the next start; no outcome
		// class is guessed from a cancelled round.
		return
	}
	switch {
	case confirmed > 0:
		st.ArmedAt = s.now().UTC().Format(time.RFC3339Nano)
		if err := s.writeRuntimeAlertState(fact.Project, st); err != nil {
			slog.Error("persist runtime alert signature", "project", fact.Project, "err", Safe(err))
		}
	case unknown > 0:
		// An unknown outcome means a repeat under the same request ID can
		// no longer be proven safe against provider-side dedup: stop this
		// episode's retries loudly instead of blindly repeating every
		// round. A new mismatch signature — or recovery plus recurrence —
		// opens a fresh episode.
		st.Unresolved = true
		if err := s.writeRuntimeAlertState(fact.Project, st); err != nil {
			slog.Error("persist runtime alert state", "project", fact.Project, "err", Safe(err))
		}
		slog.Error("运行期失配告警结果未知，本轮起停止重试（恢复或新的失配将开启新告警）",
			"project", fact.Project, "request_id", clipRunes(st.RequestID, 64))
	default:
		if st.Attempts >= runtimeAlertMaxAttempts {
			slog.Error("运行期失配告警重试达到有限上限，本失配回合停止重试（恢复或新的失配将开启新告警）",
				"project", fact.Project, "request_id", clipRunes(st.RequestID, 64), "attempts", st.Attempts)
		}
	}
}

// runtimeAlertState is the durable dedup record of one project's mismatch
// episode: the fact signature (stable identity, never display wording),
// the episode's request ID used as the channel's provider dedup key, the
// attempt count behind the finite retry bound, and the instant a send was
// confirmed (which arms the signature).
type runtimeAlertState struct {
	Signature  string `json:"signature"`
	RequestID  string `json:"request_id,omitempty"`
	ArmedAt    string `json:"armed_at,omitempty"`
	Attempts   int    `json:"attempts,omitempty"`
	Unresolved bool   `json:"unresolved,omitempty"`
}

func (s *Server) runtimeAlertPath(project string) string {
	return filepath.Join(s.root, runtimeAlertDirName, hash("runtime-alert", project)+".json")
}

func (s *Server) readRuntimeAlertState(project string) runtimeAlertState {
	if s.root == "" {
		return runtimeAlertState{}
	}
	b, err := os.ReadFile(s.runtimeAlertPath(project))
	if err != nil {
		return runtimeAlertState{}
	}
	var st runtimeAlertState
	if err := json.Unmarshal(b, &st); err != nil {
		// A corrupt record reads as a fresh episode: the worst case is one
		// repeat alert, never a suppressed one.
		return runtimeAlertState{}
	}
	return st
}

func (s *Server) writeRuntimeAlertState(project string, st runtimeAlertState) error {
	if s.root == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(s.root, runtimeAlertDirName), 0o700); err != nil {
		return err
	}
	return s.atomicWrite(s.runtimeAlertPath(project), st)
}

func (s *Server) clearRuntimeAlertState(project string) {
	if s.root == "" {
		return
	}
	if err := os.Remove(s.runtimeAlertPath(project)); err != nil && !os.IsNotExist(err) {
		slog.Error("clear runtime alert state", "project", project, "err", Safe(err))
	}
}

// runtimeCapabilityAlertText renders one bounded, redacted, business
// -readable alert from the shared fact. Every diagnostic message is the
// wave-1 fact's already-redacted single-line text; this renderer only
// clips and bounds, never re-derives causes.
func runtimeCapabilityAlertText(fact RuntimeCapabilityFact) string {
	var b strings.Builder
	b.WriteString("⚠️ 运行期能力失配 · 项目 " + fact.Project + "\n")
	b.WriteString("工单所需 CLI/模型能力当前没有任何在线 Runner 满足：已暂停派发，不降级、不盲派。\n")
	if len(fact.Requirements) > 0 {
		b.WriteString("所需能力：")
		for i, r := range fact.Requirements {
			if i > 0 {
				b.WriteString("；")
			}
			b.WriteString(clipRunes(r.Identity+"："+r.CLI+" / "+r.Model, runtimeAlertLineRunes))
		}
		b.WriteByte('\n')
	}
	b.WriteString("已检查 Runner：\n")
	overflow := false
	for i, r := range fact.Runners {
		if i >= runtimeAlertRunnerLimit {
			overflow = true
			break
		}
		state := "离线"
		if r.Online {
			state = "在线"
		}
		var causes []string
		for _, d := range r.Diagnostics {
			causes = append(causes, clipRunes(d.Message, runtimeAlertLineRunes))
		}
		reason := "未上报不可用原因"
		if len(causes) > 0 {
			reason = strings.Join(causes, "；")
		}
		b.WriteString("- " + clipRunes(r.ID, 80) + "（" + state + "）：" + clipRunes(reason, runtimeAlertLineRunes) + "\n")
	}
	if overflow {
		b.WriteString("（其余 Runner 未逐一列出）\n")
	}
	b.WriteString("修复后 Runner 重新满足条件即自动恢复派发。")
	return clipRunes(b.String(), runtimeAlertTextRunes)
}
