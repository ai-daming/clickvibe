package intake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func mediaPNG(test *testing.T) []byte {
	test.Helper()
	sample := image.NewRGBA(image.Rect(0, 0, 8, 8))
	sample.Set(1, 1, color.RGBA{R: 255, A: 255})
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, sample); err != nil {
		test.Fatal(err)
	}
	return buffer.Bytes()
}

func mediaFile(test *testing.T, dir, name string, data []byte) intakeagent.AttachmentRef {
	test.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		test.Fatal(err)
	}
	return intakeagent.AttachmentRef{Name: name, Kind: intakeagent.AttachmentKindFile, Path: path, Size: int64(len(data))}
}

func mediaTool(test *testing.T, dir, name, script string) string {
	test.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
		test.Fatal(err)
	}
	return path
}

func mediaTurn(id string, handled bool, refs ...intakeagent.AttachmentRef) intakeagent.Turn {
	return intakeagent.Turn{Role: intakeagent.RoleUser, MessageID: id, SenderOpenID: "requester", Handled: handled, Attachments: refs}
}

func mediaNote(test *testing.T, req intakeagent.Request, want ...string) string {
	test.Helper()
	if len(req.Turns) < 2 {
		test.Fatal("missing evidence")
	}
	note := req.Turns[1]
	if note.Role != intakeagent.RoleAssistant || !note.Handled || note.SenderOpenID != "" || note.MessageID != "" || note.AfterPreflight {
		test.Fatal("evidence must not have user authority")
	}
	if !utf8.ValidString(note.Text) || len(note.Text) > 12<<10 {
		test.Fatalf("invalid or unbounded evidence: %d bytes", len(note.Text))
	}
	for _, fragment := range want {
		if !strings.Contains(note.Text, fragment) {
			test.Errorf("missing %q in evidence", fragment)
		}
	}
	return note.Text
}

func TestPrepareMediaImageText(test *testing.T) {
	dir := test.TempDir()
	data := mediaPNG(test)
	shot := mediaFile(test, dir, "shot.png", data)
	shot.Size = 0
	text := mediaFile(test, dir, "notes.md", []byte(strings.Repeat("第一行内容\n", 1200)))
	pathless := intakeagent.AttachmentRef{Name: "ghost.bin", Kind: intakeagent.AttachmentKindFile, Size: 321}
	original := mediaTurn("source", false, shot, text, pathless)
	original.Role = "requester"
	original.Text, original.AfterPreflight = "更正：不要建单", true
	req := intakeagent.Request{Turns: []intakeagent.Turn{original}}
	cleanup, err := prepareMedia(test.Context(), &req)
	if err != nil {
		test.Fatal(err)
	}
	cleanup()
	note := mediaNote(test, req, "引用", "更正", "source", "notes.md#L1-1200", "第一行内容", "截断", "未读")
	if len(req.Turns) != 2 || req.Turns[0].Text != original.Text || !req.Turns[0].AfterPreflight || strings.Contains(note, dir) {
		test.Fatal("user text, authority or path separation lost")
	}
	refs := req.Turns[0].Attachments
	if len(refs) != 2 || refs[0].Path != shot.Path || refs[0].Kind != intakeagent.AttachmentKindImage || refs[0].Size != int64(len(data)) || refs[1] != pathless {
		test.Fatalf("unexpected model attachments: %+v", refs)
	}
	if saved, err := os.ReadFile(shot.Path); err != nil || !bytes.Equal(saved, data) || !reflect.DeepEqual(original.Attachments, []intakeagent.AttachmentRef{shot, text, pathless}) {
		test.Fatal("original file or attachment slice mutated")
	}
}

