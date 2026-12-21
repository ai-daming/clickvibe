package intake

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// EvidenceGrant 是一条确认记录授权事实：工单确认时绑定的来源会话、项目、
// 草稿版本与确认正文。交接证据读取以它为唯一授权依据；工单正文只是展示，
// 单独不能授予读取权限。
type EvidenceGrant struct {
	SessionID string    `json:"session_id"`
	Project   string    `json:"project"`
	Version   int       `json:"version"`
	Body      string    `json:"body"`
	At        time.Time `json:"at"`
}

// LocateImage 是交接读取返回的一张图像片段（裁剪区域或关键帧）。
type LocateImage struct {
	Data []byte
	Mime string
	Note string
}

// LocatorCitations 渲染一条定位在工单正文里可能出现的引用形式：`lines=3`
// 这类键值原样记号与定位键的规范渲染（lines(3)）。交接读取入口要求正文
// 逐字引用其一，正文没写的定位一律拒绝。
func LocatorCitations(locate json.RawMessage) ([]string, error) {
	loc, err := parseLocate(locate)
	if err != nil {
		return nil, errors.New("定位参数无效或含不支持的字段")
	}
	var cite string
	switch {
	case loc.Lines != "":
		cite = "lines=" + loc.Lines
	case loc.Page != 0:
		cite = fmt.Sprintf("page=%d", loc.Page)
	case loc.Section != "":
		cite = "section=" + loc.Section
	case loc.Sheet != "" || loc.Cells != "":
		cite = "sheet=" + loc.Sheet + "!cells=" + loc.Cells
	case loc.Start != nil:
		if loc.End != nil {
			cite = fmt.Sprintf("start=%g,end=%g", *loc.Start, *loc.End)
		} else {
			cite = fmt.Sprintf("start=%g", *loc.Start)
		}
	default:
		cite = fmt.Sprintf("x=%d,y=%d,w=%d,h=%d", loc.X, loc.Y, loc.W, loc.H)
	}
	return []string{cite, locateKey(loc)}, nil
}

// Evidence 解析一件已存原件的一个定位片段，供建单后受 claim 与工单约束
// 的交接读取入口使用。片段读取器、定位校验与结果信封和 cv_material 带
// locate 完全一致，只少本轮派生缓存。a.Data 必须已带原件字节；交接读取
// 只允许获准定位，不带 locate 的完整回看由属主经会话通道完成。
func Evidence(a Attachment, locate json.RawMessage) (string, []LocateImage, error) {
	if len(locate) == 0 {
		return "", nil, errors.New("需要定位参数：交接读取只允许获准的片段")
	}
	cat := materialCategory(a.ContentType)
	if cat == "" {
		return "", nil, errors.New("此文件类型不支持定位读取")
	}
	loc, err := parseLocate(locate)
	if err != nil {
		return "", nil, errors.New("定位参数无效或含不支持的字段")
	}
	if msg := validateLocate(cat, loc); msg != "" {
		return "", nil, errors.New(msg)
	}
	reader, ok := materialSegment[cat]
	if !ok || reader.Read == nil {
		// 能力缺口如实说明，不伪造内容；属主仍可经会话通道回看原件。
		return "此材料类型的定位支持字段为：" + locateFields[cat] + "，但本部署暂无该类片段解析能力，可请属主回看原件。", nil, nil
	}
	// 交接读取进程不装配转写后端（与既有行为一致），语音片段如实记
	// 无转写能力缺口，文字以属主轮次为准。
	res, err := reader.Read(a, loc, nil)
	if err != nil {
		return "", nil, err
	}
	text := renderEnvelope(a, locateKey(loc), res)
	if res.Text != "" {
		text += "\n\n" + res.Text
	}
	if len(text) > 64<<10 {
		text = strings.ToValidUTF8(text[:64<<10], "") + "\n（已截断）"
	}
	var imgs []LocateImage
	for _, im := range res.Images {
		imgs = append(imgs, LocateImage{Data: im.Data, Mime: im.Mime, Note: im.Note})
	}
	return text, imgs, nil
}
