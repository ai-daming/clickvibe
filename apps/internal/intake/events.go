package intake

import (
	"encoding/json"
	"strings"
	"sync/atomic"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// eventTools emits one sanitized action event per real tool call. Phase is a
// fixed display label; the summary carries only the repo-relative path,
// query or attachment ID the model passed, redacted against service secrets
// and clipped at the source. Tool arguments never contain credentials, host
// paths or attachment contents, and the result frames never echo them.
func eventTools(h modeltools.Handler, emit func(dialog.Event), secrets []string) modeltools.Handler {
	if emit == nil {
		return h
	}
	next := h.Call
	var seq atomic.Int64
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		if phase, summary := actionDigest(name, args, secrets); phase != "" {
			emit(dialog.Event{Seq: int(seq.Add(1)), Phase: phase, Summary: summary})
		}
		return next(id, name, args)
	}
	return h
}

// actionDigest maps a tool call to its fixed safe phase and summary. Calls
// without a user-visible action (authorization intent checks) emit nothing.
func actionDigest(name string, args json.RawMessage, secrets []string) (string, string) {
	var a struct{ Filter, Query, Path, ID, Name, Title string }
	_ = json.Unmarshal(args, &a) // best effort; a malformed call still runs
	switch name {
	case "cv_files":
		return dialog.PhaseListFiles, clipDigest("列出项目文件", a.Filter, secrets)
	case "cv_search":
		return dialog.PhaseSearch, clipDigest("搜索代码", a.Query, secrets)
	case "cv_read":
		return dialog.PhaseReadFile, clipDigest("读取文件", a.Path, secrets)
	case "cv_material":
		return dialog.PhaseViewAttach, clipDigest("查看附件", a.ID, secrets)
	case "cv_attach":
		return dialog.PhaseCollect, clipDigest("整理附件", a.Name, secrets)
	case "cv_draft":
		return dialog.PhaseDraft, clipDigest("整理草稿", a.Title, secrets)
	case "cv_create_issue":
		return dialog.PhaseCreateIssue, clipDigest("提交建单", a.Title, secrets)
	default:
		return "", ""
	}
}

func clipDigest(prefix, detail string, secrets []string) string {
	detail = redact(strings.TrimSpace(detail), secrets)
	if detail == "" {
		return prefix
	}
	return dialog.ClipRunes(prefix+"："+detail, dialog.MaxEventSummaryRunes)
}
