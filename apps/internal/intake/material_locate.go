package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// materialLocate 是 cv_material locate 参数的统一定位描述。字段按材料
// 类别取用，其余字段一律拒绝，类别与字段不匹配直接报错并列出支持的字段。
type materialLocate struct {
	X, Y, W, H int      // 图片区域，0–1000 归一化坐标，与 cv_attach boxes 同一约定
	Start, End *float64 // 音视频时间片，秒；只传 Start 表示到材料末尾
	Page       int      // 文档页码（PDF/Word）或序号（Markdown/HTML/日志）
	Section    string   // 文档段落锚点
	Sheet      string   // 表格工作表名，需与 Cells 同用
	Cells      string   // 表格单元格范围，如 "A1:B20"
	Lines      string   // 日志/纯文本行，如 "10" 或 "10-40"
}

// locateImage 是定位读取返回的一张图像片段（裁剪区域或视频关键帧）。
type locateImage struct {
	Data []byte
	Mime string
	Note string
}

// locateAudio 是定位读取解码出的一段音频片段（PCM WAV）。解码成功不等于
// 模型已读：模型没有音频输入，片段不进入模型上下文，只作为人工回听的
// 依据与范围记录；Note 带原件身份与覆盖范围，Start/End 是实际覆盖窗口。
type locateAudio struct {
	Data       []byte
	Mime       string
	Note       string
	Start, End float64
}

// locateResult 是片段读取器返回的实际覆盖结果。Covered 描述实际返回并
// 可用的范围（可小于请求），Gaps 列出每条带原因的缺口；Images、Audio
// 与 Text 至少有内容，都为空时必须用 Gaps 说明原因。音频片段无转写
// 能力时返回可回听片段、能力缺口写入 Gaps，不伪造内容。
type locateResult struct {
	Covered string
	Gaps    []string
	Notes   []string
	Images  []locateImage
	Audio   []locateAudio
	Text    string
}

// segmentReader 是按材料类别注册的片段读取器。Version 标识解析器版本：
// 派生结果按（材料内容指纹 + 定位 + 版本 + 转写后端版本）复用。Read 的
// 第三参数是本次调用方装配的语音转写后端（可为 nil）：转写能力不进全局
// 注册，按 Handler 实例显式传递，后端版本经 transcribeVersionSuffix 并入
// 缓存键。
type segmentReader struct {
	Version string
	Read    func(Attachment, materialLocate, *speechTranscriber) (locateResult, error)
}

// materialSegment 由各解析实现（媒体片段、文档解析）在自己的 init 里
// 注册一次，进程内不再改动，可被任意 goroutine 并发读取。
var materialSegment = map[string]segmentReader{}

// materialCategory 按内容类型划分类别；未知类型返回空串，不支持定位。
func materialCategory(ct string) string {
	switch {
	case strings.HasPrefix(ct, "image/"):
		return "image"
	case strings.HasPrefix(ct, "audio/"):
		return "audio"
	case strings.HasPrefix(ct, "video/"):
		return "video"
	case isDocumentContentType(ct):
		return "document"
	default:
		return ""
	}
}

func isDocumentContentType(ct string) bool {
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	switch ct {
	case "application/json", "application/xml", "application/pdf", "application/rtf",
		"application/msword",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"application/vnd.ms-excel", "application/vnd.ms-powerpoint":
		return true
	}
	return false
}

var locateFields = map[string]string{
	"image":    "x, y, w, h",
	"audio":    "start, end",
	"video":    "start, end",
	"document": "page, section, sheet+cells, lines",
}

func parseLocate(raw json.RawMessage) (materialLocate, error) {
	var loc materialLocate
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&loc); err != nil {
		return loc, errors.New("定位参数无效或含不支持的字段")
	}
	return loc, nil
}