func TestPrepareMediaAudioTranscribe(test *testing.T) {
	dir := test.TempDir()
	wav := mediaFile(test, dir, "voice $(ignored).wav", []byte("RIFFxxxxWAVEdata"))
	output := fmt.Sprintf(`[{"start_ms":0,"end_ms":400,"text":"first"},{"start_ms":550,"end_ms":800,"text":"fuzzy","unclear":true},{"start_ms":800,"end_ms":2400,"text":%q}]`, strings.Repeat("词", 12000)+"TAILSENTINEL")
	test.Setenv("EXPECTED_AUDIO", wav.Path)
	exe := mediaTool(test, dir, "fake transcriber", `test "$#" = 3 && test "$1" = "$EXPECTED_AUDIO" && test "$2" = 0 && test "$3" = 0 || exit 9
cat <<'JSON'
`+output+"\nJSON")
	test.Setenv("CLICKVIBE_TRANSCRIBE_COMMAND", exe)
	req := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("voice", false, wav)}}
	cleanup, err := prepareMedia(test.Context(), &req)
	if err != nil {
		test.Fatal(err)
	}
	defer cleanup()
	note := mediaNote(test, req, wav.Name+"#0-2400ms", "0-400ms", "first", "550-800ms", "不清", "fuzzy", "800-2400ms", "词", "截断", "400-550ms")
	if strings.Index(note, "first") >= strings.Index(note, "fuzzy") || strings.Contains(note, "TAILSENTINEL") || strings.Contains(note, dir) || len(req.Turns[0].Attachments) != 0 {
		test.Fatal("transcript out of order, leaked path or raw audio forwarded")
	}
}

func TestPrepareMediaUnverifiable(test *testing.T) {
	dir := test.TempDir()
	wav := mediaFile(test, dir, "secret.wav", []byte("RIFFxxxxWAVEdata"))
	blank := mediaFile(test, dir, "blank.txt", []byte("  \n\t"))
	unclear := mediaTool(test, dir, "unclear", `echo '[{"start_ms":0,"end_ms":800,"text":"noise","unclear":true}]'`)
	invalid := mediaTool(test, dir, "invalid", `echo 'private-output'; echo 'private-output' >&2`)
	for _, sample := range []struct {
		ref            intakeagent.AttachmentRef
		command, cause string
	}{{wav, "", "configured"}, {wav, unclear, "unclear"}, {wav, invalid, "transcri"}, {wav, filepath.Join(dir, "private-command"), "available"}, {blank, "", "verify"}} {
		test.Setenv("CLICKVIBE_TRANSCRIBE_COMMAND", sample.command)
		req := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("now", false, sample.ref)}}
		cleanup, err := prepareMedia(test.Context(), &req)
		cleanup()
		if err == nil || !strings.Contains(err.Error(), sample.cause) || len(err.Error()) > 300 || strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), sample.ref.Name) || strings.Contains(err.Error(), "private-") {
			test.Errorf("expected safe %s failure, got %v", sample.cause, err)
		}
	}
}

func TestPrepareMediaManySegments(test *testing.T) {
	dir := test.TempDir()
	wav := mediaFile(test, dir, "many.wav", []byte("RIFFxxxxWAVEdata"))
	var segments []string
	for start := 0; start < 1500; start++ {
		segments = append(segments, fmt.Sprintf(`{"start_ms":%d,"end_ms":%d,"text":"phrase"}`, start, start+1))
	}
	output := mediaFile(test, dir, "segments.json", []byte("["+strings.Join(segments, ",")+"]"))
	test.Setenv("TRANSCRIPT_PATH", output.Path)
	test.Setenv("CLICKVIBE_TRANSCRIBE_COMMAND", mediaTool(test, dir, "speech", `exec cat "$TRANSCRIPT_PATH"`))
	req := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("many", false, wav)}}
	cleanup, err := prepareMedia(test.Context(), &req)
	if err != nil {
		test.Fatal(err)
	}
	defer cleanup()
	note := mediaNote(test, req, "0-1ms", "phrase", "截断", "未读")
	if strings.Contains(note, "1499-1500ms") || strings.Count(note, "截断") != 1 {
		test.Fatal("transcript must stop at its first truncation")
	}
}

