package connector

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The read-archive observation endpoints (/api/board-reads and
// /api/board-reads/export) are strictly additive read-only views over the
// Server's optional BoardReadReader capability: they never record a read
// themselves, and a Desk without the capability reports the same explicit
// 501 the log-index endpoints use.

var (
	errBoardReadLimit  = errors.New("limit 需要非负整数")
	errBoardReadQuery  = errors.New("查询参数无效")
	errBoardReadFilter = errors.New("无效的阅读记录过滤条件")
)

const boardReadsUnavailable = "此部署不支持阅读记录查询"

// boardReadFilter parses one /api/board-reads* request's query parameters
// into a protocol.BoardReadFilter. The raw query must parse: the net/http
// query accessor silently drops pairs with malformed escapes, so an
// unreadable query is a client error here, never a quietly narrowed
// filter. An absent or empty parameter filters nothing; a non-numeric or
// negative limit is a client error whose diagnostic names the parameter
// without echoing the raw input. The opaque before cursor is validated by
// the Desk, never here.
func boardReadFilter(rawQuery string) (protocol.BoardReadFilter, error) {
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return protocol.BoardReadFilter{}, errBoardReadQuery
	}
	f := protocol.BoardReadFilter{
		Post:    vals.Get("post"),
		Project: vals.Get("project"),
		Issue:   vals.Get("issue"),
		Role:    vals.Get("role"),
		Agent:   vals.Get("agent"),
		Before:  vals.Get("before"),
	}
	if raw := vals.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return f, errBoardReadLimit
		}
		f.Limit = n
	}
	return f, nil
}

// writeBoardReadErr keeps the two board-read endpoints' error contract:
// a rejected filter (the shared protocol sentinel) is a redacted client
// 400, every other desk/archive failure stays a redacted 500.
func writeBoardReadErr(w http.ResponseWriter, err error) {
	if errors.Is(err, protocol.ErrBoardReadFilter) {
		writeErr(w, failStatus(http.StatusBadRequest, "board", errBoardReadFilter.Error()))
		return
	}
	writeErr(w, causef("desk", nil, err))
}

// boardReads serves the filter selection as JSON, newest first. No
// capability, a rejected filter or an underlying archive failure is an
// explicit bounded error, never a silent empty list.
func (h *Handler) boardReads(w http.ResponseWriter, r *http.Request, _ string) {
	f, err := boardReadFilter(r.URL.RawQuery)
	if err != nil {
		writeErr(w, failStatus(http.StatusBadRequest, "board", "%v", err))
		return
	}
	reader, ok := h.eng.desk.(protocol.BoardReadReader)
	if !ok {
		writeErr(w, failStatus(http.StatusNotImplemented, "board", boardReadsUnavailable))
		return
	}
	reads, err := reader.BoardReads(r.Context(), f)
	if err != nil {
		writeBoardReadErr(w, err)
		return
	}
	if reads == nil {
		reads = []protocol.BoardRead{}
	}
	writeJSON(w, 200, map[string]any{"reads": reads})
}

// boardReadsExport streams the filter selection as NDJSON. The whole
// selection is read from the Desk before any response header is
// committed: an archive failure still produces a redacted JSON error,
// never a truncated download that looks complete.
func (h *Handler) boardReadsExport(w http.ResponseWriter, r *http.Request, _ string) {
	f, err := boardReadFilter(r.URL.RawQuery)
	if err != nil {
		writeErr(w, failStatus(http.StatusBadRequest, "board", "%v", err))
		return
	}
	reader, ok := h.eng.desk.(protocol.BoardReadReader)
	if !ok {
		writeErr(w, failStatus(http.StatusNotImplemented, "board", boardReadsUnavailable))
		return
	}
	reads, err := reader.BoardReads(r.Context(), f)
	if err != nil {
		writeBoardReadErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="clickvibe-board-reads.ndjson"`)
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range reads {
		_ = enc.Encode(&reads[i])
	}
}
