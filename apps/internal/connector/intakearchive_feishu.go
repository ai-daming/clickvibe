package connector

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Authenticated Feishu archive retrieval (#641). The command is an explicit
// operator request, never a natural-language routing rule: it is accepted
// only from a verified Feishu event whose bot, project, chat, topic root and
// open_id bind exactly to the original conversation (or its evicted
// tombstone). Everything is delivered privately to that open_id via a DM;
// the group topic receives at most a short acknowledgement containing no
// body, original bytes or download link.

const fsArchiveCommand = "导出原始记录"

func isFeishuArchiveCommand(text string) bool {
	switch strings.TrimSpace(text) {
	case fsArchiveCommand, "/archive":
		return true
	}
	return false
}

type archiveExportAttachment struct {
	Name        string
	ContentType string
	Digest      string
	Data        []byte
	Missing     string
}

// feishuArchiveTargetLocked checks the exact original-conversation binding.
// Caller holds e.mu.
func (e *Engine) feishuArchiveTargetLocked(job fsJob) (protocol.IntakeScope, bool) {
	if job.Project != "" && job.Project != e.cfg.Feishu.Project {
		return protocol.IntakeScope{}, false
	}
	if job.AppID == "" || job.AppID != e.cfg.Feishu.AppID {
		return protocol.IntakeScope{}, false
	}
	if job.User == "" || job.Chat == "" || job.Who == "" {
		return protocol.IntakeScope{}, false
	}
	group := job.Kind == fsChatGrp
	if !group && job.Kind != fsChatP2P {
		return protocol.IntakeScope{}, false
	}
	match := func(s protocol.IntakeScope) bool {
		if s.Channel != protocol.IntakeChannelFeishu || s.Project != e.cfg.Feishu.Project ||
			s.Chat != job.Chat || s.Bot != job.AppID || s.User != job.Who {
			return false
		}
		if fsProposerOpenID(s.User) != job.User {
			return false
		}
		if group {
			return strings.HasPrefix(s.User, fsIDPre+fsChatGrp+":") && s.Root == job.Root
		}
		return strings.HasPrefix(s.User, fsIDPre+fsChatP2P+":")
	}
	for _, c := range e.st.st.Convs {
		if c.Kind == "feishu" {
			if s := c.archiveScope(); match(s) {
				return s, true
			}
		}
	}
	for _, t := range e.st.st.ArchiveTombstones {
		if match(t.Scope) {
			return t.Scope, true
		}
	}
	return protocol.IntakeScope{}, false
}

// feishuArchiveExport resolves the original conversation, flushes any
// pending archive facts and returns all private records plus original
// attachment bytes for private delivery.
func (e *Engine) feishuArchiveExport(ctx context.Context, job fsJob) (scope protocol.IntakeScope, records []protocol.IntakeRecord, atts []archiveExportAttachment, found bool, err error) {
	e.mu.Lock()
	e.flushArchivesLocked()
	scope, found = e.feishuArchiveTargetLocked(job)
	e.mu.Unlock()
	if !found {
		return scope, nil, nil, false, nil
	}
	records, err = e.archiveRecords(ctx, scope, "", 0, "")
	if err != nil {
		return scope, nil, nil, true, err
	}
	for _, rec := range records {
		if rec.Kind != protocol.IntakeKindAttachment {
			continue
		}
		if rec.Attachment == nil {
			if rec.Missing != "" {
				atts = append(atts, archiveExportAttachment{
					Name: rec.Key, Missing: rec.Missing,
				})
			}
			continue
		}
		a := archiveExportAttachment{
			Name:        rec.Attachment.Name,
			ContentType: rec.Attachment.ContentType,
			Digest:      rec.Attachment.Digest,
		}
		if a.Name == "" {
			a.Name = rec.Key + ".bin"
		}
		data, aerr := e.archiveAttachmentBytes(ctx, scope, rec.Attachment.Digest)
		if aerr != nil {
			var pe *phaseErr
			if errors.As(aerr, &pe) && pe.Status == 404 {
				a.Missing = "归档附件缺失，原始字节已不存在"
			} else {
				return scope, nil, nil, true, aerr
			}
		} else {
			a.Data = data
		}
		atts = append(atts, a)
	}
	return scope, records, atts, true, nil
}

// processArchiveCommand delivers the private archive to the verified
// original proposer. Any failure is reported privately with a bounded
// diagnostic; the group never sees private body text or original bytes.
func (h *feishuHub) processArchiveCommand(ctx context.Context, job fsJob) {
	dctx, cancel := context.WithTimeout(ctx, h.eng.cfg.timeout()+time.Minute)
	defer cancel()
	scope, records, atts, found, err := h.eng.feishuArchiveExport(dctx, job)
	sendPrivate := func(key, text string) {
		if _, serr := h.cli.sendTextOpenID(dctx, job.User, key, text); serr != nil {
			h.logf("intake: 飞书私有归档通知未确认: %s", errMessage(serr, h.secrets))
		}
	}
	if err != nil {
		sendPrivate("archive-"+job.MsgID+"-error", "导出失败："+errMessage(err, h.secrets))
		if job.Kind == fsChatGrp {
			_ = h.cli.reply(dctx, job.Root, "feishu-"+job.MsgID+"-archive-ack", "导出未完成，详情已私聊。")
		}
		return
	}
	if !found || (len(records) == 0 && len(atts) == 0) {
		sendPrivate("archive-"+job.MsgID+"-empty", "当前会话没有可导出的原始记录。")
		if job.Kind == fsChatGrp {
			_ = h.cli.reply(dctx, job.Root, "feishu-"+job.MsgID+"-archive-ack", "没有可导出的原始记录，详情已私聊。")
		}
		return
	}
	convID := scope.Conversation
	// Serialize all records as JSON lines and split into bounded private
	// text segments so no single Feishu message exceeds its size limit.
	var b strings.Builder
	for _, rec := range records {
		raw, merr := json.Marshal(rec)
		if merr != nil {
			continue
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	r := []rune(b.String())
	const segRunes = 2800
	total := (len(r) + segRunes - 1) / segRunes
	if total == 0 {
		total = 1
	}
	for i := 0; i < total; i++ {
		start := i * segRunes
		end := start + segRunes
		if end > len(r) {
			end = len(r)
		}
		part := string(r[start:end])
		key := "archive-" + convID + "-" + job.MsgID + "-rec-" + itoa(i)
		id, serr := h.cli.sendTextOpenID(dctx, job.User, key, part)
		h.audit(auditFact{Project: job.Project, Entry: auditEntryReply,
			RequestID: key, MessageID: id, Outcome: auditSent,
			Effect: "private archive record " + itoa(i+1) + "/" + itoa(total)})
		if serr != nil {
			f := auditFact{Project: job.Project, Entry: auditEntryReply,
				RequestID: key, Outcome: auditFailed, Reason: errMessage(serr, h.secrets)}
			if fsOutcomeUnknown(serr) {
				f.Outcome = auditUnconfirmed
			}
			h.audit(f)
			h.logf("intake: 飞书私有归档记录发送未确认: %s", errMessage(serr, h.secrets))
			if job.Kind == fsChatGrp {
				_ = h.cli.reply(dctx, job.Root, "feishu-"+job.MsgID+"-archive-ack", "导出未完成，详情已私聊。")
			}
			return
		}
	}
	// Original attachment bytes: only privately to the same open_id.
	for idx, a := range atts {
		if a.Missing != "" {
			sendPrivate("archive-"+convID+"-"+job.MsgID+"-att-"+itoa(idx)+"-missing",
				"附件「"+fsAttFailName(a.Name)+"」："+a.Missing)
			continue
		}
		if len(a.Data) > fsMediaMaxBytes {
			sendPrivate("archive-"+convID+"-"+job.MsgID+"-att-"+itoa(idx)+"-large",
				"附件「"+fsAttFailName(a.Name)+"」超过飞书单件发送上限，原件仍保存在归档中。")
			continue
		}
		key := "archive-" + convID + "-" + job.MsgID + "-att-" + a.Digest
		if serr := h.cli.sendMediaOpenID(dctx, job.User, key, a.Name, a.ContentType, a.Data); serr != nil {
			h.logf("intake: 飞书私有归档附件发送未确认: %s", errMessage(serr, h.secrets))
			sendPrivate(key+"-fail", "附件「"+fsAttFailName(a.Name)+"」发送未确认，请稍后再试。")
			if job.Kind == fsChatGrp {
				_ = h.cli.reply(dctx, job.Root, "feishu-"+job.MsgID+"-archive-ack", "导出未完成，详情已私聊。")
			}
			return
		}
	}
	if job.Kind == fsChatGrp {
		// Group receives only a content-free acknowledgement; never body,
		// original bytes or a directly downloadable link.
		if err := h.cli.reply(dctx, job.Root, "feishu-"+job.MsgID+"-archive-ack", "原始记录已通过飞书私聊发送，请查看私聊。"); err != nil {
			h.logf("intake: 飞书归档群内回执未确认: %s", errMessage(err, h.secrets))
		}
	}
}

// itoa avoids importing strconv solely for small bounded segment indexes.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
