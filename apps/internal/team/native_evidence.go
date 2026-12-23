package team

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// nativeEvidence is the normalized, observable evidence extracted from a
// CLI launch's allowlisted native session files and raw event stream.
// Unknown provider fields are omitted, never zero-filled; reported usage is
// kept as the original JSON object so explicit zeros survive and absent
// fields stay absent.
type nativeEvidence struct {
	// LaunchHostOS/LaunchHostArch (#824): the runtime platform of the
	// process that launched this CLI, recorded directly at launch. They
	// are the archive's own fact about where the CLI actually ran — not a
	// compile target, not a dispatch-machine label, and independent of
	// anything the CLI or its nested tools or remote payload claim. A
	// cross-compiled CLI executed here records this host. They stay absent
	// for evidence without a launch-time record (recovery-salvaged spools,
	// legacy archives); an unknown platform stays unknown and is never
	// backfilled from the recovering or reading machine.
	LaunchHostOS    string             `json:"launch_host_os,omitempty"`
	LaunchHostArch  string             `json:"launch_host_arch,omitempty"`
	CLI             string             `json:"cli,omitempty"`
	Format          string             `json:"format,omitempty"`
	CLIVersion      string             `json:"cli_version,omitempty"`
	NativeSessionID string             `json:"native_session_id,omitempty"`
	Model           string             `json:"model,omitempty"`
	Provider        string             `json:"provider,omitempty"`
	StartedAt       string             `json:"started_at,omitempty"`
	EndedAt         string             `json:"ended_at,omitempty"`
	Prompts         []nativePrompt     `json:"prompts,omitempty"`
	Requests        []nativeRequest    `json:"requests,omitempty"`
	ToolCalls       []nativeToolCall   `json:"tool_calls,omitempty"`
	ToolResults     []nativeToolResult `json:"tool_results,omitempty"`
	Errors          []nativeError      `json:"errors,omitempty"`
	FinalText       string             `json:"final_text,omitempty"`
	StopReason      string             `json:"stop_reason,omitempty"`
	Terminal        *nativeTerminal    `json:"terminal,omitempty"`
	NativeFiles     []nativeFile       `json:"native_files,omitempty"`
	Gaps            []nativeGap        `json:"gaps,omitempty"`
	Observations    []string           `json:"observations,omitempty"`
	// Switch facts (#645): set only when this launch is a fallback
	// attempt, so a fact can cite which candidate failed before it and
	// why the round switched. A first attempt and every recovery rescan
	// leave them absent — an unknown stays unknown.
	Attempt          int    `json:"attempt,omitempty"`
	PreviousProvider string `json:"previous_provider,omitempty"`
	PreviousModel    string `json:"previous_model,omitempty"`
	SwitchReason     string `json:"switch_reason,omitempty"`
	// UsageCounts summarizes the per-request facts written to usage.json:
	// requests seen, real usage, real zeros and missing reports. It is
	// filled after the evidence is built, so it is absent when the
	// evidence was produced without the usage pass.
	UsageCounts *usageCounts `json:"usage_counts,omitempty"`
}

type nativePrompt struct {
	Text      string `json:"text"`
	Timestamp string `json:"timestamp,omitempty"`
	Source    string `json:"source,omitempty"`
	File      string `json:"file,omitempty"`
}

type nativeRequest struct {
	Index       int             `json:"index"`
	Timestamp   string          `json:"timestamp,omitempty"`
	Model       string          `json:"model,omitempty"`
	Provider    string          `json:"provider,omitempty"`
	API         string          `json:"api,omitempty"`
	RequestID   string          `json:"request_id,omitempty"`
	MessageID   string          `json:"message_id,omitempty"`
	Usage       json.RawMessage `json:"usage,omitempty"`
	StopReason  string          `json:"stop_reason,omitempty"`
	Text        string          `json:"text,omitempty"`
	IsError     *bool           `json:"is_error,omitempty"`
	ErrorKind   string          `json:"error_kind,omitempty"`
	ErrorStatus *int            `json:"error_status,omitempty"`
	Error       string          `json:"error,omitempty"`
	DurationMS  *int64          `json:"duration_ms,omitempty"`
	Source      string          `json:"source,omitempty"`
	File        string          `json:"file,omitempty"`
}

type nativeToolCall struct {
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Timestamp string          `json:"timestamp,omitempty"`
	Request   int             `json:"request,omitempty"`
	Status    string          `json:"status,omitempty"`
	Source    string          `json:"source,omitempty"`
	File      string          `json:"file,omitempty"`
}

type nativeToolResult struct {
	CallID     string          `json:"call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"`
	IsError    *bool           `json:"is_error,omitempty"`
	Timestamp  string          `json:"timestamp,omitempty"`
	DurationMS *int64          `json:"duration_ms,omitempty"`
	Status     string          `json:"status,omitempty"`
	Source     string          `json:"source,omitempty"`
	File       string          `json:"file,omitempty"`
}

