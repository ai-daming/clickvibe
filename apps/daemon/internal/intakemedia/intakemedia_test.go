package intakemedia

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(test *testing.T, directory string, name string, content []byte) string {
	test.Helper()
	full := filepath.Join(directory, name)
	if err := os.WriteFile(full, content, 0o600); err != nil {
		test.Fatalf("write %s: %v", name, err)
	}
	return full
}

func stubTool(test *testing.T, directory string, name string, body string) string {
	test.Helper()
	script := "#!/bin/sh\n" + body
	full := filepath.Join(directory, name)
	if err := os.WriteFile(full, []byte(script), 0o755); err != nil {
		test.Fatalf("write stub %s: %v", name, err)
	}
	return full
}

func expectPhase(test *testing.T, err error, phase string) {
	test.Helper()
	if err == nil {
		test.Fatalf("expected error, got nil")
	}
	var mediaErr *Error
	if !errors.As(err, &mediaErr) {
		test.Fatalf("expected *Error, got %T: %v", err, err)
	}
	if mediaErr.Phase != phase {
		test.Fatalf("phase %q, want %q (cause: %s)", mediaErr.Phase, phase, mediaErr.Cause)
	}
}

func solidPNG(test *testing.T, width int, height int, paint func(col int, row int) color.RGBA) []byte {
	test.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, width, height))
	for row := 0; row < height; row++ {
		for col := 0; col < width; col++ {
			picture.SetRGBA(col, row, paint(col, row))
		}
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, picture); err != nil {
		test.Fatalf("encode png: %v", err)
	}
	return buffer.Bytes()
}

func uniformColor(col int, row int) color.RGBA {
	return color.RGBA{R: 10, G: 20, B: 30, A: 255}
}

func quadrantColor(col int, row int) color.RGBA {
	if col < 2 && row < 2 {
		return color.RGBA{R: 1, G: 0, B: 0, A: 255}
	}
	if col >= 2 && row < 2 {
		return color.RGBA{R: 0, G: 2, B: 0, A: 255}
	}
	if col < 2 {
		return color.RGBA{R: 0, G: 0, B: 3, A: 255}
	}
	return color.RGBA{R: 4, G: 4, B: 4, A: 255}
}

func TestReadImageFullReturnsOriginalBytesAndDecodes(test *testing.T) {
	directory := test.TempDir()
	original := solidPNG(test, 4, 4, uniformColor)
	full := writeFile(test, directory, "shot.png", original)
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindImage || result.MIME != mimePNG {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if result.Locator != "shot.png" || result.Partial || len(result.Unread) != 0 {
		test.Fatalf("locator=%q partial=%v unread=%v", result.Locator, result.Partial, result.Unread)
	}
	if !bytes.Equal(result.Data, original) {
		test.Fatalf("expected original bytes to be preserved")
	}
}

func TestReadImageRegionCropRealPixelsAndPartial(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "grid.png", solidPNG(test, 4, 4, quadrantColor))
	result, err := Read(context.Background(), full, Query{Region: &Region{X: 1, Y: 1, Width: 2, Height: 2}}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.MIME != mimePNG {
		test.Fatalf("mime %s", result.MIME)
	}
	if result.Locator != "grid.png#px=1,1+2x2" {
		test.Fatalf("locator %q", result.Locator)
	}
	if !result.Partial || len(result.Unread) != 1 || !strings.Contains(result.Unread[0], "pixels") {
		test.Fatalf("partial=%v unread=%v", result.Partial, result.Unread)
	}
	decoded, _, err := image.Decode(bytes.NewReader(result.Data))
	if err != nil {
		test.Fatalf("decode crop: %v", err)
	}
	bounds := decoded.Bounds()
	if bounds.Dx() != 2 || bounds.Dy() != 2 {
		test.Fatalf("crop bounds %v", bounds)
	}
	expected := []color.RGBA{
		quadrantColor(1, 1), quadrantColor(2, 1),
		quadrantColor(1, 2), quadrantColor(2, 2),
	}
	offsets := [][2]int{{0, 0}, {1, 0}, {0, 1}, {1, 1}}
	for index, offset := range offsets {
		got := color.RGBAModel.Convert(decoded.At(offset[0], offset[1])).(color.RGBA)
		if got != expected[index] {
			test.Fatalf("pixel %v = %v, want %v", offset, got, expected[index])
		}
	}
}

func TestReadImageRegionOutOfBoundsFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "shot.png", solidPNG(test, 4, 4, uniformColor))
	_, err := Read(context.Background(), full, Query{Region: &Region{X: 3, Y: 0, Width: 4, Height: 1}}, Options{})
	expectPhase(test, err, "region")
}

