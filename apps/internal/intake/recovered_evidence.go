package intake

// Archived repository/tool evidence recovery and current-snapshot
// verification (#949). Only real archived tool calls (IntakeKindCall) are
// evidence; archived assistant assertions remain conversation claims.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// recoverMaxAttachmentPages bounds metadata reads for archived
	// attachments referenced by recovered messages.
	recoverMaxAttachmentPages = 2
	// recoverEvidenceRunes bounds each archived tool result rendered into
	// the prompt. There is no per-count evidence cap: every distinct
	// archived repository read stays represented so a correction's
	// context is never dropped (#998, #995).
	recoverEvidenceRunes = 1200
)

// evidenceItem is one archived repository tool invocation recovered from a
// previous round's call evidence, with its provenance and the result of
// checking the archived result against the current project snapshot.
// Status is "verified" (current snapshot identical), "changed" (current
// snapshot differs: the archived result is an older version and the
// current result is authoritative) or "unverified" (current snapshot could
// not establish the fact, so it must not be treated as verified evidence).
type evidenceItem struct {
	Tool, Path, Query, Filter, Input string
	CallKey                          string
	CallSeq                          int64
	CallTime                         string
	CallKind, CallModel, CallCLI     string
	Archived, Current                string
	ArchivedDigest, CurrentDigest    string
	Status, Reason                   string
}

// recoverRepositoryEvidence reads archived call records (built-in evidence
// of prior actual model tool calls), keeps every distinct repository result
// (no literal keyword filter, no count cap — the user's words and a code
// identifier never have to overlap, #995) and verifies each against the
// current project snapshot through the existing source access.
func recoverRepositoryEvidence(ctx context.Context, reader archiveReader, open func(context.Context) (protocol.Source, error), q dialog.Request, hist []message, operationRound bool) ([]evidenceItem, []string, []string) {
	var notes, blocking []string
	// On an operation round (Start / confirm) the verified provenance of
	// prior code reads is genuinely required history: a read failure or a
	// paging-budget exhaustion there blocks the write. On any other round
	// the same facts are only incidental reconstruction and stay in the
	// non-blocking notes. Wording stays operation-neutral: the gate, not
	// the note, attributes the pause to draft or create.
	// Full scan of this conversation's archived call records, bounded only
	// by the paging budget; exhausting it is reported as a gap instead of
	// silently dropping evidence.
	budget := bootstrapMaxPages
	seen := map[string]bool{}
	var callRecs []protocol.IntakeRecord
	add := func(rec protocol.IntakeRecord) {
		if rec.Call == nil || rec.Key == "" || seen[rec.Key] {
			return
		}
		seen[rec.Key] = true
		callRecs = append(callRecs, rec)
	}
	after := ""
	capped := false
	var err error
	for {
		if !takePage(&budget) {
			capped = true
			break
		}
		var batch []protocol.IntakeRecord
		batch, err = reader.ArchiveRecords(ctx, protocol.IntakeKindCall, 0, recoverPageSize, after)
		if err != nil {
			notes = append(notes, boundedNote("历史调用留证回读失败："+failureReason(err)+"；已保留可用内容，未核实的代码结论按未知处理。"))
			if operationRound {
				blocking = append(blocking, boundedNote("归档证据回查失败："+failureReason(err)))
			}
			break
		}
		for _, rec := range batch {
			add(rec)
		}
		if len(batch) < recoverPageSize {
			break
		}
		next := batch[len(batch)-1].Key
		if next == "" || next == after {
			break
		}
		after = next
	}
	if capped {
		notes = append(notes, boundedNote("历史调用留证超过分页上限，部分调用未回查；未展开的调用不作为已核实依据。"))
		if operationRound {
			blocking = append(blocking, boundedNote("归档证据回查不完整：分页达到上限"))
		}
	}
	if len(callRecs) == 0 {
		return nil, notes, blocking
	}

	type keyed struct {
		item evidenceItem
		seq  int64
	}
	latest := map[string]keyed{}
	for _, rec := range callRecs {
		if rec.Call == nil || rec.Key == "" {
			continue
		}
		for _, tool := range rec.Call.Tools {
			item, ok := evidenceFromTool(rec, tool)
			if !ok {
				continue
			}
			k := item.Tool + "\x00" + item.Path + "\x00" + item.Query + "\x00" + item.Filter
			if old, exists := latest[k]; !exists || rec.Seq >= old.seq {
				latest[k] = keyed{item: item, seq: rec.Seq}
			}
		}
	}
	if len(latest) == 0 {
		return nil, notes, blocking
	}
	items := make([]evidenceItem, 0, len(latest))
	for _, e := range latest {
		items = append(items, e.item)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].CallSeq < items[j].CallSeq })

	// Verify every selected archived result against the current project
	// snapshot, using the same source access the round's read tools use.
	var src protocol.Source
	var srcErr error = errors.New("project snapshot unavailable")
	if open != nil {
		src, srcErr = open(ctx)
	}
	for i := range items {
		it := &items[i]
		if src == nil {
			it.Status = "unverified"
			it.Reason = "当前项目快照不可用"
			if srcErr != nil && failureReason(srcErr) != "读取失败（原因未明）" {
				it.Reason += "（" + failureReason(srcErr) + "）"
			}
			note := boundedNote("核实归档证据失败：" + evidenceLabel(*it) + "（" + it.Reason + "）")
			notes = append(notes, note)
			if operationRound {
				blocking = append(blocking, note)
			}
			continue
		}
		var current string
		var err error
		switch it.Tool {
		case "cv_read":
			current, err = src.Read(ctx, it.Path, readStart(it.Input))
		case "cv_search":
			current, err = src.Search(ctx, it.Query)
		case "cv_files":
			current, err = src.Files(ctx, it.Filter)
		}
		if err != nil {
			it.Status = "unverified"
			it.Reason = failureReason(err)
			note := boundedNote("核实归档证据失败：" + evidenceLabel(*it) + "（" + it.Reason + "）")
			notes = append(notes, note)
			if operationRound {
				blocking = append(blocking, note)
			}
			continue
		}
		it.Current = current
		it.CurrentDigest = digestText(current)
		if strings.TrimRight(it.Archived, "\n") == strings.TrimRight(current, "\n") {
			it.Status = "verified"
		} else {
			it.Status = "changed"
		}
	}
	return items, notes, blocking
}

