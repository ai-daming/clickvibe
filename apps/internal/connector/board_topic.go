package connector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boardTopicCreator is the optional desk capability the admin topic action
// delegates to. The Server implements it; Agents have no execution route to
// it and cannot set role human through the board request.
type boardTopicCreator interface {
	CreateBoardTopic(context.Context, protocol.BoardTopicRequest) (protocol.Post, error)
}

// postTopic creates one human topic post for a hosted project and returns
// the Post directly. Omitted ttl_hours keeps the Server-side 24-hour default.
// Project, text and TTL validation live only in the Server; the connector
// enforces the strict JSON transport contract and maps the Server's errors.
func (h *Handler) postTopic(w http.ResponseWriter, r *http.Request, _ string) {
	creator, ok := h.eng.desk.(boardTopicCreator)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "此部署不支持发起人类话题"})
		return
	}
	// Keep the wire field raw so an explicit null is distinguished from an
	// omitted ttl_hours; only omission selects the Server-side 24-hour default.
	var wire struct {
		Project  string          `json:"project"`
		Text     string          `json:"text"`
		TTLHours json.RawMessage `json:"ttl_hours"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil || dec.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求参数无效"})
		return
	}
	req := protocol.BoardTopicRequest{Project: wire.Project, Text: wire.Text}
	if ttl := bytes.TrimSpace(wire.TTLHours); len(ttl) != 0 {
		if bytes.Equal(ttl, []byte("null")) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求参数无效"})
			return
		}
		var hours float64
		if err := json.Unmarshal(ttl, &hours); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求参数无效"})
			return
		}
		req.TTLHours = &hours
	}
	post, err := creator.CreateBoardTopic(r.Context(), req)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, post)
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到指定的托管项目"})
	case errors.Is(err, os.ErrInvalid):
		writeErr(w, failStatus(http.StatusBadRequest, "board", "请求参数无效：%v", err))
	case errors.Is(err, os.ErrPermission):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "人类话题不支持重新置顶或续期"})
	default:
		writeErr(w, causef("board", nil, err))
	}
}