type nativeError struct {
	Message   string `json:"message,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Status    *int   `json:"status,omitempty"`
	Transient *bool  `json:"transient,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
	Source    string `json:"source,omitempty"`
	File      string `json:"file,omitempty"`
}

type nativeTerminal struct {
	Marker       string          `json:"marker,omitempty"`
	Subtype      string          `json:"subtype,omitempty"`
	StopReason   string          `json:"stop_reason,omitempty"`
	IsError      *bool           `json:"is_error,omitempty"`
	Error        string          `json:"error,omitempty"`
	Usage        json.RawMessage `json:"usage,omitempty"`
	TotalCostUSD json.RawMessage `json:"total_cost_usd,omitempty"`
	ModelUsage   json.RawMessage `json:"model_usage,omitempty"`
	DurationMS   *int64          `json:"duration_ms,omitempty"`
	Turns        *int            `json:"turns,omitempty"`
	Timestamp    string          `json:"timestamp,omitempty"`
	Source       string          `json:"source,omitempty"`
	File         string          `json:"file,omitempty"`
}

// buildNativeEvidence assembles the evidence for one launch from the
// discovered allowlisted files, the raw stdout stream and discovery gaps.
func buildNativeEvidence(plan nativeCapturePlan, files []nativeFile, rawStdout []byte, discoveryGaps []nativeGap) nativeEvidence {
	ev := nativeEvidence{
		CLI:              plan.CLI,
		LaunchHostOS:     plan.HostOS,
		LaunchHostArch:   plan.HostArch,
		Attempt:          plan.Attempt,
		PreviousProvider: plan.PreviousProvider,
		PreviousModel:    plan.PreviousModel,
		SwitchReason:     plan.SwitchReason,
		NativeFiles:      files,
		Observations:     append([]string(nil), plan.Notes...),
		Gaps:             append([]nativeGap(nil), discoveryGaps...),
	}
	if len(plan.DisabledFlags) > 0 {
		// The observable compatibility path: the flag is preserved, the
		// raw stream still travels, and the missing native original is an
		// explicit gap with the migration hint.
		ev.Gaps = append(ev.Gaps, nativeGap{
			Reason: nativeGapDisabledByFlag,
			Detail: strings.Join(plan.DisabledFlags, " ") + " (raw stream capture continues; remove " + strings.Join(plan.DisabledFlags, " ") + " to persist native sessions)",
		})
	}
	switch plan.CLI {
	case nativeCLICodex, nativeCLIClaude, nativeCLIPi:
	default:
		if plan.CLI == "" || plan.CLI == "unknown" {
			ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapUnsupportedCLI, Detail: "no native session adapter for this CLI"})
		} else {
			ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapUnsupportedCLI, Detail: plan.CLI})
		}
	}
	var history *nativeFile
	for i := range files {
		f := &files[i]
		if f.Kind == "codex_history" {
			history = f
			if ev.Format == "" {
				ev.Format = f.Format
			}
			continue
		}
		if f.Kind == "claude_tool_result" {
			continue // preserved exact bytes; not an event stream to parse
		}
		if ev.Format == "" {
			ev.Format = f.Format
		}
		parseNativeFile(&ev, plan.CLI, *f)
	}
	if history != nil && len(ev.Prompts) == 0 {
		parseNativeFile(&ev, plan.CLI, *history)
	}
	parseNativeStdout(&ev, plan.CLI, rawStdout)
	if len(files) == 0 && len(plan.DisabledFlags) == 0 {
		switch plan.CLI {
		case nativeCLICodex, nativeCLIClaude, nativeCLIPi:
			ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapExpectedMissing, Detail: "the CLI produced no allowlisted native session files"})
		}
	}
	// A top-level model/provider/stop-reason summary stays absent when no
	// request or native event exposed it.
	if ev.Model == "" && len(ev.Requests) > 0 {
		for i := len(ev.Requests) - 1; i >= 0; i-- {
			if ev.Requests[i].Model != "" {
				ev.Model = ev.Requests[i].Model
				break
			}
		}
	}
	if ev.Provider == "" && len(ev.Requests) > 0 {
		for i := len(ev.Requests) - 1; i >= 0; i-- {
			if ev.Requests[i].Provider != "" {
				ev.Provider = ev.Requests[i].Provider
				break
			}
		}
	}
	if ev.StopReason == "" && len(ev.Requests) > 0 {
		for i := len(ev.Requests) - 1; i >= 0; i-- {
			if ev.Requests[i].StopReason != "" {
				ev.StopReason = ev.Requests[i].StopReason
				break
			}
		}
	}
	return ev
}