// validateLocate 校验定位与类别匹配；返回空串表示有效。
func validateLocate(cat string, loc materialLocate) string {
	switch cat {
	case "image":
		if loc.Start != nil || loc.End != nil || loc.Page != 0 || loc.Section != "" ||
			loc.Sheet != "" || loc.Cells != "" || loc.Lines != "" {
			break
		}
		if loc.W <= 0 || loc.H <= 0 {
			return "图片定位需要 x, y, w, h（0–1000 归一化坐标），w 和 h 必须大于 0"
		}
		if loc.X < 0 || loc.Y < 0 || loc.X > 1000 || loc.Y > 1000 || loc.W > 1000 || loc.H > 1000 {
			return "图片定位坐标需在 0–1000 范围内"
		}
		return ""
	case "audio", "video":
		if loc.X != 0 || loc.Y != 0 || loc.W != 0 || loc.H != 0 || loc.Page != 0 ||
			loc.Section != "" || loc.Sheet != "" || loc.Cells != "" || loc.Lines != "" {
			break
		}
		if loc.Start == nil {
			return "音视频定位需要 start（秒）"
		}
		if *loc.Start < 0 {
			return "音视频定位 start 不能为负"
		}
		if loc.End != nil && *loc.End <= *loc.Start {
			return "音视频定位 end 必须大于 start"
		}
		return ""
	case "document":
		if loc.Start != nil || loc.End != nil || loc.X != 0 || loc.Y != 0 || loc.W != 0 || loc.H != 0 {
			break
		}
		kinds := 0
		if loc.Page != 0 {
			kinds++
		}
		if loc.Section != "" {
			kinds++
		}
		if loc.Sheet != "" || loc.Cells != "" {
			if loc.Sheet == "" || loc.Cells == "" {
				return "表格定位需要 sheet 与 cells 同用"
			}
			kinds++
		}
		if loc.Lines != "" {
			kinds++
		}
		if kinds == 0 {
			break
		}
		if kinds > 1 {
			return "文档定位一次只能指定一种：page、section、sheet+cells 或 lines"
		}
		return ""
	}
	return "此材料类型的定位支持字段为：" + locateFields[cat]
}

// locateKey 渲染请求定位的稳定字符串，用于信封展示和派生缓存键。
func locateKey(loc materialLocate) string {
	switch {
	case loc.W != 0 || loc.H != 0 || loc.X != 0 || loc.Y != 0:
		return fmt.Sprintf("region(%d,%d,%d,%d)", loc.X, loc.Y, loc.W, loc.H)
	case loc.Start != nil:
		if loc.End != nil {
			return fmt.Sprintf("time(%g–%g 秒)", *loc.Start, *loc.End)
		}
		return fmt.Sprintf("time(%g 秒–末尾)", *loc.Start)
	case loc.Page != 0:
		return fmt.Sprintf("page(%d)", loc.Page)
	case loc.Section != "":
		return "section(" + loc.Section + ")"
	case loc.Sheet != "":
		return fmt.Sprintf("sheet(%s!%s)", loc.Sheet, loc.Cells)
	case loc.Lines != "":
		return "lines(" + loc.Lines + ")"
	}
	return ""
}

// contentFingerprint 标识材料内容，用于派生结果的复用与失效。
func contentFingerprint(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16])
}

// derivationCacheKey 只有同材料内容、同定位、同解析器版本才复用派生结果；
// 材料被更正或解析器升级后键不同，旧派生自动失效。
func derivationCacheKey(cat, version, locKey, fingerprint string) string {
	return cat + "|" + version + "|" + locKey + "|" + fingerprint
}

// renderEnvelope 把定位读取结果渲染成模型可核对的文本：原件身份、请求
// 定位、实际覆盖与缺口在前，内容在后。旧会话或无定位元数据不伪造出处。
func renderEnvelope(a Attachment, locKey string, r locateResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "材料 %s《%s》(%s, %d 字节)\n", a.ID, a.Name, a.ContentType, a.Size)
	b.WriteString("定位：" + locKey + "\n")
	if r.Covered != "" {
		b.WriteString("实际覆盖：" + r.Covered + "\n")
	}
	for _, n := range r.Notes {
		b.WriteString("片段：" + n + "\n")
	}
	if len(r.Gaps) > 0 {
		b.WriteString("缺口：\n")
		for _, g := range r.Gaps {
			b.WriteString("- " + g + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
