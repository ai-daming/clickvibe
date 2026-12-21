package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/intake"
)

// EvidenceSource 是交接证据解析的后端：按全局唯一材料 ID 取回一件已存
// 原件。实现方只回这一件，不暴露会话或其它材料。
type EvidenceSource interface {
	ApprovedMaterial(id string) (dialog.Attachment, []byte, error)
}

// SetEvidenceSource 把 connector 的材料存储接进 exec 入口。Server 自己不
// 读材料也不调模型；没有接入时 material 操作如实报缺，不伪造内容。
func (s *Server) SetEvidenceSource(src EvidenceSource) { s.evidenceSrc = src }

// materialRead 是一次受 claim 与工单约束的材料引用读取请求：只允许正文
// 逐字引用过的 material_id 与定位，响应只含该定位的片段信封，不含原会话
// 或完整附件。
type materialRead struct {
	ID     string          `json:"id"`
	Locate json.RawMessage `json:"locate"`
}

type materialFragment struct {
	Name        string              `json:"name"`
	ContentType string              `json:"content_type"`
	Text        string              `json:"text"`
	Images      []materialFragImage `json:"images,omitempty"`
}

type materialFragImage struct {
	Mime string `json:"mime"`
	Data string `json:"data"` // base64
}

// cited 判断正文是否逐字引用了 token：匹配位置两侧都不能是 ID 字符，避免
// "lines=3" 匹配进 "lines=30"、"material_id=a1" 匹配进 "material_id=a12"。
func cited(body, token string) bool {
	for at := strings.Index(body, token); at >= 0; at = strings.Index(body[at+1:], token)+at+1 {
		var before, after byte
		if at > 0 {
			before = body[at-1]
		}
		if end := at + len(token); end < len(body) {
			after = body[end]
		}
		if !idByte(before) && !idByte(after) {
			return true
		}
	}
	return false
}

func idByte(b byte) bool {
	return b == '_' || b == '-' || b == '=' || (b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// evidence 实现受 claim 与工单约束的引用读取：工单正文没引用的材料或定位
// 一律拒绝；获准的定位经 cv_material 同一套片段读取器解析，返回带原件身份、
// 实际覆盖与缺口的片段信封。不依赖 Intake 进程：材料来自持久存储。
func (s *Server) evidence(ctx context.Context, key string, req materialRead) (materialFragment, error) {
	var frag materialFragment
	if s.evidenceSrc == nil {
		return frag, errors.New("此部署没有材料引用解析入口")
	}
	job, err := s.current(key, false)
	if err != nil {
		return frag, err
	}
	if req.ID == "" {
		return frag, errors.New("需要材料 ID")
	}
	body := job.Issue.Body
	if !cited(body, "material_id="+req.ID) {
		return frag, errors.New("工单正文未引用此材料，拒绝读取")
	}
	cites, err := intake.LocatorCitations(req.Locate)
	if err != nil {
		return frag, err
	}
	approved := false
	for _, c := range cites {
		if cited(body, c) {
			approved = true
		}
	}
	if !approved {
		return frag, errors.New("工单正文未引用此定位，拒绝读取")
	}
	a, data, err := s.evidenceSrc.ApprovedMaterial(req.ID)
	if err != nil {
		return frag, err
	}
	a.Data = data
	text, imgs, err := intake.Evidence(a, req.Locate)
	if err != nil {
		return frag, err
	}
	frag = materialFragment{Name: a.Name, ContentType: a.ContentType, Text: text}
	for _, im := range imgs {
		frag.Images = append(frag.Images, materialFragImage{Mime: im.Mime, Data: base64.StdEncoding.EncodeToString(im.Data)})
	}
	return frag, nil
}
