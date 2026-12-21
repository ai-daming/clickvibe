package intake

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// mediaSegmentVersion 用于派生复用缓存；修改解析逻辑时递增。
const mediaSegmentVersion = "media-2"

// mediaReadTimeout 限制单件片段解析的外部命令耗时。
const mediaReadTimeout = 10 * time.Second

func init() {
	materialSegment["image"] = segmentReader{Version: mediaSegmentVersion, Read: readImageSegment}
	materialSegment["audio"] = segmentReader{Version: mediaSegmentVersion, Read: readAudioSegment}
	materialSegment["video"] = segmentReader{Version: mediaSegmentVersion, Read: readVideoSegment}
}

// readImageSegment 按 0–1000 归一化区域裁剪图片，返回 PNG 片段。
// 识字不全回看原图走不带 locate 的既有路径，不经过这里。
func readImageSegment(a Attachment, l materialLocate) (locateResult, error) {
	if l.W <= 0 || l.H <= 0 {
		return locateResult{}, errors.New("图片区域需要 x、y、w、h（0–1000 归一化，w/h 必填）")
	}
	if l.X < 0 || l.Y < 0 || l.X > 1000 || l.Y > 1000 {
		return locateResult{}, errors.New("图片区域坐标超出 0–1000 归一化范围")
	}
	src, _, err := image.Decode(bytes.NewReader(a.Data))
	if err != nil {
		return locateResult{}, fmt.Errorf("图片无法解码，未读任何区域：%v", err)
	}
	b := src.Bounds()
	sub, ok := src.(interface {
		SubImage(r image.Rectangle) image.Image
	})
	if !ok {
		return locateResult{}, errors.New("图片格式不支持区域裁剪，未读任何区域，可去掉 locate 回看原件")
	}
	x0 := b.Min.X + mulDiv(l.X, b.Dx())
	y0 := b.Min.Y + mulDiv(l.Y, b.Dy())
	x1 := b.Min.X + mulDiv(clamp1000(l.X+l.W), b.Dx())
	y1 := b.Min.Y + mulDiv(clamp1000(l.Y+l.H), b.Dy())
	x1, y1 = maxInt(x0+1, x1), maxInt(y0+1, y1)
	var out bytes.Buffer
	if err := png.Encode(&out, sub.SubImage(image.Rect(x0, y0, x1, y1))); err != nil {
		return locateResult{}, fmt.Errorf("区域片段编码失败，未读任何区域：%v", err)
	}
	r := locateResult{
		Covered: fmt.Sprintf("区域 (%d,%d,%d,%d)/1000，对应像素 %dx%d，原图 %dx%d，仅观察图像，未做识别推断",
			l.X, l.Y, l.W, l.H, x1-x0, y1-y0, b.Dx(), b.Dy()),
		Images: []locateImage{{Data: out.Bytes(), Mime: "image/png",
			Note: fmt.Sprintf("《%s》区域 (%d,%d,%d,%d)/1000 裁剪", a.Name, l.X, l.Y, l.W, l.H)}},
	}
	if l.X+l.W > 1000 || l.Y+l.H > 1000 {
		r.Gaps = append(r.Gaps, "请求区域超出图像边界，已按边界裁剪，超出部分不存在")
	}
	return r, nil
}

