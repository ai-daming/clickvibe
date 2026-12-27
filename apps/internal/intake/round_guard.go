package intake

import (
	"bytes"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// roundGuard keeps a round from writing when required evidence is still
// missing (#949, #998). Two classes of gaps exist, and they block
// differently:
//
//  1. Required archive gaps from recovery/verification (missing historical
//     messages or unverified repository evidence that the round's writes
//     genuinely depend on). They block both draft and create.
//  2. Declared in-round read gaps: a read tool (cv_read, cv_search,
//     cv_files, cv_material) the model explicitly marked with the optional
//     operations argument ("draft", "create" or both) as required evidence
//     for the operation it is preparing. Such a gap blocks only the
//     operations it was declared for, and only while it stays unresolved.
//     Ordinary exploratory reads omit the marker; their failures are
//     recorded for honesty but never block.
//
// A declared gap resolves when the same target is later read successfully —
// an identical retry, or a provable same-fact verification (a successful
// cv_search that actually returned matched lines from the failed cv_read's
// path). Successes never clear a different, unresolved target, and a
// success that predates the failure does not resolve it. The guard never
// decides scope by text matching: relevance comes only from the model's
// explicit declaration, target identity comes only from structured tool
// arguments and tool result paths, and missing evidence pauses the write
// instead of being guessed around.
type roundGuard struct {
	mu       sync.Mutex
	seq      int
	required []string
	failures map[string]*gapRecord
	verified map[string]int
}

// readTarget is the structured target identity of one read tool call.
type readTarget struct {
	Path, Query, Filter, ID string
}

// gapRecord is one failed read of this round. ops holds the operations the
// model declared the read for; an empty set means an exploratory read that
// never blocks.
type gapRecord struct {
	seq    int
	tool   string
	note   string
	target readTarget
	ops    map[string]bool
}

func newRoundGuard(rec recoveredContext) *roundGuard {
	g := &roundGuard{failures: map[string]*gapRecord{}, verified: map[string]int{}}
	for _, b := range rec.Blocking {
		g.required = append(g.required, boundedNote(b))
	}
	return g
}

// splitDeclaredOps removes the optional operations marker from a read
// tool's arguments and returns the operations it declared. The stripped
// arguments are what the rest of the tool chain sees, so downstream strict
// decoders keep working unchanged; the marker must therefore only appear on
// the observed read tool definitions.
func splitDeclaredOps(args json.RawMessage) (json.RawMessage, []string) {
	if len(bytes.TrimSpace(args)) == 0 {
		return args, nil
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return args, nil
	}
	raw, ok := m["operations"]
	if !ok {
		return args, nil
	}
	var declared []string
	_ = json.Unmarshal(raw, &declared)
	var ops []string
	for _, o := range declared {
		if o == "draft" || o == "create" {
			ops = append(ops, o)
		}
	}
	delete(m, "operations")
	out, err := json.Marshal(m)
	if err != nil {
		return args, ops
	}
	return out, ops
}

// verifyKey maps one read tool plus its structured target to the key under
// which a successful result of the same target is recorded.
func verifyKey(tool string, t readTarget) string {
	switch tool {
	case "cv_read":
		return "path\x00" + t.Path
	case "cv_search":
		return "query\x00" + t.Query
	case "cv_files":
		return "filter\x00" + t.Filter
	default:
		return "material\x00" + t.ID
	}
}

// resolved reports whether a later same-target success resolved this gap.
// The declared target of a cv_search is the search itself, so only a
// successful identical retry resolves it; no substitute query or unrelated
// success is treated as proof.
func (f *gapRecord) resolved(verified map[string]int) bool {
	return verified[verifyKey(f.tool, f.target)] > f.seq
}

// searchPaths extracts the repository paths a successful cv_search actually
// returned matched lines from ("path:line:content" per line). These are
// same-fact verifications for cv_read targets: real matched content of that
// path reached the model.
func searchPaths(text string) []string {
	var paths []string
	for _, line := range strings.Split(text, "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimSpace(parts[1])); err != nil {
			continue
		}
		if p := parts[0]; p != "" {
			paths = append(paths, p)
		}
		if len(paths) >= 64 {
			break
		}
	}
	return paths
}

