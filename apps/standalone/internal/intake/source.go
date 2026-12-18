package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

type sourceDesk interface {
	IntakeSource(context.Context, string) (protocol.Source, error)
}

var sourceTools = []modeltools.Definition{
	{Name: "cv_files", Description: "查找本项目文件。filter 可选，按路径子串筛选。", Schema: json.RawMessage(`{"type":"object","properties":{"filter":{"type":"string"}},"additionalProperties":false}`)},
	{Name: "cv_search", Description: "按原文搜索本项目代码，返回路径、行号及匹配内容。", Schema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)},
	{Name: "cv_read", Description: "读取项目中的文本文件。path 是仓库相对路径，start 可选，从第几行开始。", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"start":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`)},
}

// Bind before handing the tools to the model. The first query of a turn
// syncs the project base once; later queries in the same turn reuse it,
// even if the CLI issues parallel searches.
func (e *Engine) source(project string) func(context.Context) (protocol.Source, error) {
	desk, ok := e.desk.(sourceDesk)
	if !ok {
		return nil
	}
	return func(ctx context.Context) (protocol.Source, error) {
		return desk.IntakeSource(ctx, project)
	}
}

func discussionTools(ctx context.Context, capture *proposal, open func(context.Context) (protocol.Source, error)) modeltools.Handler {
	h := modeltools.Handler{Definitions: []modeltools.Definition{draftTool, createTool}, Call: capture.call}
	return projectTools(ctx, h, open)
}
func projectTools(ctx context.Context, h modeltools.Handler, open func(context.Context) (protocol.Source, error)) modeltools.Handler {
	if open == nil {
		return h
	}
	next := h.Call
	snapshot := sync.OnceValues(func() (protocol.Source, error) { return open(ctx) })
	h.Definitions = append(h.Definitions, sourceTools...)
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		switch name {
		case "cv_files", "cv_search", "cv_read":
			var a struct {
				Filter, Query, Path string
				Start               int
			}
			dec := json.NewDecoder(bytes.NewReader(args))
			dec.DisallowUnknownFields()
			if dec.Decode(&a) != nil {
				return modeltools.Reply("", errors.New("项目查询参数无效"))
			}
			src, err := snapshot()
			if err != nil {
				return modeltools.Reply("", causef("读取项目", nil, err))
			}
			switch name {
			case "cv_files":
				return modeltools.Reply(src.Files(ctx, a.Filter))
			case "cv_search":
				return modeltools.Reply(src.Search(ctx, a.Query))
			default:
				return modeltools.Reply(src.Read(ctx, a.Path, a.Start))
			}
		default:
			return next(id, name, args)
		}
	}
	return h
}
