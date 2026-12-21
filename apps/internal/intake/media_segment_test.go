package intake

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os/exec"
	"strconv"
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
		materialLocate{X: 500, Y: 0, W: 500, H: 1000}, nil)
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
	if _, err := readImageSegment(a, materialLocate{X: 1, Y: 1}, nil); err == nil {
		t.Fatal("缺 w/h 应报错")
	}
	if _, err := readImageSegment(a, materialLocate{X: -1, Y: 0, W: 10, H: 10}, nil); err == nil {
		t.Fatal("负坐标应报错")
	}
	if _, err := readImageSegment(Attachment{Data: []byte("not an image")}, materialLocate{X: 0, Y: 0, W: 10, H: 10}, nil); err == nil {
		t.Fatal("损坏图片应报错并说明未读范围")
	}
}

// decodeWAVSeconds 解码并验证 WAV 片段，返回实际时长（秒）。
// 音频验收必须证明片段真的可回听，并核对时间。
func decodeWAVSeconds(t *testing.T, data []byte) float64 {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return wavHeaderSeconds(t, data)
	}
	cmd := exec.Command("ffmpeg", "-v", "error", "-i", "pipe:0", "-f", "null", "-progress", "pipe:1", "-")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("片段不是可回听的音频: %v", err)
	}
	var best float64
	found := false
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "out_time_us=") {
			continue
		}
		v := strings.TrimPrefix(line, "out_time_us=")
		if v == "N/A" {
			continue
		}
		us, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || us < 0 {
			t.Fatalf("无法解析片段时长: %q", line)
		}
		best, found = float64(us)/1e6, true
	}
	if !found {
		return wavHeaderSeconds(t, data)
	}
	return best
}

// wavHeaderSeconds 纯 Go 解析 WAV 头时长，供无 ffmpeg 环境下的核对。
func wavHeaderSeconds(t *testing.T, data []byte) float64 {
	t.Helper()
	d, err := wavDuration(data)
	if err != nil {
		t.Fatalf("片段 WAV 头无法解析: %v", err)
	}
	return d
}