func parseNativeFile(ev *nativeEvidence, cli string, file nativeFile) {
	f, err := openNativeFile(file)
	if err != nil {
		ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapReadError, File: file.Name, Detail: scrubNativeErr(err, file.path)})
		return
	}
	defer f.Close()
	var r io.Reader = f
	if file.Encoding == "zstd" {
		zr, err := newNativeZstdReader(f)
		if err != nil {
			ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapMalformedRecord, File: file.Name, Detail: "zstd session cannot be decoded"})
			return
		}
		defer zr.Close()
		r = zr
	}
	var lineErr error
	switch cli {
	case nativeCLICodex:
		if file.Kind == "codex_history" {
			lineErr = parseCodexHistory(ev, file.Name, r)
		} else {
			lineErr = parseCodexRollout(ev, file.Name, r)
		}
	case nativeCLIClaude:
		lineErr = parseClaudeTranscript(ev, file.Name, r)
	case nativeCLIPi:
		lineErr = parsePiSession(ev, file.Name, r)
	default:
		return
	}
	if lineErr != nil {
		ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapReadError, File: file.Name, Detail: boundedNativeErr(lineErr)})
	}
}

// parseNativeStdout supplements native evidence from the raw stdout event
// stream. It is also the fallback when a CLI produced no native session
// files (for example a legacy persistence-disable flag).
func parseNativeStdout(ev *nativeEvidence, cli string, raw []byte) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	switch cli {
	case nativeCLIClaude:
		parseClaudeStdout(ev, raw)
	case nativeCLICodex:
		parseCodexStdout(ev, raw)
	case nativeCLIPi:
		parsePiStdout(ev, raw)
	}
}

// forEachNativeLine yields lines without requiring the whole file in
// memory. oversized marks a line beyond max; the caller records a gap and
// the raw bytes remain preserved in the spool.
func forEachNativeLine(r io.Reader, max int, fn func(line []byte, lineNo int, terminated, oversized bool)) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	lineNo := 0
	oversized := false
	emit := func(terminated bool) {
		lineNo++
		if oversized {
			fn(nil, lineNo, terminated, true)
		} else {
			line := bytes.TrimSuffix(buf, []byte("\r"))
			fn(line, lineNo, terminated, false)
		}
		buf = buf[:0]
		oversized = false
	}
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			hasNL := chunk[len(chunk)-1] == '\n'
			data := chunk
			if hasNL {
				data = chunk[:len(chunk)-1]
			}
			if !oversized {
				if len(buf)+len(data) > max {
					oversized = true
					buf = buf[:0]
				} else {
					buf = append(buf, data...)
				}
			}
			if hasNL {
				emit(true)
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) > 0 || oversized {
				emit(false)
			}
			return nil
		}
		if len(buf) > 0 || oversized {
			emit(false)
		}
		return err
	}
}

func nativeJSONLine(ev *nativeEvidence, file string, lineNo int, line []byte, terminated bool, oversized bool, v any) bool {
	if oversized {
		ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapOversizedLine, File: file, Line: lineNo})
		return false
	}
	if len(bytes.TrimSpace(line)) == 0 {
		return false
	}
	if err := json.Unmarshal(line, v); err != nil {
		reason := nativeGapMalformedRecord
		if !terminated {
			reason = nativeGapTruncatedRecord
		}
		detail := boundedNativeErr(err)
		ev.Gaps = append(ev.Gaps, nativeGap{Reason: reason, File: file, Line: lineNo, Detail: detail})
		return false
	}
	return true
}

func rawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, trimmed); err != nil {
		return nil
	}
	return append(json.RawMessage(nil), compacted.Bytes()...)
}

func rawJSONString(s string) json.RawMessage {
	if s == "" {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return nil
	}
	return b
}

func rawJSONValue(raw json.RawMessage) json.RawMessage {
	return rawJSON(raw)
}

func boolPtr(v bool) *bool    { return &v }
func intPtr(v int) *int       { return &v }
func int64Ptr(v int64) *int64 { return &v }

func noteTimestamp(ev *nativeEvidence, ts string) {
	if ts == "" {
		return
	}
	pt, ok := parseNativeTime(ts)
	if !ok {
		if ev.StartedAt == "" {
			ev.StartedAt = ts
		}
		ev.EndedAt = ts
		return
	}
	if ev.StartedAt == "" {
		ev.StartedAt = ts
	} else if st, ok := parseNativeTime(ev.StartedAt); ok && pt.Before(st) {
		ev.StartedAt = ts
	}
	if ev.EndedAt == "" {
		ev.EndedAt = ts
	} else if et, ok := parseNativeTime(ev.EndedAt); ok && pt.After(et) {
		ev.EndedAt = ts
	}
}

func parseNativeTime(ts string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func addNativeRequest(ev *nativeEvidence, req nativeRequest) int {
	req.Index = len(ev.Requests) + 1
	if req.Model != "" {
		ev.Model = req.Model
	}
	if req.Provider != "" {
		ev.Provider = req.Provider
	}
	ev.Requests = append(ev.Requests, req)
	return req.Index
}

func addNativePrompt(ev *nativeEvidence, text, ts, source, file string) {
	if text == "" {
		return
	}
	ev.Prompts = append(ev.Prompts, nativePrompt{Text: text, Timestamp: ts, Source: source, File: file})
	noteTimestamp(ev, ts)
}

func addNativeError(ev *nativeEvidence, e nativeError) {
	if e.Message == "" && e.Kind == "" && e.Status == nil {
		return
	}
	ev.Errors = append(ev.Errors, e)
}

func joinTextBlocks(parts []string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}