// blocking reports whether the named operation ("draft" or "create") must
// pause: required archive gaps block both operations; a declared read gap
// blocks only its operations while unresolved.
func (g *roundGuard) blocking(op string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.required) > 0 || g.unresolved(op) > 0
}

// unresolved counts declared gaps of op that no later same-target success
// has resolved. Caller holds g.mu.
func (g *roundGuard) unresolved(op string) int {
	n := 0
	for _, f := range g.failures {
		if f.ops[op] && !f.resolved(g.verified) {
			n++
		}
	}
	return n
}

// observeTools wraps the fully composed tool chain so every evidence,
// repository or material read result is observed, including failures
// returned to the model as tool errors. It must stay the outermost wrapper:
// it strips the operations declaration before dispatch.
func (g *roundGuard) observeTools(h modeltools.Handler, secrets []string) modeltools.Handler {
	if g == nil {
		return h
	}
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		stripped, ops := splitDeclaredOps(args)
		res := next(id, name, stripped)
		switch name {
		case "cv_read", "cv_search", "cv_files", "cv_material":
			key := name + "\x00" + string(stripped)
			g.mu.Lock()
			g.seq++
			seq := g.seq
			var t readTarget
			_ = json.Unmarshal(stripped, &t)
			if res.IsError {
				declared := map[string]bool{}
				for _, o := range ops {
					declared[o] = true
				}
				g.failures[key] = &gapRecord{
					seq:    seq,
					tool:   name,
					note:   g.describeFailure(name, stripped, toolResultText(res), secrets),
					target: t,
					ops:    declared,
				}
			} else {
				delete(g.failures, key)
				g.verified[verifyKey(name, t)] = seq
				if name == "cv_search" {
					// Matched lines from these paths are real content of the
					// same targets a failed cv_read declared.
					for _, p := range searchPaths(toolResultText(res)) {
						g.verified["path\x00"+p] = seq
					}
				}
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
	var a readTarget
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

// reply renders the honest, bounded system response for a paused
// operation: nothing was written or drafted, the unresolved gaps are
// visible, tolerated exploratory failures are reported as such, and the
// usable conversation stays available for the next round.
func (g *roundGuard) reply(op string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	header := "本轮未创建工单，也未提交新的草稿"
	tail := "请补齐缺口后再确认开工或重试。"
	if op == "draft" {
		header = "本轮未提交草稿"
		tail = "请补齐缺口后再要求预览或重试。"
	}
	seen := map[string]bool{}
	var gaps []string
	for _, b := range g.required {
		b = boundedNote(b)
		if b != "" && !seen[b] {
			seen[b] = true
			gaps = append(gaps, b)
		}
	}
	keys := make([]string, 0, len(g.failures))
	side := 0
	for k, f := range g.failures {
		switch {
		case f.ops[op]:
			if f.resolved(g.verified) {
				continue
			}
			keys = append(keys, k)
		case len(f.ops) > 0:
			// declared for another operation only
		default:
			side++ // undeclared exploratory failure, tolerated
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := g.failures[k].note
		if v != "" && !seen[v] {
			seen[v] = true
			gaps = append(gaps, v)
		}
	}
	if len(gaps) == 0 {
		return header + "。"
	}
	msg := header + "：以下依据未能核实或读取（" + strings.Join(gaps, "；") + "）。已确认且可用的内容仍保留在会话中，可继续讨论；" + tail
	if side > 0 {
		msg += "另有 " + strconv.Itoa(side) + " 处未声明的旁支读取失败，不影响本次提交。"
	}
	return msg
}
