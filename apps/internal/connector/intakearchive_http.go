package connector

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Owner-authorized read-back of a conversation's permanent private archive.
// These endpoints never widen visibility: the caller's authenticated Web
// identity must equal the original conversation owner; project or Issue
// permissions are never a substitute, and no search/export across
// conversations exists.

func (e *Engine) ownerArchiveScope(id, user string) (protocol.IntakeScope, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.flushArchivesLocked()
	if c := e.st.st.Convs[id]; c != nil {
		if !archiveScopeable(c) || c.User != user {
			return protocol.IntakeScope{}, false
		}
		return c.archiveScope(), true
	}
	if t, ok := e.st.st.ArchiveTombstones[id]; ok &&
		t.Scope.Channel == protocol.IntakeChannelWeb && t.Scope.User == user {
		return t.Scope, true
	}
	return protocol.IntakeScope{}, false
}

func (h *Handler) archiveRecords(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	scope, ok := h.eng.ownerArchiveScope(id, user)
	if !ok {
		writeErr(w, failStatus(403, "archive", "会话不存在或当前用户无权查看原始记录"))
		return
	}
	q := r.URL.Query()
	kind := q.Get("kind")
	if kind != "" && kind != protocol.IntakeKindMessage && kind != protocol.IntakeKindDraft &&
		kind != protocol.IntakeKindCall && kind != protocol.IntakeKindDecision &&
		kind != protocol.IntakeKindAttachment {
		writeErr(w, failStatus(400, "archive", "无效的归档记录类型"))
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeErr(w, failStatus(400, "archive", "无效的分页上限"))
			return
		}
		limit = n
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	records, err := h.eng.archiveRecords(ctx, scope, kind, q.Get("key"), limit, q.Get("after"))
	if err != nil {
		writeErr(w, classifyArchiveErr(err))
		return
	}
	if records == nil {
		records = []protocol.IntakeRecord{}
	}
	out := map[string]any{"records": records}
	if limit > 0 && len(records) == limit && len(records) > 0 {
		out["next"] = records[len(records)-1].Key
	}
	writeJSON(w, 200, out)
}

func (h *Handler) archiveAttachment(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	scope, ok := h.eng.ownerArchiveScope(id, user)
	if !ok {
		writeErr(w, failStatus(403, "archive", "会话不存在或当前用户无权取回归档附件"))
		return
	}
	ref := r.PathValue("ref")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	records, err := h.eng.archiveRecords(ctx, scope, protocol.IntakeKindAttachment, "", 0, "")
	if err != nil {
		writeErr(w, classifyArchiveErr(err))
		return
	}
	digest := ""
	var meta *protocol.IntakeAttachment
	if protocol.ValidIntakeDigest(ref) {
		digest = ref
	} else {
		for _, rec := range records {
			if rec.Key == ref {
				if rec.Attachment == nil {
					if rec.Missing != "" {
						writeErr(w, failStatus(404, "archive", "归档附件缺失，原始字节已不存在"))
						return
					}
					continue
				}
				digest = rec.Attachment.Digest
				break
			}
		}
	}
	if digest == "" {
		writeErr(w, failStatus(404, "archive", "当前会话没有此归档附件"))
		return
	}
	for i := range records {
		if records[i].Attachment != nil && records[i].Attachment.Digest == digest {
			meta = records[i].Attachment
			break
		}
	}
	data, err := h.eng.archiveAttachmentBytes(ctx, scope, digest)
	if err != nil {
		writeErr(w, classifyArchiveErr(err))
		return
	}
	name := "attachment"
	ctype := archiveContentType("", data)
	if meta != nil {
		if meta.Name != "" {
			name = meta.Name
		}
		if meta.ContentType != "" {
			ctype = meta.ContentType
		}
	}
	serveArchiveBytes(w, r, name, ctype, data)
}

func classifyArchiveErr(err error) error {
	if _, ok := err.(*phaseErr); ok {
		return err
	}
	if errors.Is(err, protocol.ErrIntakeForbidden) || errors.Is(err, protocol.ErrIntakeScope) {
		return failStatus(403, "archive", "当前会话无权读取该私有归档")
	}
	if errors.Is(err, protocol.ErrIntakeAttachmentMissing) {
		return failStatus(404, "archive", "归档附件缺失，原始字节已不存在")
	}
	if errors.Is(err, protocol.ErrIntakeRecord) {
		return failStatus(500, "archive", "私有归档记录损坏")
	}
	return failStatus(502, "archive", "私有归档暂时无法读取")
}

func serveArchiveBytes(w http.ResponseWriter, r *http.Request, name, ctype string, b []byte) {
	mode, kind := "attachment", "application/octet-stream"
	html := false
	if r.URL.Query().Get("download") != "1" {
		if previewImage(ctype) {
			mode, kind = "inline", ctype
		} else if previewInline(ctype) {
			mode, kind = "inline", ctype
			html = strings.HasPrefix(strings.ToLower(ctype), "text/html")
		}
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(mode, map[string]string{"filename": name}))
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if html {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; sandbox allow-scripts")
	} else {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	_, _ = w.Write(b)
}