func mulDiv(v, total int) int { return v * total / 1000 }
func clamp1000(v int) int {
	if v > 1000 {
		return 1000
	}
	return v
}
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// readAudioSegment 汇报实际可读的时间范围。进程内不做语音转写，
// 需要语音内容时模型可去掉 locate 回听原件。
func readAudioSegment(a Attachment, l materialLocate) (locateResult, error) {
	if l.Start == nil {
		return locateResult{}, errors.New("音频定位需要 start（秒），end 省略表示到材料末尾")
	}
	r := locateResult{}
	start := *l.Start
	if start < 0 {
		start = 0
	}
	end := start
	if l.End != nil && *l.End > start {
		end = *l.End
	}
	dur, durNote, err := mediaDuration(a)
	if err != nil {
		// 管道输入不可寻址（如 ogg/opus）：顺序解码并从 -progress 读出
		// 实际解码时长，验证前缀可读范围，超出实际末尾的请求如实记缺口。
		if end > 0 {
			if dec, ok := audioDecodeDuration(a, end); ok {
				err = nil
				coveredEnd := end
				if dec < end {
					coveredEnd = dec
					r.Gaps = append(r.Gaps, fmt.Sprintf("请求范围 %.2f–%.2f 秒超出实际可解码末尾 %.2f 秒，超出部分无内容", start, end, dec))
				}
				r.Covered = fmt.Sprintf("顺序解码验证 %.2f–%.2f 秒可读（容器时长未知，管道不可寻址，未单独读取 0–%.2f 秒）", 0.0, coveredEnd, start)
				if start > 0 {
					r.Gaps = append(r.Gaps, fmt.Sprintf("请求起点 %.2f 秒无法跳转，实际验证覆盖从 0 秒到 %.2f 秒", start, coveredEnd))
				}
			} else {
				r.Gaps = append(r.Gaps, fmt.Sprintf("无法在进程内解码该音频，未读时间范围 %.2f–%.2f 秒，请回听会话原件（%s）", start, end, durNote))
			}
		}
	}
	if err == nil && dur >= 0 {
		if start > dur {
			r.Gaps = append(r.Gaps, fmt.Sprintf("请求范围 %.2f–%.2f 秒超出时长 %.2f 秒，该范围无内容", start, end, dur))
		}
		if end > dur {
			end = dur
			r.Gaps = append(r.Gaps, "请求终点超出音频时长，已按实际末尾截断")
		}
		r.Covered = fmt.Sprintf("时间 %.2f–%.2f 秒（总时长 %.2f 秒），仅确认该范围可解码，未转写语音", start, end, dur)
	}
	r.Gaps = append(r.Gaps, "无语音转写能力：本读取不产出文字，语音内容需回听会话原件")
	r.Notes = append(r.Notes, "以上为解码能力说明，不是对语音内容的观察或推断")
	return r, nil
}

// audioDecodeDuration 顺序解码至多 bound 秒，返回实际解码时长（秒）。
// 供管道输入不可寻址时验证前缀可读范围；解码失败返回 false。
func audioDecodeDuration(a Attachment, bound float64) (float64, bool) {
	args := []string{"-v", "error", "-i", "pipe:0", "-t", strconv.FormatFloat(bound, 'f', 2, 64),
		"-vn", "-f", "null", "-", "-progress", "pipe:1"}
	out, err := mediaCommand("ffmpeg", a, args)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "out_time_us=") {
			if us, perr := strconv.ParseInt(strings.TrimPrefix(line, "out_time_us="), 10, 64); perr == nil && us >= 0 {
				return float64(us) / 1e6, true
			}
		}
	}
	return 0, false
}

// readVideoSegment 取指定时间附近一帧关键帧，并汇报窗口内音频的可读性。
// 采样范围（一帧 + 音频窗口）写入覆盖与说明，观察与推断分开。
func readVideoSegment(a Attachment, l materialLocate) (locateResult, error) {
	at := 0.0
	if l.Start != nil {
		at = *l.Start
	}
	if at < 0 {
		at = 0
	}
	r := locateResult{}
	frame, err := videoFrame(a, at)
	if err != nil {
		r.Gaps = append(r.Gaps, fmt.Sprintf("无法在进程内取帧，未读 %.2f 秒附近的画面，请回放会话原件（%v）", at, err))
	} else {
		r.Images = append(r.Images, locateImage{Data: frame, Mime: "image/png",
			Note: fmt.Sprintf("《%s》%.2f 秒附近的单帧画面", a.Name, at)})
		r.Notes = append(r.Notes, fmt.Sprintf("采样范围：仅 %.2f 秒处的 1 帧，帧之间的画面未观察", at))
	}
	dur, durNote, derr := mediaDuration(a)
	if derr == nil {
		r.Notes = append(r.Notes, fmt.Sprintf("视频总时长 %.2f 秒", dur))
	} else {
		r.Notes = append(r.Notes, "总时长未知（"+durNote+"）")
	}
	if l.End != nil && *l.End > at {
		r.Notes = append(r.Notes, fmt.Sprintf("音频窗口 %.2f–%.2f 秒仅确认可解码范围，未转写语音", at, *l.End))
		r.Gaps = append(r.Gaps, "无语音转写能力：窗口内语音内容需回听会话原件")
	} else {
		r.Gaps = append(r.Gaps, fmt.Sprintf("未指定 end：仅读取 %.2f 秒附近关键帧，窗口内语音未单独读取", at))
	}
	r.Covered = fmt.Sprintf("%.2f 秒附近 1 帧画面%s", at, audioWindowText(l))
	return r, nil
}

func audioWindowText(l materialLocate) string {
	if l.End != nil && l.Start != nil && *l.End > *l.Start {
		return fmt.Sprintf("，音频窗口 %.2f–%.2f 秒", *l.Start, *l.End)
	}
	return ""
}

