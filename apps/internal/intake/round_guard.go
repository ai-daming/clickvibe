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
// A declared gap resolves when the same normalized target is later read
// successfully — an identical retry, or a provable same-fact verification
// (a cv_search the model itself declared for the same operation, whose
// matched "path:line:content" lines actually reach the failed cv_read's
// requested location: same path and a line at or after the read's start).
// Sharing a path or a late line is not proof: a search nobody declared as
// creation or draft evidence says nothing about the fact the declared read
// sought, so only a search declared for an operation the gap was declared
// for counts, and the model stays accountable for its semantic relevance. Successes never clear a different, unresolved
// target, and a success that predates the failure does not resolve it.
// Repeated failed declarations of one target accumulate their operations:
// a later retry without the marker, with a malformed marker, or with a
// different operation never erases an earlier declaration. The guard never
// decides scope by text matching: relevance comes only from the model's
// explicit declaration, target identity comes only from structured tool
// arguments and tool result paths, and missing evidence pauses the write
// instead of being guessed around.
//
// A success that predates a failure is deliberately never accepted as
// proof, even for the identical target: the tool result carries no snapshot
// or file identity (no hash, mtime or revision), and the project source may
// be re-opened between observations, so prior coverage cannot be proven to
// describe the same bytes the later failure saw. Only a success observed
// after the failure resolves it.
type roundGuard struct {
	mu            sync.Mutex
	seq           int
	required      []string
	failures      map[string]*gapRecord
	verified      map[string]int
	verifiedLines map[string]map[int]*lineProof
}

// readTarget is the structured target identity of one read tool call. For
// cv_read it includes the normalized start line: reads of the same path
// from different starts are different targets, because a success at one
// start proves nothing about the lines another start was asking for.
type readTarget struct {
	Path, Query, Filter, ID string
	Start                   int
}

// maxReplyGaps bounds the total user-visible gap diagnostic: at most this
// many distinct gaps are named individually, the rest are counted.
const maxReplyGaps = 8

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
	g := &roundGuard{failures: map[string]*gapRecord{}, verified: map[string]int{}, verifiedLines: map[string]map[int]*lineProof{}}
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

// readStart normalizes a cv_read target's start: an absent or zero start
// reads the whole file, which is exactly the range from line 1, so both
// forms are one target. Negative starts are rejected by the reader.
func normalizedReadStart(start int) int {
	if start < 1 {
		return 1
	}
	return start
}

// targetKey maps one read tool plus its structured, normalized target to
// the canonical key under which its failures and successes are recorded.
func targetKey(tool string, t readTarget) string {
	switch tool {
	case "cv_read":
		return "path\x00" + t.Path + "\x00" + strconv.Itoa(normalizedReadStart(t.Start))
	case "cv_search":
		return "query\x00" + t.Query
	case "cv_files":
		return "filter\x00" + t.Filter
	default:
		return "material\x00" + t.ID
	}
}

// resolved reports whether a later same-target success resolved this gap.
// The declared target of a cv_search, cv_files or cv_material is the read
// itself, so only a successful identical retry resolves it; no substitute
// query, filter or unrelated success is treated as proof. A cv_read gap is
// additionally resolved by declared same-fact proof that reaches the
// particular requested location: a cv_search declared for one of this
// gap's operations whose output contains matched lines of the same path at
// or after the read's normalized start. A match before the start is a
// false positive — the failed read asked for different lines — and an
// undeclared or differently-declared search merely shares the path, so it
// proves nothing about this gap.
func (f *gapRecord) resolved(g *roundGuard) bool {
	if g.verified[targetKey(f.tool, f.target)] > f.seq {
		return true
	}
	if f.tool != "cv_read" {
		return false
	}
	start := normalizedReadStart(f.target.Start)
	for line, p := range g.verifiedLines[f.target.Path] {
		if line >= start && p.seq > f.seq && sharesOps(p.ops, f.ops) {
			return true
		}
	}
	return false
}

// sharesOps reports whether the two declared-operation sets overlap. An
// empty set (an undeclared read) overlaps nothing.
func sharesOps(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// lineProof records one matched search line the model actually saw: when
// it was observed and which operations the search was declared for. Only
// proof declared for a gap's operation can resolve that gap.
type lineProof struct {
	seq int
	ops map[string]bool
}

// searchLines extracts the path and line number of each matched line a
// successful cv_search actually returned ("path:line:content" per line).
// These are same-fact verifications for cv_read targets: real content of
// that path at that line reached the model. The result is bounded.
func searchLines(text string) []struct {
	path string
	line int
} {
	type hit = struct {
		path string
		line int
	}
	var hits []hit
	for _, line := range strings.Split(text, "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || n < 1 {
			continue
		}
		if p := parts[0]; p != "" {
			hits = append(hits, hit{p, n})
		}
		if len(hits) >= 64 {
			break
		}
	}
	return hits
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
		if f.ops[op] && !f.resolved(g) {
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
			g.mu.Lock()
			g.seq++
			seq := g.seq
			var t readTarget
			_ = json.Unmarshal(stripped, &t)
			key := targetKey(name, t)
			if res.IsError {
				if prev, ok := g.failures[key]; ok {
					// Failed retries of the same target accumulate their
					// declarations: a later attempt without the marker, with a
					// malformed marker or with a different operation must not
					// silently clear an existing unresolved gap.
					for _, o := range ops {
						prev.ops[o] = true
					}
					prev.seq = seq
					prev.note = g.describeFailure(name, stripped, toolResultText(res), secrets)
				} else {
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
				}
			} else {
				delete(g.failures, key)
				g.verified[key] = seq
				if name == "cv_search" {
					// Matched path:line pairs are real content the model saw; a
					// search declared for a gap's operation is same-fact proof for
					// that gap's read — the model asserts semantic relevance by the
					// declaration, the guard verifies target, location and overlap.
					declared := map[string]bool{}
					for _, o := range ops {
						declared[o] = true
					}
					for _, h := range searchLines(toolResultText(res)) {
						if g.verifiedLines[h.path] == nil {
							g.verifiedLines[h.path] = map[int]*lineProof{}
						}
						g.verifiedLines[h.path][h.line] = &lineProof{seq: seq, ops: declared}
						// Resolve eagerly, per operation: the proven declared
						// operations leave the gap, so a later failed read of the
						// same target — exploratory or declared — cannot refresh the
						// satisfied record's failure sequence and silently
						// invalidate the proof. Operations the search did not
						// declare stay blocked.
						for k, f := range g.failures {
							if f.tool != "cv_read" || f.target.Path != h.path ||
								normalizedReadStart(f.target.Start) > h.line {
								continue
							}
							for _, o := range ops {
								delete(f.ops, o)
							}
							if len(f.ops) == 0 {
								delete(g.failures, k)
							}
						}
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
			if f.resolved(g) {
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
	// Bound the total user-visible diagnostic: name at most maxReplyGaps
	// distinct gaps, count the rest. Each note keeps its own bounded cause.
	omitted := 0
	if len(gaps) > maxReplyGaps {
		omitted = len(gaps) - maxReplyGaps
		gaps = gaps[:maxReplyGaps]
	}
	msg := header + "：以下依据未能核实或读取（" + strings.Join(gaps, "；") + "）。已确认且可用的内容仍保留在会话中，可继续讨论；" + tail
	if omitted > 0 {
		msg += "另有 " + strconv.Itoa(omitted) + " 项缺口未逐条列出。"
	}
	if side > 0 {
		msg += "另有 " + strconv.Itoa(side) + " 处未声明的旁支读取失败，不影响本次提交。"
	}
	return msg
}
