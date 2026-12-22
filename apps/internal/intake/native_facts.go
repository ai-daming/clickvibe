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

type nativeFacts struct {
	Session string
	Model   string
	Usage   protocol.IntakeUsage
	seen    map[string]bool
}

func (f *nativeFacts) request(key string, rawUsage json.RawMessage) {
	if key != "" {
		if f.seen[key] {
			return
		}
		f.seen[key] = true
	}
	f.Usage.Requests++
	if in, out, ok := usageCounters(rawUsage); ok {
		f.Usage.InputTokens += in
		f.Usage.OutputTokens += out
	}
}

func extractNativeFacts(cli string, files []archivedNative) (session, model string, usage protocol.IntakeUsage) {
	facts := &nativeFacts{seen: map[string]bool{}}
	for i := range files {
		f := &files[i]
		lineNo := 0
		switch cli {
		case intakeNativePi:
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type     string          `json:"type"`
					ID       string          `json:"id"`
					ModelID  string          `json:"modelId"`
					Provider string          `json:"provider"`
					Message  json.RawMessage `json:"message"`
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
					facts.request(key, m["usage"])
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
					facts.request("claude:"+id, m["usage"])
				case "result":
					if assistantSeen {
						return
					}
					facts.request(fmt.Sprintf("claude-result:%d:%d", i, lineNo), row.Usage)
				}
			})
		case intakeNativeCodex:
			type usageCandidate struct {
				key   string
				usage json.RawMessage
			}
			var records, counts []usageCandidate
			scanNativeFile(f, func(line []byte) {
				lineNo++
				var row struct {
					Type    string          `json:"type"`
					Payload json.RawMessage `json:"payload"`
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
					records = append(records, usageCandidate{key: "codex:" + id, usage: payload["usage"]})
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
					counts = append(counts, usageCandidate{key: "codex:" + id, usage: usageRaw})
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
				facts.request(c.key, c.usage)
			}
		}
	}
	return facts.Session, facts.Model, facts.Usage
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
