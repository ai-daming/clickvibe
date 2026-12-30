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
// never block a claim, the Web Console or recovery. Each send is bounded by
// runtimeAlertSendTimeout; a channel that definitely did not deliver keeps
// the signature unarmed so the next round retries (the cadence is the
// retry bound), and a confirmed delivery arms the signature durably so the
// same unchanged mismatch never re-alerts. A not-blocked observation
// clears the armed signature: after recovery even an identical later
// mismatch alerts again.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// runtimeAlertDirName is the durable dedup directory under the Server
	// root, one hashed file per project.
	runtimeAlertDirName = "runtime-alerts"
	// runtimeAlertInterval is the sampling cadence and the de-facto retry
	// bound for an undelivered alert.
	runtimeAlertInterval = time.Minute
	// runtimeAlertSendTimeout bounds one channel's send attempt, whatever
	// the channel itself does.
	runtimeAlertSendTimeout = 35 * time.Second
	// Display bounds: never more than this many Runner lines and never more
	// than this many runes per line / per full alert text.
	runtimeAlertRunnerLimit = 20
	runtimeAlertLineRunes   = 200
	runtimeAlertTextRunes   = 1200
)

// runtimeAlertSink is one registered alert channel. The send callback
// performs the channel's network I/O and returns nil only on a confirmed
// delivery; it must never block past runtimeAlertSendTimeout.
type runtimeAlertSink struct {
	send func(project, signature, text string) error
}

// OnRuntimeAlert registers a channel that receives one deduped,
// redacted, business-readable runtime capability alert per changed project
// mismatch (#1085). The callback runs outside every lock on the sampler
// goroutine with a bounded wait; it returns nil only when the channel
// confirmed the send, so an unknown or failed outcome keeps the Server's
// dedup signature unarmed and the next sampling round retries.
func (s *Server) OnRuntimeAlert(notify func(project, signature, text string) error) {
	s.runtimeAlertMu.Lock()
	defer s.runtimeAlertMu.Unlock()
	s.runtimeAlerts = append(s.runtimeAlerts, runtimeAlertSink{send: notify})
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
// and sequential rounds can never double-send the same signature.
func (s *Server) runtimeAlertRound(ctx context.Context) {
	for _, name := range s.Projects() {
		fact, err := s.RuntimeCapability(name)
		if err != nil {
			slog.Error("runtime capability alert sample", "project", name, "err", Safe(err))
			continue
		}
		if !fact.Blocked {
			s.clearRuntimeAlertSignature(name)
			continue
		}
		s.emitRuntimeAlert(ctx, fact)
	}
}

// emitRuntimeAlert sends at most one alert for this fact. The durable
// signature check suppresses replays and restarts for an unchanged
// mismatch; with no registered channel nothing is sent and nothing is
// armed (a channel registering later must still see the first alert of the
// ongoing mismatch).
func (s *Server) emitRuntimeAlert(ctx context.Context, fact RuntimeCapabilityFact) {
	if prev := s.readRuntimeAlertSignature(fact.Project); prev == fact.Signature {
		return
	}
	s.runtimeAlertMu.Lock()
	sinks := append([]runtimeAlertSink(nil), s.runtimeAlerts...)
	s.runtimeAlertMu.Unlock()
	if len(sinks) == 0 {
		return
	}
	text := runtimeCapabilityAlertText(fact)
	delivered := 0
	for _, sink := range sinks {
		if s.runtimeAlertSend(ctx, sink.send, fact.Project, fact.Signature, text) {
			delivered++
		}
	}
	if delivered == 0 {
		// Every channel failed or timed out: keep the signature unarmed, so
		// the next round retries the same alert while the mismatch persists.
		// The failures are already logged per channel with bounded causes.
		return
	}
	if err := s.writeRuntimeAlertSignature(fact.Project, fact.Signature); err != nil {
		slog.Error("persist runtime alert signature", "project", fact.Project, "err", Safe(err))
	}
}

// runtimeAlertSend runs one channel's send with a hard server-side bound:
// the callback runs on its own goroutine and a channel that never returns
// within runtimeAlertSendTimeout counts as undelivered (the goroutine is
// abandoned; the channel's own transport timeout should release it). The
// failure is logged once with a bounded, redacted cause.
func (s *Server) runtimeAlertSend(ctx context.Context, send func(project, signature, text string) error, project, signature, text string) bool {
	type outcome struct{ err error }
	ch := make(chan outcome, 1)
	go func() { ch <- outcome{send(project, signature, text)} }()
	var err error
	select {
	case o := <-ch:
		err = o.err
	case <-time.After(runtimeAlertSendTimeout):
		err = context.DeadlineExceeded
	case <-ctx.Done():
		err = ctx.Err()
	}
	if err == nil {
		return true
	}
	cause := "告警发送失败：" + Safe(err)
	if errors.Is(err, context.DeadlineExceeded) {
		cause = "告警发送超时"
	}
	slog.Error("runtime capability alert send", "project", project,
		"err", clipRunes(cause, runtimeAlertLineRunes))
	return false
}

// runtimeAlertState is the durable dedup record of one project's last
// confirmed alert: only the fact signature (stable identity, never display
// wording) plus the instant it was armed.
type runtimeAlertState struct {
	Signature string `json:"signature"`
	ArmedAt   string `json:"armed_at,omitempty"`
}

func (s *Server) runtimeAlertPath(project string) string {
	return filepath.Join(s.root, runtimeAlertDirName, hash("runtime-alert", project)+".json")
}

func (s *Server) readRuntimeAlertSignature(project string) string {
	if s.root == "" {
		return ""
	}
	b, err := os.ReadFile(s.runtimeAlertPath(project))
	if err != nil {
		return ""
	}
	var st runtimeAlertState
	if err := json.Unmarshal(b, &st); err != nil {
		// A corrupt record reads as unarmed: the worst case is one repeat
		// alert, never a suppressed one.
		return ""
	}
	return st.Signature
}

func (s *Server) writeRuntimeAlertSignature(project, signature string) error {
	if s.root == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(s.root, runtimeAlertDirName), 0o700); err != nil {
		return err
	}
	st := runtimeAlertState{Signature: signature, ArmedAt: s.now().UTC().Format(time.RFC3339Nano)}
	return s.atomicWrite(s.runtimeAlertPath(project), st)
}

func (s *Server) clearRuntimeAlertSignature(project string) {
	if s.root == "" {
		return
	}
	if err := os.Remove(s.runtimeAlertPath(project)); err != nil && !os.IsNotExist(err) {
		slog.Error("clear runtime alert signature", "project", project, "err", Safe(err))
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