func evidenceLabel(it evidenceItem) string {
	switch it.Tool {
	case "cv_read":
		return "读取文件 " + it.Path
	case "cv_search":
		return "搜索代码 " + it.Query
	case "cv_files":
		return "列出项目文件 " + it.Filter
	default:
		return it.Tool
	}
}

func evidenceFromTool(rec protocol.IntakeRecord, tool protocol.IntakeToolCall) (evidenceItem, bool) {
	switch tool.Name {
	case "cv_read", "cv_search", "cv_files":
	default:
		return evidenceItem{}, false
	}
	text, isErr, ok := decodeToolOutput(tool.Output)
	if !ok || isErr {
		return evidenceItem{}, false
	}
	it := evidenceItem{
		Tool: tool.Name, Input: clipRunes(tool.Input, 300),
		CallKey: rec.Key, CallSeq: rec.Seq, CallTime: rec.Time,
		CallKind: rec.Call.Kind, CallModel: rec.Call.Model, CallCLI: rec.Call.CLI,
		Archived: text, ArchivedDigest: digestText(text),
	}
	var args struct {
		Path, Query, Filter string
		Start               int
	}
	if json.Unmarshal([]byte(tool.Input), &args) == nil {
		it.Path, it.Query, it.Filter = args.Path, args.Query, args.Filter
	} else if tool.Name == "cv_read" {
		it.Path = strings.TrimSpace(tool.Input)
	}
	if it.Tool == "cv_read" && it.Path == "" || it.Tool == "cv_search" && it.Query == "" {
		return evidenceItem{}, false
	}
	return it, true
}

func readStart(input string) int {
	var args struct{ Start int }
	_ = json.Unmarshal([]byte(input), &args)
	return args.Start
}

func decodeToolOutput(raw string) (text string, isErr bool, ok bool) {
	var res struct {
		Content []map[string]string `json:"content"`
		IsError bool                `json:"isError"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err == nil {
		var b strings.Builder
		for _, c := range res.Content {
			if c["type"] == "text" {
				b.WriteString(c["text"])
			}
		}
		return b.String(), res.IsError, true
	}
	// Older/simpler archives may store plain text; keep it as the actual
	// recorded result rather than pretending it is JSON.
	if strings.TrimSpace(raw) == "" {
		return "", false, false
	}
	return raw, false, true
}

func digestText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}
