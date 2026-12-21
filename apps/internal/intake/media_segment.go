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
const mediaSegmentVersion = "media-5"

// mediaReadTimeout 限制单件片段解析的外部命令耗时。
const mediaReadTimeout = 10 * time.Second

// audioSegmentMaxSeconds 限制一次返回的音频片段长度，避免整件解码。
const audioSegmentMaxSeconds = 120

func init() {
	registerMediaReaders("")
}

// registerMediaReaders 按读取器版本注册片段读取器。转写后端配置非空时
// 以「基础版本/后端版本」注册音频与录屏读取器，使派生缓存键随后端变更：
// 更换后端即重算，旧版本派生结果按旧键保留。
func registerMediaReaders(versionSuffix string) {
	v := mediaSegmentVersion + versionSuffix
	materialSegment["image"] = segmentReader{Version: mediaSegmentVersion, Read: readImageSegment}
	materialSegment["audio"] = segmentReader{Version: v, Read: readAudioSegment}
	materialSegment["video"] = segmentReader{Version: v, Read: readVideoSegment}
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

// readAudioSegment 解码并验证请求范围内实际可读的有界 WAV 音频片段。
// 覆盖仅计成功返回的片段；解码失败、越界与转写能力缺口如实记入 Gaps。
// 片段不进入模型上下文：模型没有音频输入，未读范围在 Notes 里如实说明，
// 人工回听可用 cv_attach 按相同时间截取片段或回听会话原件。
func readAudioSegment(a Attachment, l materialLocate) (locateResult, error) {
	if l.Start == nil {
		return locateResult{}, errors.New("音频定位需要 start（秒），end 省略表示有界到材料末尾")
	}
	r := locateResult{}
	start := *l.Start
	if start < 0 {
		start = 0
	}
	dur, durNote, derr := mediaDuration(a)
	end, capped, gaps := resolveAudioWindow(start, l.End, dur, derr == nil)
	r.Gaps = append(r.Gaps, gaps...)
	coveredEnd := start
	var wavBytes []byte
	if end > start {
		reqEnd := end
		wav, err := extractAudioSegment(a, start, end)
		if err != nil {
			r.Gaps = append(r.Gaps, fmt.Sprintf("无法解码 %.2f–%.2f 秒音频，未返回任何片段，请回听会话原件（%v）", start, reqEnd, err))
		} else {
			wavBytes = wav
			got, _ := wavDuration(wav)
			coveredEnd = start + got
			if coveredEnd < end-0.01 {
				r.Gaps = append(r.Gaps, fmt.Sprintf("实际可解码末尾 %.2f 秒，请求范围 %.2f–%.2f 秒的超出部分无内容", coveredEnd, coveredEnd, reqEnd))
			}
			if capped {
				r.Gaps = append(r.Gaps, "end 省略或范围过长：剩余部分需再次请求")
			}
			r.Audio = append(r.Audio, locateAudio{Data: wav, Mime: "audio/wav", Start: start, End: coveredEnd,
				Note: fmt.Sprintf("《%s》%.2f–%.2f 秒音频片段", a.Name, start, coveredEnd)})
			covered := fmt.Sprintf("已解码 %.2f–%.2f 秒 WAV 音频片段（%.2f 秒）", start, coveredEnd, got)
			if derr == nil {
				covered += fmt.Sprintf("，总时长 %.2f 秒", dur)
			}
			r.Covered = covered
		}
	}
	if derr != nil {
		r.Notes = append(r.Notes, "总时长未知（"+durNote+"）")
	}
	r.Notes = append(r.Notes, audioUnreadNote(start, coveredEnd))
	if coveredEnd > start {
		transcribeSegment(speechTranscriberConfigured, wavBytes, start, coveredEnd, &r)
	} else {
		r.Gaps = append(r.Gaps, "无语音转写能力：本读取不产出文字，语音内容以回听为准，不伪造内容")
	}
	return r, nil
}

// audioUnreadNote 区分解码、模型已读与人工可回听：解码成功只证明片段
// 字节有效；模型没有音频输入，该范围模型未读；人工可按范围回听。
func audioUnreadNote(start, end float64) string {
	if end <= start {
		return fmt.Sprintf("模型没有音频输入：%.2f 秒之后未返回任何片段，未听范围为请求的全部剩余部分；人工可回听会话原件", start)
	}
	return fmt.Sprintf("模型没有音频输入：%.2f–%.2f 秒片段仅完成解码验证，模型未读；人工可回听该范围（cv_attach 传 source_id、start、end，或回听会话原件）", start, end)
}

// resolveAudioWindow 依据请求与实际时长确定解码窗口 [start, end)：end
// 省略时与语音统一采用有界到末尾——到材料末尾且不超过单次上限；时长
// 未知时按单次上限给出有界窗口，超出部分由解码尾部如实报告。返回窗口
// 终点、是否触及单次上限与需要先行记入的缺口。
func resolveAudioWindow(start float64, req *float64, dur float64, durKnown bool) (float64, bool, []string) {
	end := start
	omitted := req == nil
	if !omitted && *req > start {
		end = *req
	}
	var gaps []string
	if durKnown {
		if start > dur {
			return start, false, []string{fmt.Sprintf("请求起点 %.2f 秒超出时长 %.2f 秒，该范围无内容", start, dur)}
		}
		if omitted && end < dur {
			end = dur
		} else if end > dur {
			end = dur
			if !omitted {
				gaps = append(gaps, "请求终点超出音频时长，已按实际末尾截断")
			}
		}
	}
	if e, tr := clampAudioWindow(start, end); tr {
		end = e
		if omitted {
			gaps = append(gaps, fmt.Sprintf("end 省略：按有界到末尾返回 %.2f–%.2f 秒，单次片段上限 %d 秒，剩余部分需再次请求", start, end, audioSegmentMaxSeconds))
		} else {
			gaps = append(gaps, fmt.Sprintf("单次片段上限 %d 秒，已按 %.2f–%.2f 秒返回，剩余部分需再次请求", audioSegmentMaxSeconds, start, end))
		}
		return end, true, gaps
	}
	if end <= start {
		if omitted && !durKnown {
			// 时长未知且省略 end：给有界窗口，由解码结果如实报告实际末尾。
			end = start + audioSegmentMaxSeconds
		}
		return end, false, gaps
	}
	return end, false, gaps
}

// clampAudioWindow 限制单次返回的窗口长度；返回截断后的终点与是否截断。
func clampAudioWindow(start, end float64) (float64, bool) {
	if end-start > audioSegmentMaxSeconds {
		return start + audioSegmentMaxSeconds, true
	}
	return end, false
}

// extractAudioSegment 用 ffmpeg 解码 [start, end) 的音轨并编码为 PCM WAV
// 返回实际可回听的片段字节；范围内无可解码音频时返回错误。
func extractAudioSegment(a Attachment, start, end float64) ([]byte, error) {
	args := []string{"-v", "error", "-i", "pipe:0"}
	if f := mediaInputFormat(a.ContentType); f != "" {
		args = append(args, "-f", f)
	}
	// 管道输入不可寻址，-ss/-t 作为输出选项：解码并丢弃 start 前的内容。
	args = append(args, "-ss", strconv.FormatFloat(start, 'f', 2, 64),
		"-t", strconv.FormatFloat(end-start, 'f', 2, 64),
		"-vn", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-f", "wav", "pipe:1")
	out, err := mediaCommand("ffmpeg", a, args)
	if err != nil {
		return nil, errors.New(mediaFailReason(err, "ffmpeg"))
	}
	if d, werr := wavDuration(out); werr != nil || d <= 0 {
		return nil, errors.New("该范围没有可解码的音频内容（可能超出材料末尾或无音轨）")
	} else if d > end-start+1.5 {
		return nil, errors.New("解码结果超出请求窗口，未返回该片段")
	}
	return out, nil
}

// readVideoSegment 取指定时间附近一帧关键帧，音轨窗口与语音统一采用
// 有界到末尾：指定 end 时取窗口内音轨，end 省略时取从 start 到材料末尾
// 且不超过单次上限的有界窗口。覆盖仅计成功返回的片段：取帧失败只记缺
// 口，不计入 Covered；无音轨与解码失败分开说明。
func readVideoSegment(a Attachment, l materialLocate) (locateResult, error) {
	at := 0.0
	if l.Start != nil {
		at = *l.Start
	}
	if at < 0 {
		at = 0
	}
	r := locateResult{}
	var covered []string
	var audioWav []byte
	frame, err := videoFrame(a, at)
	if err != nil {
		r.Gaps = append(r.Gaps, fmt.Sprintf("无法在进程内取帧，未返回 %.2f 秒附近的画面，请回放会话原件（%v）", at, err))
	} else {
		r.Images = append(r.Images, locateImage{Data: frame, Mime: "image/png",
			Note: fmt.Sprintf("《%s》%.2f 秒附近的单帧画面", a.Name, at)})
		covered = append(covered, fmt.Sprintf("%.2f 秒附近 1 帧画面", at))
		r.Notes = append(r.Notes, fmt.Sprintf("采样范围：仅 %.2f 秒处的 1 帧，帧之间的画面未观察", at))
	}
	dur, durNote, derr := mediaDuration(a)
	if derr == nil {
		r.Notes = append(r.Notes, fmt.Sprintf("视频总时长 %.2f 秒", dur))
	} else {
		r.Notes = append(r.Notes, "总时长未知（"+durNote+"）")
	}
	if hasAudioTrack(a) {
		end, capped, gaps := resolveAudioWindow(at, l.End, dur, derr == nil)
		r.Gaps = append(r.Gaps, gaps...)
		coveredEnd := at
		if end > at {
			reqEnd := end
			wav, aerr := extractAudioSegment(a, at, end)
			if aerr != nil {
				r.Gaps = append(r.Gaps, fmt.Sprintf("无法解码 %.2f–%.2f 秒音轨，未返回音频片段，请回听会话原件（%v）", at, reqEnd, aerr))
			} else {
				audioWav = wav
				got, _ := wavDuration(wav)
				coveredEnd = at + got
				if coveredEnd < end-0.01 {
					r.Gaps = append(r.Gaps, fmt.Sprintf("音轨实际可解码末尾 %.2f 秒，请求窗口的超出部分无内容", coveredEnd))
				}
				if capped {
					r.Gaps = append(r.Gaps, "end 省略或范围过长：剩余部分需再次请求")
				}
				r.Audio = append(r.Audio, locateAudio{Data: wav, Mime: "audio/wav", Start: at, End: coveredEnd,
					Note: fmt.Sprintf("《%s》%.2f–%.2f 秒音轨片段", a.Name, at, coveredEnd)})
				covered = append(covered, fmt.Sprintf("%.2f–%.2f 秒音轨 WAV 片段（%.2f 秒）", at, coveredEnd, got))
			}
		}
		r.Notes = append(r.Notes, audioUnreadNote(at, coveredEnd))
		if coveredEnd > at {
			transcribeSegment(speechTranscriberConfigured, audioWav, at, coveredEnd, &r)
		} else if speechTranscriberConfigured == nil {
			r.Gaps = append(r.Gaps, "无语音转写能力：窗口内语音内容以回听为准，不伪造内容")
		}
	} else {
		r.Gaps = append(r.Gaps, "该录屏没有音轨，无法返回音频片段")
	}
	if len(covered) > 0 {
		r.Covered = "已返回 " + strings.Join(covered, " 与 ")
	} else {
		r.Covered = "无成功返回的片段，覆盖为空"
	}
	return r, nil
}

// hasAudioTrack 用 ffprobe 探测输入是否含有音频流。
func hasAudioTrack(a Attachment) bool {
	args := []string{"-v", "error", "-select_streams", "a", "-show_entries", "stream=index", "-of", "csv=p=0", "pipe:0"}
	out, err := mediaCommand("ffprobe", a, args)
	return err == nil && len(bytes.TrimSpace(out)) > 0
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
			// 流式输出的 WAV 用 0xFFFFFFFF 表示长度未知，按剩余字节计。
			if uint64(body)+uint64(size) > uint64(len(data)) && len(data) > body {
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
