package intake

import (
	"encoding/json"
	"sort"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// roundGuard tracks evidence gaps that keep a round from writing when the
// confirmed scope cannot be established from usable, verified inputs
// (#949). Two sources feed it:
//   - blocking gaps from archive recovery/verification (missing historical
//     messages or unverified repository evidence);
//   - failed evidence/material/repository tool reads attempted in this
//     round, keyed by the tool call so a later successful retry of the same
//     read resolves its gap.
//
// It never decides scope by text matching or a classifier: a failed read
// is an operation fact, and the guard only blocks submission (draft or
// create) while a gap remains. Discussion and usable recovered content
// stay available to the caller.
type roundGuard struct {
	mu       sync.Mutex
	blocked  []string
	failures map[string]string
}

func newRoundGuard(rec recoveredContext) *roundGuard {
	g := &roundGuard{failures: map[string]string{}}
	for _, b := range rec.Blocking {
		g.blocked = append(g.blocked, boundedNote(b))
	}
	return g
}

func (g *roundGuard) blocking() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.blocked) > 0 || len(g.failures) > 0
}

// observeTools wraps the fully composed tool chain so every evidence,
// repository or material read result is observed, including failures
// returned to the model as tool errors.
func (g *roundGuard) observeTools(h modeltools.Handler, secrets []string) modeltools.Handler {
	if g == nil {
		return h
	}
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		res := next(id, name, args)
		switch name {
		case "cv_read", "cv_search", "cv_files", "cv_material":
			key := name + "\x00" + string(args)
			g.mu.Lock()
			if res.IsError {
				g.failures[key] = g.describeFailure(name, args, toolResultText(res), secrets)
			} else {
				delete(g.failures, key)
			}
			g.mu.Unlock()
		}
		return res
	}
	return h
}

// toolResultText joins the text blocks of one tool result for diagnosis.
func toolResultText(res modeltools.Result) string {
	var b strings.Builder
	for _, c := range res.Content {
		if c["type"] == "text" {
			b.WriteString(c["text"])
		}
	}
	return b.String()
}

func (g *roundGuard) describeFailure(name string, args json.RawMessage, cause string, secrets []string) string {
	var a struct {
		Path, Query, Filter, ID string
	}
	_ = json.Unmarshal(args, &a)
	phase := "读取证据失败"
	target := ""
	switch name {
	case "cv_material":
		phase = "读取材料失败"
		target = a.ID
	case "cv_read":
		phase = "读取项目文件失败"
		target = a.Path
	case "cv_search":
		phase = "搜索项目代码失败"
		target = a.Query
	case "cv_files":
		phase = "列出项目文件失败"
		target = a.Filter
	}
	cause = strings.TrimSpace(redact(cause, secrets))
	if cause == "" {
		cause = "读取失败（原因未明）"
	}
	if target != "" {
		return boundedNote(phase + "：" + redact(target, secrets) + "（" + cause + "）")
	}
	return boundedNote(phase + "（" + cause + "）")
}

// reply renders the honest, bounded system response for a blocked
// submission: no draft or issue was written, the gap is visible, and the
// usable conversation stays available for the next round.
func (g *roundGuard) reply() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	seen := map[string]bool{}
	var gaps []string
	for _, b := range g.blocked {
		b = boundedNote(b)
		if b != "" && !seen[b] {
			seen[b] = true
			gaps = append(gaps, b)
		}
	}
	keys := make([]string, 0, len(g.failures))
	for k := range g.failures {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := g.failures[k]
		if v != "" && !seen[v] {
			seen[v] = true
			gaps = append(gaps, v)
		}
	}
	if len(gaps) == 0 {
		return "本轮未创建工单，也未提交新的草稿。"
	}
	return "本轮未创建工单，也未提交新的草稿：以下依据未能核实或读取（" + strings.Join(gaps, "；") + "）。已确认且可用的内容仍保留在会话中，可继续讨论；请补齐缺口后再确认开工或重试。"
}
