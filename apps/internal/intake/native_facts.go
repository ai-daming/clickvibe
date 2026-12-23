package intake

// Parsing of archived native-session bytes for the obtainable session id,
// model label and usage accounting. Unknown fields stay unknown (zero);
// duplicate streamed assistant lines are counted once by their message id.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
	"github.com/klauspost/compress/zstd"
)

// scanJSONLines reads newline-delimited JSON with a bounded per-line buffer;
// oversized lines are skipped rather than unboundedly buffered.
func scanJSONLines(r io.Reader, fn func(line []byte)) {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	oversized := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && !oversized {
			if len(buf)+len(chunk) > nativeMaxLine {
				buf = nil
				oversized = true
			} else {
				buf = append(buf, chunk...)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if !oversized && len(buf) > 0 {
			line := bytes.TrimSpace(buf)
			if len(line) > 0 {
				fn(line)
			}
		}
		buf = buf[:0]
		oversized = false
		if err != nil {
			return
		}
	}
}

func scanNativeFile(f *archivedNative, fn func(line []byte)) {
	file, err := os.Open(f.LocalPath)
	if err != nil {
		return
	}
	defer file.Close()
	var r io.Reader = file
	var zr *zstd.Decoder
	if f.Encoding == "zstd" {
		zr, err = zstd.NewReader(file)
		if err != nil {
			return
		}
		defer zr.Close()
		r = zr
	}
	scanJSONLines(r, fn)
}

func decodeJSONObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) > 0 && json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func jsonInt(raw json.RawMessage) (int64, bool) {
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&n) != nil {
		return 0, false
	}
	if v, err := n.Int64(); err == nil {
		return v, true
	}
	f, err := n.Float64()
	if err != nil || f < 0 {
		return 0, false
	}
	return int64(f), true
}

func usageCounters(raw json.RawMessage) (in, out int64, ok bool) {
	m, valid := decodeJSONObject(raw)
	if !valid {
		return 0, 0, false
	}
	for _, k := range []string{"input_tokens", "prompt_tokens", "input"} {
		if v, found := jsonInt(m[k]); found {
			in, ok = v, true
			break
		}
	}
	outOK := false
	for _, k := range []string{"output_tokens", "completion_tokens", "output"} {
		if v, found := jsonInt(m[k]); found {
			out, outOK = v, true
			break
		}
	}
	return in, out, ok || outOK
}

// usageItems projects one provider usage record onto the typed #645 fact
// fields without losing provider semantics: a token item the provider did
// not report stays nil, a reported zero stays a non-nil zero, and cache
// read/write stay separate items alongside input (they are never folded
// into it here — that is an aggregation-time decision). Raw keeps the
// original JSON object verbatim for every other reported item.
type usageItems struct {
	Raw        json.RawMessage
	In, Out    *int64
	CacheRead  *int64
	CacheWrite *int64
}

func usageItemsFrom(raw json.RawMessage) usageItems {
	var items usageItems
	if len(bytes.TrimSpace(raw)) == 0 {
		return items
	}
	m, valid := decodeJSONObject(raw)
	if !valid {
		return items
	}
	items.Raw = append(json.RawMessage(nil), raw...)
	if len(m) == 0 {
		// An empty usage object reports nothing verifiable: it is a missing
		// report, never a zero (#645).
		items.Raw = nil
		return items
	}
	pick := func(keys ...string) *int64 {
		for _, k := range keys {
			if v, found := jsonInt(m[k]); found {
				return &v
			}
		}
		return nil
	}
	items.In = pick("input_tokens", "prompt_tokens", "input")
	items.Out = pick("output_tokens", "completion_tokens", "output")
	items.CacheRead = pick("cache_read_input_tokens", "cache_read_tokens", "cached_tokens")
	items.CacheWrite = pick("cache_creation_input_tokens", "cache_write_tokens")
	return items
}

type nativeFacts struct {
	Session string
	Model   string
	Usage   protocol.IntakeUsage
	// Facts collects one #645 usage.Fact per provider request in parse
	// order; finalize fills identity fields and deduplicates on stable
	// request identity.
	Facts []usage.Fact
	cli   string
	// provider tracks the session's model_change provider so a message row
	// without its own provider attribute still cites one.
	provider string
	seen     map[string]bool
}

// request counts one request for the aggregate usage. It returns true
// when this request was not seen before, so per-request fact collection
// can skip duplicates of streamed assistant rows on the same message id.
func (f *nativeFacts) request(key string, rawUsage json.RawMessage) bool {
	if key != "" {
		if f.seen[key] {
			return false
		}
		f.seen[key] = true
	}
	f.Usage.Requests++
	if in, out, ok := usageCounters(rawUsage); ok {
		f.Usage.InputTokens += in
		f.Usage.OutputTokens += out
	}
	return true
}