// mediaDuration 用 ffprobe 读取媒体时长（秒），失败时返回脱敏的简短原因。
func mediaDuration(a Attachment) (float64, string, error) {
	args := []string{"-show_entries", "format=duration", "-of", "default=nw=1:nk=1"}
	if f := mediaInputFormat(a.ContentType); f != "" {
		args = append(args, "-f", f)
	}
	args = append(args, "-i", "pipe:0")
	out, err := mediaCommand("ffprobe", a, args)
	if err == nil {
		if s := strings.TrimSpace(string(out)); s != "" && s != "N/A" {
			if d, perr := strconv.ParseFloat(s, 64); perr == nil && d >= 0 {
				return d, "", nil
			}
		}
		err = errors.New("ffprobe 未返回时长")
	}
	// 管道输入下 ffprobe 常拿不到容器时长，WAV 直接按头解析。
	if d, werr := wavDuration(a.Data); werr == nil {
		return d, "", nil
	}
	return -1, mediaFailReason(err, "ffprobe"), errors.New("duration unavailable")
}

// wavDuration 解析 PCM WAV 头计算时长，供管道读取时兜底。
func wavDuration(data []byte) (float64, error) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, errors.New("not RIFF/WAVE")
	}
	var byteRate uint32
	hasFmt, hasData := false, false
	dataSize := uint32(0)
	for pos := 12; pos+8 <= len(data); {
		id := string(data[pos : pos+4])
		size := binary.LittleEndian.Uint32(data[pos+4 : pos+8])
		body := pos + 8
		if id == "fmt " && body+16 <= len(data) {
			format := binary.LittleEndian.Uint16(data[body : body+2])
			if format != 1 {
				return 0, errors.New("非 PCM WAV")
			}
			byteRate = binary.LittleEndian.Uint32(data[body+8 : body+12])
			hasFmt = true
		}
		if id == "data" {
			dataSize = size
			if body+int(size) > len(data) && len(data) > body {
				dataSize = uint32(len(data) - body)
			}
			hasData = true
			break
		}
		pos = body + int(size)
		if size%2 == 1 {
			pos++ // RIFF 块按 2 字节对齐
		}
	}
	if !hasFmt || !hasData || byteRate == 0 {
		return 0, errors.New("WAV 头不完整")
	}
	return float64(dataSize) / float64(byteRate), nil
}

// videoFrame 用 ffmpeg 抽取 at 秒附近的一帧，编码为 PNG。
func videoFrame(a Attachment, at float64) ([]byte, error) {
	args := []string{"-i", "pipe:0", "-ss", strconv.FormatFloat(at, 'f', 2, 64), "-frames:v", "1",
		"-f", "image2", "-c:v", "png", "pipe:1"}
	if f := mediaInputFormat(a.ContentType); f != "" {
		args = append([]string{"-f", f}, args...)
	}
	out, err := mediaCommand("ffmpeg", a, args)
	if err != nil {
		return nil, errors.New(mediaFailReason(err, "ffmpeg"))
	}
	if len(out) == 0 {
		return nil, errors.New("该时间点未取到帧，可能在材料末尾之外")
	}
	return out, nil
}

// mediaCommand 带界运行外部媒体命令：stdin 传原件字节，超时由 context 限定。
func mediaCommand(tool string, a Attachment, args []string) ([]byte, error) {
	if len(a.Data) == 0 {
		return nil, errors.New("材料内容为空")
	}
	ctx, cancel := context.WithTimeout(context.Background(), mediaReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Stdin = bytes.NewReader(a.Data)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// mediaInputFormat 依据 ContentType 给出输入格式提示；空串表示自动探测。
func mediaInputFormat(ct string) string {
	// 返回空串表示让 ffprobe/ffmpeg 自动探测，调用方需省略 -f 参数。
	switch ct {
	case "video/mp4":
		return "mp4"
	case "video/webm":
		return "matroska"
	case "video/quicktime":
		return "mov"
	case "audio/wav", "audio/x-wav":
		return "wav"
	case "audio/mpeg":
		return "mp3"
	case "audio/ogg":
		return "ogg"
	default:
		return ""
	}
}

// mediaFailReason 提取外部命令失败的简短脱敏原因，保留末尾原因行，不带栈。
func mediaFailReason(err error, tool string) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		lines := strings.Split(strings.TrimSpace(string(ee.Stderr)), "\n")
		if msg := strings.TrimSpace(lines[len(lines)-1]); msg != "" {
			return tool + " 读取失败：" + msg
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return tool + " 读取超时，未读范围未知"
	}
	return tool + " 读取失败：" + err.Error()
}