func TestReadImageTruncatedPNGFails(test *testing.T) {
	directory := test.TempDir()
	original := solidPNG(test, 8, 8, uniformColor)
	full := writeFile(test, directory, "cut.png", original[:len(original)-12])
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "decode")
}

func TestReadImageGIFDetected(test *testing.T) {
	directory := test.TempDir()
	picture := image.NewRGBA(image.Rect(0, 0, 2, 2))
	var buffer bytes.Buffer
	if err := gif.Encode(&buffer, picture, nil); err != nil {
		test.Fatalf("encode gif: %v", err)
	}
	full := writeFile(test, directory, "anim.gif", buffer.Bytes())
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindImage || result.MIME != mimeGIF {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if _, _, err := image.Decode(bytes.NewReader(result.Data)); err != nil {
		test.Fatalf("decode: %v", err)
	}
}

func TestReadImageRealFormatWinsOverSuffix(test *testing.T) {
	directory := test.TempDir()
	picture := image.NewRGBA(image.Rect(0, 0, 3, 3))
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, picture, nil); err != nil {
		test.Fatalf("encode jpeg: %v", err)
	}
	full := writeFile(test, directory, "photo.png", buffer.Bytes())
	result, err := Read(context.Background(), full, Query{}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindImage || result.MIME != mimeJPEG {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	decoded, _, err := image.Decode(bytes.NewReader(result.Data))
	if err != nil {
		test.Fatalf("decode: %v", err)
	}
	if decoded.Bounds().Dx() != 3 {
		test.Fatalf("bounds %v", decoded.Bounds())
	}
}

func TestReadImageUndecodableFails(test *testing.T) {
	directory := test.TempDir()
	broken := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, []byte("junkjunkjunk")...)
	full := writeFile(test, directory, "broken.png", broken)
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "decode")
}

const windowPayload = `[{"start_ms":500,"end_ms":1000,"text":"alpha","unclear":false},{"start_ms":2000,"end_ms":2500,"text":"beta","unclear":true}]`

func installTranscribeStub(test *testing.T, directory string, payload string) string {
	test.Helper()
	body := `if [ "$#" -ne 3 ]; then
  printf 'argc=%s\n' "$#" >&2
  exit 9
fi
printf '%s %s' "$2" "$3" > "${0%/*}/transcribe_args.txt"
printf '%s' '` + payload + `'
`
	return stubTool(test, directory, "transcriber", body)
}

func TestReadAudioValidatesSegmentsAndMarksUncovered(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, windowPayload)
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindAudio || result.MIME != "audio/mpeg" {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if result.Locator != "clip.mp3#500-2500ms" {
		test.Fatalf("locator %q", result.Locator)
	}
	if len(result.Segments) != 2 || result.Segments[1].Text != "beta" || !result.Segments[1].Unclear {
		test.Fatalf("segments %v", result.Segments)
	}
	if !result.Partial {
		test.Fatalf("partial must be true")
	}
	joined := strings.Join(result.Unread, " | ")
	for _, expected := range []string{"0-500ms", "1000-2000ms", "2000-2500ms is unclear"} {
		if !strings.Contains(joined, expected) {
			test.Fatalf("unread %v missing %q", result.Unread, expected)
		}
	}
}