func TestReadAudioSegmentReturnsPlayableSegment(t *testing.T) {
	mediaToolAvailable(t)
	r, err := readAudioSegment(Attachment{Name: "a.wav", ContentType: "audio/wav", Data: wavBytes(t, 2)},
		materialLocate{Start: ptr(0.5), End: ptr(1.5)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Audio) != 1 || r.Audio[0].Mime != "audio/wav" {
		t.Fatalf("应返回可回听音频片段: %+v", r)
	}
	if got := decodeWAVSeconds(t, r.Audio[0].Data); got < 0.9 || got > 1.1 {
		t.Fatalf("片段实际时长 = %.2f, 期望约 1.00", got)
	}
	if !strings.Contains(r.Covered, "已解码 0.50–1.50") || !strings.Contains(r.Covered, "总时长 2.00") {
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
	r, err := readAudioSegment(Attachment{ContentType: "audio/wav", Data: wavBytes(t, 1)}, materialLocate{Start: ptr(3), End: ptr(5)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Audio) != 0 || len(r.Gaps) == 0 || !strings.Contains(strings.Join(r.Gaps, ";"), "超出时长") {
		t.Fatalf("超范围应记缺口且不返回片段: %+v", r)
	}
	if strings.Contains(r.Covered, "已返回") {
		t.Fatalf("无片段时不应声称覆盖: %q", r.Covered)
	}
	// 终点超出实际末尾：返回前缀片段并如实记缺口。
	r, err = readAudioSegment(Attachment{ContentType: "audio/wav", Data: wavBytes(t, 2)}, materialLocate{Start: ptr(1), End: ptr(5)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Audio) != 1 {
		t.Fatalf("前缀应作为片段返回: %+v", r)
	}
	if !strings.Contains(strings.Join(r.Gaps, ";"), "超出") {
		t.Fatalf("终点超出应记缺口: %+v", r.Gaps)
	}
	if _, err := readAudioSegment(Attachment{ContentType: "audio/wav", Data: []byte("broken")}, materialLocate{Start: ptr(0)}, nil); err != nil {
		t.Fatalf("部分可读场景不应整件失败: %v", err)
	}
	if _, err := readAudioSegment(Attachment{}, materialLocate{}, nil); err == nil {
		t.Fatal("缺 start 应报错")
	}
}

func TestReadVideoSegmentExtractsFrameNearTime(t *testing.T) {
	mediaToolAvailable(t)
	src := testVideoMP4(t)
	r, err := readVideoSegment(Attachment{Name: "rec.webm", ContentType: "video/webm", Data: src}, materialLocate{Start: ptr(0.5), End: ptr(1.5)}, nil)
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
	// 无音轨样例：如实记缺口，不声称音频覆盖。
	if !strings.Contains(strings.Join(r.Gaps, ";"), "没有音轨") {
		t.Fatalf("无音轨应记缺口: %+v", r.Gaps)
	}
	if strings.Contains(r.Covered, "音轨") || strings.Contains(r.Covered, "音频") {
		t.Fatalf("无音轨不应声称音频覆盖: %q", r.Covered)
	}
}

func TestReadVideoSegmentReturnsAudioTrackWindow(t *testing.T) {
	mediaToolAvailable(t)
	// 合成含音轨样例（testsrc + sine，非真实录屏），matroska 管道输出。
	cmd := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=duration=3:size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest",
		"-f", "matroska", "pipe:1")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("无法生成含音轨样例: %v", err)
	}
	a := Attachment{Name: "screen.mkv", ContentType: "video/webm", Data: out}
	r, err := readVideoSegment(a, materialLocate{Start: ptr(1), End: ptr(2)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Images) != 1 {
		t.Fatalf("应有 1 帧: %+v", r)
	}
	if len(r.Audio) != 1 || r.Audio[0].Mime != "audio/wav" {
		t.Fatalf("应返回可回听音轨片段: %+v", r)
	}
	if got := decodeWAVSeconds(t, r.Audio[0].Data); got < 0.9 || got > 1.1 {
		t.Fatalf("音轨片段实际时长 = %.2f, 期望约 1.00", got)
	}
	if !strings.Contains(r.Covered, "1 帧画面") || !strings.Contains(r.Covered, "1.00–2.00 秒音轨") {
		t.Fatalf("覆盖应同时计帧与音轨: %q", r.Covered)
	}
}

func TestReadVideoSegmentBrokenInputStaysPartial(t *testing.T) {
	mediaToolAvailable(t)
	r, err := readVideoSegment(Attachment{ContentType: "video/mp4", Data: []byte("broken")}, materialLocate{Start: ptr(1)}, nil)
	if err != nil {
		t.Fatalf("取帧失败不应整件失败: %v", err)
	}
	if len(r.Images) != 0 || len(r.Gaps) == 0 {
		t.Fatalf("应留缺口不伪造帧: %+v", r)
	}
	if strings.Contains(r.Covered, "已返回") || !strings.Contains(r.Covered, "覆盖为空") {
		t.Fatalf("取帧失败不应声称覆盖: %q", r.Covered)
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

// TestResolveAudioWindowOmittedEndBoundedToEnd 覆盖统一的有界到末尾窗口。
func TestResolveAudioWindowOmittedEndBoundedToEnd(t *testing.T) {
	end, capped, gaps := resolveAudioWindow(1, nil, 3, true)
	if end != 3 || capped || len(gaps) != 0 {
		t.Fatalf("省略 end 应到材料末尾: end=%v capped=%v gaps=%v", end, capped, gaps)
	}
	end, capped, _ = resolveAudioWindow(10, nil, 300, true)
	if end != 130 || !capped {
		t.Fatalf("省略 end 应受单次上限约束: end=%v capped=%v", end, capped)
	}
	end, capped, _ = resolveAudioWindow(2, nil, 0, false)
	if end != 122 || capped {
		t.Fatalf("时长未知且省略 end 应给有界窗口: end=%v", end)
	}
	end, _, gaps = resolveAudioWindow(1, f32(2), 3, true)
	if end != 2 || len(gaps) != 0 {
		t.Fatalf("end 大于 start 时应按请求: end=%v gaps=%v", end, gaps)
	}
	end, _, gaps = resolveAudioWindow(1, f32(9), 3, true)
	if end != 3 || !strings.Contains(strings.Join(gaps, ";"), "截断") {
		t.Fatalf("终点超出末尾应截断并记缺口: end=%v gaps=%v", end, gaps)
	}
	end, _, gaps = resolveAudioWindow(5, nil, 3, true)
	if end != 5 || !strings.Contains(strings.Join(gaps, ";"), "超出时长") {
		t.Fatalf("起点超出末尾应记缺口: end=%v gaps=%v", end, gaps)
	}
}

// TestReadAudioSegmentOmittedEndReturnsBoundedTail 省略 end 时返回从
// start 到材料末尾的实际片段，并明确模型未读与人工回听。
func TestReadAudioSegmentOmittedEndReturnsBoundedTail(t *testing.T) {
	mediaToolAvailable(t)
	r, err := readAudioSegment(Attachment{Name: "a.wav", ContentType: "audio/wav", Data: wavBytes(t, 2)},
		materialLocate{Start: f32(1.5)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Audio) != 1 {
		t.Fatalf("省略 end 应返回有界到末尾的片段: %+v", r)
	}
	if got := decodeWAVSeconds(t, r.Audio[0].Data); got < 0.4 || got > 0.6 {
		t.Fatalf("片段时长 = %.2f, 期望约 0.50", got)
	}
	notes := strings.Join(r.Notes, ";")
	if !strings.Contains(notes, "模型没有音频输入") || !strings.Contains(notes, "模型未读") || !strings.Contains(notes, "人工可回听") {
		t.Fatalf("应区分解码、模型已读与人工回听: %q", notes)
	}
	// 起点超出末尾：无片段，未听范围如实说明。
	r, err = readAudioSegment(Attachment{ContentType: "audio/wav", Data: wavBytes(t, 1)}, materialLocate{Start: f32(3)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Audio) != 0 || !strings.Contains(strings.Join(r.Notes, ";"), "未听范围") {
		t.Fatalf("超范围应说明未听范围: %+v", r)
	}
}

// TestReadVideoSegmentOmittedEndBoundedAudio 省略 end 时录屏与语音统一：
// 帧加有界到末尾的音轨窗口。
func TestReadVideoSegmentOmittedEndBoundedAudio(t *testing.T) {
	mediaToolAvailable(t)
	cmd := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=duration=3:size=160x120:rate=10",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest",
		"-f", "matroska", "pipe:1")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("无法生成含音轨样例: %v", err)
	}
	r, err := readVideoSegment(Attachment{Name: "screen.mkv", ContentType: "video/webm", Data: out}, materialLocate{Start: f32(1)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Images) != 1 || len(r.Audio) != 1 {
		t.Fatalf("省略 end 应返回帧与有界音轨: %+v", r)
	}
	if got := decodeWAVSeconds(t, r.Audio[0].Data); got < 1.9 || got > 2.1 {
		t.Fatalf("有界音轨时长 = %.2f, 期望约 2.00", got)
	}
	if !strings.Contains(r.Covered, "音轨") {
		t.Fatalf("有界音轨应计入覆盖: %q", r.Covered)
	}
}
