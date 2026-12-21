package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var sourceTools = []modeltools.Definition{
	{Name: "cv_files", Description: "List files in this project. Optional filter matches path substrings.", Schema: json.RawMessage(`{"type":"object","properties":{"filter":{"type":"string"}},"additionalProperties":false}`)},
	{Name: "cv_search", Description: "Search project source code literally, returning file paths, line numbers, and matching lines.", Schema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)},
	{Name: "cv_read", Description: "Read a text file from the project. path is repository-relative; optional start sets the 1-based starting line.", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"start":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`)},
}

func discussionTools(ctx context.Context, capture *proposal, open func(context.Context) (protocol.Source, error)) modeltools.Handler {
	h := modeltools.Handler{Definitions: []modeltools.Definition{draftTool, createTool, readyTool}, Call: capture.call}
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