func TestReadAudioWindowFixtureInRange(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, `[{"start_ms":500,"end_ms":2500,"text":"inside","unclear":false}]`)
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{StartMS: 500, EndMS: 2500}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Locator != "clip.mp3#500-2500ms" {
		test.Fatalf("locator %q", result.Locator)
	}
	if !result.Partial {
		test.Fatalf("a bounded window read must stay partial")
	}
	joinedWindow := strings.Join(result.Unread, " | ")
	for _, expected := range []string{"0-500ms", "2500ms"} {
		if !strings.Contains(joinedWindow, expected) {
			test.Fatalf("unread %v missing %q", result.Unread, expected)
		}
	}
	argsRaw, err := os.ReadFile(filepath.Join(directory, "transcribe_args.txt"))
	if err != nil {
		test.Fatalf("read args file: %v", err)
	}
	if strings.TrimSpace(string(argsRaw)) != "500 2500" {
		test.Fatalf("transcribe args %q", string(argsRaw))
	}
}

func TestReadAudioRejectsOutOfRangeSegment(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, `[{"start_ms":6000,"end_ms":7000,"text":"outside","unclear":false}]`)
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{StartMS: 500, EndMS: 2500}, Options{TranscribeCommand: []string{filepath.Join(directory, "transcriber")}})
	expectPhase(test, err, "transcribe")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "outside the requested window") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadAudioRejectsZeroDurationAndUnsorted(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	command := filepath.Join(directory, "transcriber")
	installTranscribeStub(test, directory, `[{"start_ms":100,"end_ms":100,"text":"flat","unclear":false}]`)
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{command}})
	expectPhase(test, err, "transcribe")
	installTranscribeStub(test, directory, `[{"start_ms":3000,"end_ms":4000,"text":"late","unclear":false},{"start_ms":1000,"end_ms":2000,"text":"early","unclear":false}]`)
	_, err = Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{command}})
	expectPhase(test, err, "transcribe")
}

func TestReadAudioRejectsEmptyOutput(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, "[]")
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{filepath.Join(directory, "transcriber")}})
	expectPhase(test, err, "transcribe")
}

func TestReadVideoWithoutAnyStreamFailsBeforeTranscribe(test *testing.T) {
	directory := test.TempDir()
	frame := solidPNG(test, 2, 1, uniformColor)
	installVideoStubs(test, directory, frame, probeOutputs{audio: "printf ''", video: "printf ''"}, "")
	stubTool(test, directory, "transcriber", "touch \"${0%/*}/transcribe_called\"\n")
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "rec.mp4", []byte("0000ftypisomxxxx"))
	_, err := Read(context.Background(), full, Query{Transcribe: true}, Options{})
	if err == nil {
		test.Fatalf("expected an error for a streamless video")
	}
	if _, statErr := os.Stat(filepath.Join(directory, "transcribe_called")); statErr == nil {
		test.Fatalf("transcriber must not run when ffprobe sees no streams")
	}
}

func TestReadAudioRejectsEmptyTextWithoutUnclear(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, `[{"start_ms":0,"end_ms":900,"text":"","unclear":false}]`)
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{filepath.Join(directory, "transcriber")}})
	expectPhase(test, err, "transcribe")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "empty") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadAudioNonExecutableCommandHidesPath(test *testing.T) {
	directory := test.TempDir()
	writeFile(test, directory, "transcriber", []byte("#!/bin/sh\nexit 1\n"))
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{filepath.Join(directory, "transcriber")}})
	expectPhase(test, err, "transcribe")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || strings.Contains(mediaErr.Cause, directory) {
		test.Fatalf("cause leaks the command path: %q", mediaErr.Cause)
	}
}

func TestReadAudioWithoutCommandFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{})
	expectPhase(test, err, "transcribe")
}