// reportFact appends one per-request usage fact. Only callers that just
// counted a fresh request (request returned true) reach here, so a fact
// exists for every counted request and no counted request lacks one.
func (f *nativeFacts) reportFact(fact usage.Fact, items usageItems, file string, line int) {
	fact.Origin = usage.OriginNative
	fact.File = file
	fact.Line = line
	fact.Index = len(f.Facts)
	fact.RawUsage = items.Raw
	fact.InputTokens = items.In
	fact.OutputTokens = items.Out
	fact.CacheReadTokens = items.CacheRead
	fact.CacheWriteTokens = items.CacheWrite
	f.Facts = append(f.Facts, fact)
}

// finalize fills the identity fields each fact inherits from the
// extraction (CLI, native session) and keeps one fact per stable request
// identity, in parse order. Provider request/message identifiers make the
// key stable across replay and rescan; a request without any provider
// identifier falls back to its parse position, which is deterministic for
// the same archived bytes.
func (f *nativeFacts) finalize() []usage.Fact {
	seen := map[string]bool{}
	out := make([]usage.Fact, 0, len(f.Facts))
	for _, fact := range f.Facts {
		fact.CLI = f.cli
		if f.Session != "" {
			fact.NativeSessionID = f.Session
		}
		if k := fact.Key(); k != "" {
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		out = append(out, fact)
	}
	return out
}

func piProvider(row, session string) string {
	if row != "" {
		return row
	}
	return session
}

func extractNativeFacts(cli string, files []archivedNative) (session, model string, usage protocol.IntakeUsage) {
	facts := &nativeFacts{seen: map[string]bool{}, cli: cli}
	collectNative(cli, files, facts)
	return facts.Session, facts.Model, facts.Usage
}

// extractNativeUsageFacts returns the per-request #645 usage facts of the
// same parse extractNativeFacts performs. Unknown cost stays unknown (no
// fact carries a fabricated money amount); a request whose usage was never
// reported stays a missing-report fact, never a zero.
func extractNativeUsageFacts(cli string, files []archivedNative) []usage.Fact {
	facts := &nativeFacts{seen: map[string]bool{}, cli: cli}
	collectNative(cli, files, facts)
	return facts.finalize()
}

func collectNative(cli string, files []archivedNative, facts *nativeFacts) {
	for i := range files {
		f := &files[i]
		lineNo := 0
		switch cli {
		case intakeNativePi:
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type      string          `json:"type"`
					ID        string          `json:"id"`
					ModelID   string          `json:"modelId"`
					Provider  string          `json:"provider"`
					Timestamp string          `json:"timestamp"`
					Message   json.RawMessage `json:"message"`
				}
				if json.Unmarshal(line, &row) != nil {
					return
				}
				switch row.Type {
				case "session":
					if facts.Session == "" && row.ID != "" {
						facts.Session = row.ID
					}
				case "model_change":
					if facts.Model == "" && row.ModelID != "" {
						facts.Model = row.ModelID
					}
					if row.Provider != "" {
						facts.provider = row.Provider
					}
				case "message":
					m, ok := decodeJSONObject(row.Message)
					if !ok || jsonString(m["role"]) != "assistant" {
						return
					}
					if facts.Model == "" {
						if v := jsonString(m["model"]); v != "" {
							facts.Model = v
						}
					}
					key := row.ID
					if key == "" {
						key = fmt.Sprintf("pi:%d:%d", i, lineNo)
					} else {
						key = "pi:" + key
					}
					items := usageItemsFrom(m["usage"])
					if facts.request(key, m["usage"]) {
						facts.reportFact(usage.Fact{
							MessageID:  row.ID,
							OccurredAt: row.Timestamp,
							Model:      jsonString(m["model"]),
							Provider:   piProvider(row.Provider, facts.provider),
							StopReason: jsonString(m["stopReason"]),
						}, items, f.OriginalRel, lineNo)
					}
				}
			})
		case intakeNativeClaude:
			assistantSeen := false
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type      string          `json:"type"`
					Subtype   string          `json:"subtype"`
					SessionID string          `json:"sessionId"`
					RequestID string          `json:"requestId"`
					Timestamp string          `json:"timestamp"`
					Message   json.RawMessage `json:"message"`
					Usage     json.RawMessage `json:"usage"`
				}
				if json.Unmarshal(line, &row) != nil {
					return
				}
				if facts.Session == "" && row.SessionID != "" {
					facts.Session = row.SessionID
				}
				switch row.Type {
				case "assistant":
					m, ok := decodeJSONObject(row.Message)
					if !ok {
						return
					}
					assistantSeen = true
					if facts.Model == "" {
						if v := jsonString(m["model"]); v != "" {
							facts.Model = v
						}
					}
					id := jsonString(m["id"])
					if id == "" {
						id = row.RequestID
					}
					if id == "" {
						id = fmt.Sprintf("%d:%d", i, lineNo)
					}
					items := usageItemsFrom(m["usage"])
					if facts.request("claude:"+id, m["usage"]) {
						facts.reportFact(usage.Fact{
							MessageID:  jsonString(m["id"]),
							RequestID:  row.RequestID,
							OccurredAt: row.Timestamp,
							Model:      jsonString(m["model"]),
							StopReason: jsonString(m["stop_reason"]),
						}, items, f.OriginalRel, lineNo)
					}
				case "result":
					if assistantSeen {
						return
					}
					items := usageItemsFrom(row.Usage)
					if facts.request(fmt.Sprintf("claude-result:%d:%d", i, lineNo), row.Usage) {
						fact := usage.Fact{RequestID: row.RequestID, OccurredAt: row.Timestamp}
						if strings.HasPrefix(row.Subtype, "error") {
							// A failed request is real usage evidence too: it
							// ran, but no usage record was reported.
							isErr := true
							fact.IsError = &isErr
							fact.ErrorKind = row.Subtype
						}
						facts.reportFact(fact, items, f.OriginalRel, lineNo)
					}
				}
			})
		case intakeNativeCodex:
			type usageCandidate struct {
				key  string
				file string
				line int
				fact usage.Fact
				// usage is the candidate's raw usage record.
				usage json.RawMessage
			}
			var records, counts []usageCandidate
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type      string          `json:"type"`
					Timestamp string          `json:"timestamp"`
					Payload   json.RawMessage `json:"payload"`
				}
				if json.Unmarshal(line, &row) != nil {
					return
				}
				payload, ok := decodeJSONObject(row.Payload)
				if !ok {
					return
				}
				switch row.Type {
				case "session_meta":
					if facts.Session == "" {
						if v := jsonString(payload["session_id"]); v != "" {
							facts.Session = v
						} else if v := jsonString(payload["id"]); v != "" {
							facts.Session = v
						}
					}
					if facts.Model == "" {
						facts.Model = jsonString(payload["model"])
					}
				case "turn_context":
					if facts.Model == "" {
						facts.Model = jsonString(payload["model"])
					}
				case "token_usage_record":
					if facts.Model == "" {
						facts.Model = jsonString(payload["model"])
					}
					id := jsonString(payload["response_id"])
					if id == "" {
						id = fmt.Sprintf("%d:%d", i, lineNo)
					}
					records = append(records, usageCandidate{
						key: "codex:" + id, file: f.OriginalRel, line: lineNo,
						fact: usage.Fact{
							RequestID:  jsonString(payload["response_id"]),
							Model:      jsonString(payload["model"]),
							OccurredAt: row.Timestamp,
						},
						usage: payload["usage"],
					})
				case "event_msg":
					if jsonString(payload["type"]) != "token_count" {
						return
					}
					usageRaw := payload["usage"]
					if len(bytes.TrimSpace(usageRaw)) == 0 {
						if info, ok := decodeJSONObject(payload["info"]); ok {
							usageRaw = info["last_token_usage"]
						}
					}
					id := jsonString(payload["response_id"])
					if id == "" {
						id = fmt.Sprintf("codex-count:%d:%d", i, lineNo)
					}
					counts = append(counts, usageCandidate{
						key: "codex:" + id, file: f.OriginalRel, line: lineNo,
						fact:  usage.Fact{RequestID: jsonString(payload["response_id"]), OccurredAt: row.Timestamp},
						usage: usageRaw,
					})
				}
			})
			// A rollout may carry token_usage_record per request and a
			// token_count event summarizing the same request; prefer the
			// per-request record when present, never double count both.
			chosen := records
			if len(chosen) == 0 {
				chosen = counts
			}
			for _, c := range chosen {
				items := usageItemsFrom(c.usage)
				if facts.request(c.key, c.usage) {
					facts.reportFact(c.fact, items, c.file, c.line)
				}
			}
		}
	}
}

// joinNativeGaps bounds deterministic gap text for the record's Missing field.
func joinNativeGaps(gaps []string) string {
	if len(gaps) == 0 {
		return ""
	}
	unique := make([]string, 0, len(gaps))
	seen := map[string]bool{}
	for _, g := range gaps {
		g = strings.TrimSpace(g)
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		unique = append(unique, g)
	}
	if len(unique) == 0 {
		return ""
	}
	s := strings.Join(unique, "; ")
	if r := []rune(s); len(r) > 900 {
		s = string(r[:900]) + "…"
	}
	return strings.Join(strings.Fields(s), " ")
}