func TestPrepareMediaHistoryVoiceCorrection(test *testing.T) {
	dir := test.TempDir()
	wav := mediaFile(test, dir, "old.wav", []byte("RIFFxxxxWAVEdata"))
	test.Setenv("CLICKVIBE_TRANSCRIBE_COMMAND", "")
	correction := mediaTurn("fix", false)
	correction.Text = "更正：用新说法"
	for _, budget := range []time.Duration{time.Second, 0} {
		req := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("old", true, wav), correction}}
		cleanup, err := prepareMediaWithLimits(test.Context(), &req, budget, 20<<20)
		cleanup()
		if err != nil || len(req.Turns) != 3 || !reflect.DeepEqual(req.Turns[2], correction) || len(req.Turns[0].Attachments) != 0 {
			test.Fatalf("history blocked correction or forwarded unread audio: %v", err)
		}
		mediaNote(test, req, "old.wav", "未读")
	}
	ctx, cancel := context.WithCancel(test.Context())
	cancel()
	req := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("old", true, wav)}}
	cleanup, err := prepareMedia(ctx, &req)
	cleanup()
	if !errors.Is(err, context.Canceled) {
		test.Fatalf("lost parent cancellation: %v", err)
	}
}

func TestPrepareMediaImageBudget(test *testing.T) {
	dir := test.TempDir()
	first := mediaFile(test, dir, "one.png", mediaPNG(test))
	second := mediaFile(test, dir, "two.png", mediaPNG(test))
	current := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("now", false, first, second)}}
	cleanup, err := prepareMediaWithLimits(test.Context(), &current, time.Second, second.Size)
	cleanup()
	if err == nil || !strings.Contains(err.Error(), "budget") {
		test.Fatalf("expected current image budget error: %v", err)
	}
	mixed := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("old", true, first), mediaTurn("now", false, second)}}
	cleanup, err = prepareMediaWithLimits(test.Context(), &mixed, time.Second, second.Size)
	cleanup()
	if err != nil || len(mixed.Turns) != 4 || len(mixed.Turns[0].Attachments) != 0 || len(mixed.Turns[2].Attachments) != 1 || mixed.Turns[2].Attachments[0].Path != second.Path {
		test.Fatalf("current image must win budget over history: %v", err)
	}
	mediaNote(test, mixed, "one.png", "未读")
}

func TestPrepareMediaVideoPreviewCleanup(test *testing.T) {
	dir := test.TempDir()
	frame := mediaFile(test, dir, "frame.png", mediaPNG(test))
	test.Setenv("FRAME_PATH", frame.Path)
	mediaTool(test, dir, "ffprobe", `case "$*" in *"select_streams v"*) echo 0;; esac`)
	mediaTool(test, dir, "ffmpeg", `exec cat "$FRAME_PATH"`)
	test.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	video := mediaFile(test, dir, "clip.mp4", []byte("\x00\x00\x00\x10ftypisom\x00\x00\x00\x00"))
	req := intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("now", false, video)}}
	cleanup, err := prepareMedia(test.Context(), &req)
	if err != nil {
		test.Fatal(err)
	}
	defer cleanup()
	mediaNote(test, req, "clip.mp4#sample@0ms", "未读", "other than the sample")
	ref := req.Turns[0].Attachments[0]
	data, err := os.ReadFile(ref.Path)
	if err != nil || ref.Kind != intakeagent.AttachmentKindImage || !strings.HasSuffix(ref.Name, ".png") || filepath.Dir(ref.Path) != dir || ref.Path == video.Path || int64(len(data)) != ref.Size || !bytes.Equal(data, mediaPNG(test)) {
		test.Fatal("bad preview image")
	}
	if info, err := os.Stat(ref.Path); err != nil || info.Mode().Perm() != 0600 {
		test.Fatal("preview must be private")
	}
	cleanup()
	cleanup()
	if _, err := os.Stat(ref.Path); !os.IsNotExist(err) {
		test.Fatal("preview not cleaned")
	}
	broken := mediaFile(test, dir, "broken.bin", []byte{0, 1, 2, 3})
	req = intakeagent.Request{Turns: []intakeagent.Turn{mediaTurn("now", false, video, broken)}}
	before, _ := os.ReadDir(dir)
	cleanup, err = prepareMedia(test.Context(), &req)
	after, readErr := os.ReadDir(dir)
	cleanup()
	if err == nil || !strings.Contains(err.Error(), "format") || strings.Contains(err.Error(), broken.Name) || readErr != nil || len(before) != len(after) || !reflect.DeepEqual(req.Turns, []intakeagent.Turn{mediaTurn("now", false, video, broken)}) {
		test.Fatalf("failed second attachment did not roll back: %v", err)
	}
	if _, err := os.Stat(video.Path); err != nil {
		test.Fatal("original removed")
	}
}
