package connector

// Issue #1085: the Feishu delivery end of the Server's deduped runtime
// capability alert. The Server (runtime_alert.go) samples the shared
// capability fact, dedupes durably per project mismatch signature and
// dispatches at most one bounded, redacted, business-readable alert per
// changed mismatch; this hub only routes it to the project's bound Feishu
// group chat. The send is a single top-level group message (the same
// stable-uuid transport as the auto topic root), so a Server-side replay of
// the same alert signature within the provider's uuid window can never
// double-post, and a definite failure is auditable without ever blocking
// the Server's scheduling or the Web Console's mismatch status.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// auditEntryRuntimeAlert is this send path's audit entry kind. It lives
// here, not in audit.go, so the alert wiring stays one self-owned file.
const auditEntryRuntimeAlert = "runtime_capability_alert"

// notifyRuntimeAlert delivers one Server runtime capability alert to the
// project's bound group chat. It returns nil only on a confirmed send (a
// usable message id); a foreign project or a missing destination chat is a
// definite non-send error, so the Server keeps its dedup signature unarmed
// and retries on its next sampling round instead of silently dropping the
// alert.
func (h *feishuHub) notifyRuntimeAlert(project, signature, text string) error {
	if h == nil || h.eng == nil {
		return errors.New("运行期失配告警：飞书通道未就绪")
	}
	if project != h.cfg.Project {
		return fmt.Errorf("运行期失配告警：本通道服务项目 %q，非 %q，拒绝投递", h.cfg.Project, project)
	}
	chat := h.runtimeAlertChat(project)
	if chat == "" {
		return fmt.Errorf("运行期失配告警：项目 %s 尚未绑定飞书会话，暂无法投递", project)
	}
	key := "runtime-alert/" + signature
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return fmt.Errorf("运行期失配告警正文编码失败: %w", err)
	}
	id, err := h.cli.postRoot(ctx, "feishu 运行期失配告警", chat, key, "text", string(content))
	if err == nil && !validFsID(id) {
		err = unknownFailf("feishu 运行期失配告警", "服务未返回消息号")
	}
	f := auditFact{Project: project, Entry: auditEntryRuntimeAlert,
		RequestID: key, MessageID: id, Effect: "runtime capability alert"}
	if err != nil {
		f.Outcome, f.Reason = auditFailed, errMessage(err, h.secrets)
	} else {
		f.Outcome = auditSent
	}
	h.audit(f)
	return err
}

// runtimeAlertChat picks the alert destination: the hub's own bound socket
// chat when configured, otherwise the project's first known Feishu
// conversation served by this bot. The choice is deterministic; the alert
// is project-level, so no per-issue topic binding applies.
func (h *feishuHub) runtimeAlertChat(project string) string {
	if h.cfg.socketChat != "" {
		return h.cfg.socketChat
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, conv := range h.eng.st.st.Convs {
		if conv.Kind == "feishu" && conv.Root != "" && conv.Project == project && h.eng.fsBotMatch(conv) {
			return conv.Chat
		}
	}
	return ""
}
