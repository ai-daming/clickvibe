package intake

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os/exec"
	"strings"
	"testing"
)

func mediaToolAvailable(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe 不可用")
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg 不可用")
	}
}

func mustPNG(t *testing.T, w, h int, paint func(x, y int) color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, paint(x, y))
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func wavBytes(t *testing.T, seconds float64) []byte {
	t.Helper()
	const rate = 8000
	n := int(seconds * rate)
	b := &bytes.Buffer{}
	b.WriteString("RIFF")
	chunkSize := 36 + n*2
	binary.Write(b, binary.LittleEndian, uint32(chunkSize))
	b.WriteString("WAVE")
	b.WriteString("fmt ")
	binary.Write(b, binary.LittleEndian, uint32(16))
	binary.Write(b, binary.LittleEndian, uint16(1))
	binary.Write(b, binary.LittleEndian, uint16(1))
	binary.Write(b, binary.LittleEndian, uint32(rate))
	binary.Write(b, binary.LittleEndian, uint32(rate*2))
	binary.Write(b, binary.LittleEndian, uint16(2))
	binary.Write(b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	binary.Write(b, binary.LittleEndian, uint32(n*2))
	for i := 0; i < n; i++ {
		binary.Write(b, binary.LittleEndian, int16(i%32767))
	}
	return b.Bytes()
}

func TestReadImageSegmentCropsRegion(t *testing.T) {
	data := mustPNG(t, 200, 100, func(x, y int) color.Color {
		if x < 100 {
			return color.RGBA{255, 0, 0, 255}
		}
		return color.RGBA{0, 0, 255, 255}
	})
	r, err := readImageSegment(Attachment{Name: "shot.png", ContentType: "image/png", Data: data},
		materialLocate{X: 500, Y: 0, W: 500, H: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Images) != 1 || r.Images[0].Mime != "image/png" {
		t.Fatalf("缺少片段图: %+v", r)
	}
	img, err := png.Decode(bytes.NewReader(r.Images[0].Data))
	if err != nil {
		t.Fatalf("片段图无法解码: %v", err)
	}
	if got := img.Bounds().Dx(); got != 100 {
		t.Fatalf("裁剪宽度 = %d, 期望 100", got)
	}
	if c := img.At(0, 0); !strings.HasPrefix(string(r.Covered), "区域") || c == (color.RGBA{255, 0, 0, 255}) {
		t.Fatalf("覆盖说明或裁剪内容不对: covered=%q color=%v", r.Covered, c)
	}
}

func TestReadImageSegmentRejectsInvalidAndBroken(t *testing.T) {
	a := Attachment{Name: "shot.png", ContentType: "image/png", Data: mustPNG(t, 10, 10, func(int, int) color.Color { return color.Black })}
	if _, err := readImageSegment(a, materialLocate{X: 1, Y: 1}); err == nil {
		t.Fatal("缺 w/h 应报错")
	}
	if _, err := readImageSegment(a, materialLocate{X: -1, Y: 0, W: 10, H: 10}); err == nil {
		t.Fatal("负坐标应报错")
	}
	if _, err := readImageSegment(Attachment{Data: []byte("not an image")}, materialLocate{X: 0, Y: 0, W: 10, H: 10}); err == nil {
		t.Fatal("损坏图片应报错并说明未读范围")
	}
}

func TestReadAudioSegmentReportsCoverageAndTranscriptionGap(t *testing.T) {
	mediaToolAvailable(t)
	r, err := readAudioSegment(Attachment{Name: "a.wav", ContentType: "audio/wav", Data: wavBytes(t, 2)},
		materialLocate{Start: ptr(0.5), End: ptr(1.5)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Covered, "0.50–1.50") || !strings.Contains(r.Covered, "总时长 2.00") {
		t.Fatalf("覆盖说明不对: %q", r.Covered)
	}
	var hasGap bool
	for _, g := range r.Gaps {
		if strings.Contains(g, "无语音转写能力") {
			hasGap = true
		}
	}
	if !hasGap || r.Text != "" {
		t.Fatalf("应如实说明无转写: %+v", r)
	}
}

func TestReadAudioSegmentOutOfRangeAndBroken(t *testing.T) {
	mediaToolAvailable(t)
	r, err := readAudioSegment(Attachment{ContentType: "audio/wav", Data: wavBytes(t, 1)}, materialLocate{Start: ptr(3), End: ptr(5)})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Gaps) == 0 || !strings.Contains(strings.Join(r.Gaps, ";"), "超出时长") {
		t.Fatalf("超出范围应记缺口: %+v", r.Gaps)
	}
	if _, err := readAudioSegment(Attachment{ContentType: "audio/wav", Data: []byte("broken")}, materialLocate{Start: ptr(0)}); err != nil {
		t.Fatalf("部分可读场景不应整件失败: %v", err)
	}
	if _, err := readAudioSegment(Attachment{}, materialLocate{}); err == nil {
		t.Fatal("缺 start 应报错")
	}
}

func TestReadVideoSegmentExtractsFrameNearTime(t *testing.T) {
	mediaToolAvailable(t)
	src := testVideoMP4(t)
	r, err := readVideoSegment(Attachment{Name: "rec.webm", ContentType: "video/webm", Data: src}, materialLocate{Start: ptr(0.5), End: ptr(1.5)})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Images) != 1 {
		t.Fatalf("应有 1 帧: %+v", r)
	}
	if _, err := png.Decode(bytes.NewReader(r.Images[0].Data)); err != nil {
		t.Fatalf("帧不是合法 PNG: %v", err)
	}
	if !strings.Contains(strings.Join(r.Notes, ";"), "采样范围") {
		t.Fatalf("应说明采样范围: %+v", r.Notes)
	}
}

func TestReadVideoSegmentBrokenInputStaysPartial(t *testing.T) {
	mediaToolAvailable(t)
	r, err := readVideoSegment(Attachment{ContentType: "video/mp4", Data: []byte("broken")}, materialLocate{Start: ptr(1)})
	if err != nil {
		t.Fatalf("取帧失败不应整件失败: %v", err)
	}
	if len(r.Images) != 0 || len(r.Gaps) == 0 {
		t.Fatalf("应留缺口不伪造帧: %+v", r)
	}
}

// testVideoMP4 用 ffmpeg 生成 2 秒合成录屏样例（testsrc，非真实录屏），
// 管道输出使用 matroska（mp4 muxer 不支持不可寻址输出）。
func testVideoMP4(t *testing.T) []byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=2:size=160x120:rate=10",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-f", "matroska", "pipe:1")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("无法生成合成视频样例: %v", err)
	}
	return out
}

func ptr(f float64) *float64 { return &f }