func TestReadAudioTranscribeTimesOut(test *testing.T) {
	directory := test.TempDir()
	sleepy := stubTool(test, directory, "sleepy", "exec /bin/sleep 30\n")
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	started := time.Now()
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{sleepy}, Timeout: 250 * time.Millisecond})
	elapsed := time.Since(started)
	if elapsed > 15*time.Second {
		test.Fatalf("timeout not enforced, took %s", elapsed)
	}
	expectPhase(test, err, "transcribe")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "timed out") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadCommandStdoutOverrunCancelsPromptly(test *testing.T) {
	directory := test.TempDir()
	flooder := stubTool(test, directory, "flooder", "head -c 5000000 /dev/zero | tr '\\0' x\n")
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	started := time.Now()
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{flooder}, Timeout: 8 * time.Second})
	elapsed := time.Since(started)
	if elapsed > 7*time.Second {
		test.Fatalf("overrun did not cancel promptly, took %s", elapsed)
	}
	expectPhase(test, err, "transcribe")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "output exceeded") {
		test.Fatalf("cause %v", err)
	}
}

func TestReadCommandFailureCauseIsBoundedAndPathFree(test *testing.T) {
	directory := test.TempDir()
	stubTool(test, directory, "transcriber", "printf 'path=%s\n' \"$1\" >&2\nexit 5\n")
	full := writeFile(test, directory, "clip.mp3", []byte("ID3audiodata"))
	_, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{filepath.Join(directory, "transcriber")}})
	expectPhase(test, err, "transcribe")
	var mediaErr *Error
	if !errors.As(err, &mediaErr) {
		test.Fatalf("expected *Error, got %v", err)
	}
	if !strings.Contains(mediaErr.Cause, "exited with code 5") {
		test.Fatalf("cause %q", mediaErr.Cause)
	}
	if strings.Contains(mediaErr.Cause, directory) || strings.Contains(mediaErr.Cause, "path=") || strings.Contains(mediaErr.Cause, "\n") {
		test.Fatalf("cause leaks details: %q", mediaErr.Cause)
	}
}

type probeOutputs struct {
	audio string
	video string
}

func installVideoStubs(test *testing.T, directory string, frame []byte, probes probeOutputs, payload string) {
	test.Helper()
	writeFile(test, directory, "frame.png", frame)
	stubTool(test, directory, "ffmpeg", "echo \"$@\" > \"${0%/*}/ffmpeg_args.txt\"\ncat \"${0%/*}/frame.png\"\n")
	probeBody := `selection=""
prev=""
for argument in "$@"; do
  if [ "$prev" = "-select_streams" ]; then selection="$argument"; fi
  prev="$argument"
done
case "$selection" in
  a) ` + probes.audio + ` ;;
  v) ` + probes.video + ` ;;
esac
`
	stubTool(test, directory, "ffprobe", probeBody)
	if payload != "" {
		installTranscribeStub(test, directory, payload)
	}
}

func TestReadVideoFrameAlwaysPartialAndSampleLocator(test *testing.T) {
	directory := test.TempDir()
	frame := solidPNG(test, 2, 1, uniformColor)
	installVideoStubs(test, directory, frame, probeOutputs{audio: "printf ''", video: "printf '0\\n'"}, "")
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "rec.mp4", []byte("0000ftypisomxxxx"))
	result, err := Read(context.Background(), full, Query{StartMS: 1500}, Options{})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindVideo || result.MIME != mimePNG {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if result.Locator != "rec.mp4#sample@1500ms" {
		test.Fatalf("locator %q", result.Locator)
	}
	if !result.Partial {
		test.Fatalf("single frame read must be partial")
	}
	joined := strings.Join(result.Unread, " | ")
	for _, expected := range []string{"sample near 1500ms", "not inspected", "not transcribed"} {
		if !strings.Contains(joined, expected) {
			test.Fatalf("unread %v missing %q", result.Unread, expected)
		}
	}
	if !bytes.Equal(result.Data, frame) {
		test.Fatalf("frame bytes mismatch")
	}
	decoded, err := png.Decode(bytes.NewReader(result.Data))
	if err != nil {
		test.Fatalf("frame not a real png: %v", err)
	}
	if decoded.Bounds().Dx() != 2 {
		test.Fatalf("frame bounds %v", decoded.Bounds())
	}
	argsRaw, err := os.ReadFile(filepath.Join(directory, "ffmpeg_args.txt"))
	if err != nil {
		test.Fatalf("read ffmpeg args: %v", err)
	}
	if !strings.Contains(string(argsRaw), "1.500") || !strings.Contains(string(argsRaw), full) {
		test.Fatalf("ffmpeg args %q", string(argsRaw))
	}
}

