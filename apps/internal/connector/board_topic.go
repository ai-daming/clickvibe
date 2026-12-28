package connector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const boardTopicMaxText = 65536

// boardTopicCreator is the optional desk capability the admin topic action
// delegates to. The Server implements it; Agents have no execution route to
// it and cannot set role human through the board request.
type boardTopicCreator interface {
	CreateBoardTopic(context.Context, protocol.BoardTopicRequest) (protocol.Post, error)
}

func validateBoardTopicRequest(req protocol.BoardTopicRequest) error {
	if strings.TrimSpace(req.Project) == "" {
		return failStatus(http.StatusBadRequest, "board", "请选择托管项目")
	}
	if strings.TrimSpace(req.Text) == "" || len(req.Text) > boardTopicMaxText {
		return failStatus(http.StatusBadRequest, "board", "留言正文不能为空或超过 65536 字节")
	}
	if req.TTLHours != nil {
		h := *req.TTLHours
		if math.IsNaN(h) || math.IsInf(h, 0) || h <= 0 || h > 48 || time.Duration(h*float64(time.Hour)) <= 0 {
			return failStatus(http.StatusBadRequest, "board", "有效期必须大于 0 且不超过 48 小时")
		}
	}
	return nil
}

// postTopic creates one human topic post for a hosted project and returns
// the Post directly. Omitted ttl_hours keeps the Server-side 24-hour default;
// the endpoint rides the same admin authentication and same-site JSON
// contract as the other console writes.
func (h *Handler) postTopic(w http.ResponseWriter, r *http.Request, _ string) {
	creator, ok := h.eng.desk.(boardTopicCreator)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "此部署不支持发起人类话题"})
		return
	}
	var req protocol.BoardTopicRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求参数无效"})
		return
	}
	if err := validateBoardTopicRequest(req); err != nil {
		writeErr(w, err)
		return
	}
	post, err := creator.CreateBoardTopic(r.Context(), req)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, post)
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未找到指定的托管项目"})
	case errors.Is(err, os.ErrInvalid):
		writeErr(w, failStatus(http.StatusBadRequest, "board", "%v", err))
	case errors.Is(err, os.ErrPermission):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "人类话题不支持重新置顶或续期"})
	default:
		writeErr(w, causef("board", nil, err))
	}
}