func TestReadVideoTranscribesWhenRequested(test *testing.T) {
	directory := test.TempDir()
	frame := solidPNG(test, 2, 1, uniformColor)
	installVideoStubs(test, directory, frame, probeOutputs{audio: "printf '0\\n'", video: "printf '0\\n'"}, `[{"start_ms":1000,"end_ms":4000,"text":"seen operation","unclear":false}]`)
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "rec.mp4", []byte("0000ftypisomxxxx"))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{StartMS: 1000, Transcribe: true}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if !bytes.Equal(result.Data, frame) {
		test.Fatalf("frame not preserved")
	}
	if len(result.Segments) != 1 || result.Segments[0].Text != "seen operation" {
		test.Fatalf("segments %v", result.Segments)
	}
	if !result.Partial {
		test.Fatalf("video read must stay partial")
	}
	if !strings.Contains(strings.Join(result.Unread, " | "), "sample near 1000ms") {
		test.Fatalf("unread %v", result.Unread)
	}
}

func TestReadVideoKeepsFrameWithoutAudioTrack(test *testing.T) {
	directory := test.TempDir()
	frame := solidPNG(test, 2, 1, uniformColor)
	installVideoStubs(test, directory, frame, probeOutputs{audio: "printf ''", video: "printf '0\\n'"}, "")
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "rec.mp4", []byte("0000ftypisomxxxx"))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{StartMS: 0, Transcribe: true}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if !bytes.Equal(result.Data, frame) {
		test.Fatalf("frame not preserved")
	}
	joined := strings.Join(result.Unread, " | ")
	if !strings.Contains(joined, "no audio track") {
		test.Fatalf("unread %v", result.Unread)
	}
	if len(result.Segments) != 0 || !result.Partial {
		test.Fatalf("segments %v partial %v", result.Segments, result.Partial)
	}
}

func TestReadVideoKeepsFrameWhenTranscriptionFails(test *testing.T) {
	directory := test.TempDir()
	frame := solidPNG(test, 2, 1, uniformColor)
	installVideoStubs(test, directory, frame, probeOutputs{audio: "printf '0\\n'", video: "printf '0\\n'"}, "")
	stubTool(test, directory, "transcriber", "exit 4\n")
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "rec.mp4", []byte("0000ftypisomxxxx"))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{StartMS: 0, Transcribe: true}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if !bytes.Equal(result.Data, frame) {
		test.Fatalf("frame not preserved")
	}
	joined := strings.Join(result.Unread, " | ")
	if !strings.Contains(joined, "audio") || !strings.Contains(joined, "exited with code 4") {
		test.Fatalf("unread %v", result.Unread)
	}
}

func TestReadAudioOnlyWebMNotTreatedAsFramelessVideo(test *testing.T) {
	directory := test.TempDir()
	stubTool(test, directory, "ffmpeg", "exit 9\n")
	installVideoStubs(test, directory, nil, probeOutputs{audio: "printf '0\\n'", video: "printf ''"}, `[{"start_ms":0,"end_ms":1000,"text":"spoken","unclear":false}]`)
	test.Setenv("PATH", directory+":/usr/bin:/bin")
	full := writeFile(test, directory, "voice.webm", append([]byte{0x1a, 0x45, 0xdf, 0xa3}, []byte("webmdata")...))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{Transcribe: true}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindAudio || result.MIME != "audio/webm" {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if len(result.Segments) != 1 || result.Segments[0].Text != "spoken" {
		test.Fatalf("segments %v", result.Segments)
	}
	if result.Partial || len(result.Data) != 0 {
		test.Fatalf("partial=%v data=%d", result.Partial, len(result.Data))
	}
}

func TestReadMP4AudioDetectedByBrand(test *testing.T) {
	directory := test.TempDir()
	installTranscribeStub(test, directory, `[{"start_ms":0,"end_ms":800,"text":"hey","unclear":false}]`)
	full := writeFile(test, directory, "memo.m4a", []byte("0000ftypM4A mp42"))
	command := filepath.Join(directory, "transcriber")
	result, err := Read(context.Background(), full, Query{}, Options{TranscribeCommand: []string{command}})
	if err != nil {
		test.Fatalf("read: %v", err)
	}
	if result.Kind != KindAudio || result.MIME != "audio/mp4" {
		test.Fatalf("kind=%s mime=%s", result.Kind, result.MIME)
	}
	if len(result.Segments) != 1 || result.Segments[0].Text != "hey" {
		test.Fatalf("segments %v", result.Segments)
	}
}

func TestReadCanceledContextFails(test *testing.T) {
	directory := test.TempDir()
	full := writeFile(test, directory, "shot.png", solidPNG(test, 1, 1, uniformColor))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Read(ctx, full, Query{}, Options{})
	expectPhase(test, err, "prepare")
}

func TestReadRejectsInvalidQueries(test *testing.T) {
	cases := []struct {
		name  string
		query Query
	}{
		{"negative page", Query{Page: -1}},
		{"page window inverted", Query{Page: 3, EndPage: 1}},
		{"negative milliseconds", Query{StartMS: -1}},
		{"millisecond window inverted", Query{StartMS: 200, EndMS: 100}},
		{"zero region width", Query{Region: &Region{Width: 0, Height: 4}}},
		{"line window inverted", Query{StartLine: 4, EndLine: 2}},
		{"oversized sheet name", Query{Sheet: strings.Repeat("S", 600)}},
		{"oversized range text", Query{Range: strings.Repeat("A", 600)}},
		{"oversized line index", Query{EndLine: 2_000_000_000}},
	}
	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			full := writeFile(test, test.TempDir(), "any.bin", []byte("whatever"))
			_, err := Read(context.Background(), full, testCase.query, Options{})
			expectPhase(test, err, "query")
		})
	}
}

func TestReadRejectsFieldsUnsupportedForKind(test *testing.T) {
	cases := []struct {
		name     string
		fileName string
		content  []byte
		query    Query
	}{
		{"pages on image", "shot.png", solidPNG(test, 1, 1, uniformColor), Query{Page: 1}},
		{"region on pdf", "report.pdf", []byte("%PDF-1.4\nx"), Query{Region: &Region{Width: 1, Height: 1}}},
		{"region on audio", "memo.m4a", []byte("0000ftypM4A mp42"), Query{Region: &Region{Width: 1, Height: 1}}},
		{"time on text", "notes.txt", []byte("hello"), Query{StartMS: 5}},
		{"sheet on csv", "table.csv", []byte("a,b\n"), Query{Sheet: "Sheet1"}},
		{"lines on video", "rec.mp4", []byte("0000ftypisomxxxx"), Query{StartLine: 1}},
	}
	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			full := writeFile(test, test.TempDir(), testCase.fileName, testCase.content)
			_, err := Read(context.Background(), full, testCase.query, Options{})
			expectPhase(test, err, "query")
			var mediaErr *Error
			if !errors.As(err, &mediaErr) || !strings.Contains(mediaErr.Cause, "not supported") {
				test.Fatalf("cause %v", err)
			}
		})
	}
}
