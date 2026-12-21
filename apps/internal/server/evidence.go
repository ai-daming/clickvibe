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
// 原件，并按工单 ID 取回确认时的授权事实。实现方只回这一件/这一条，不
// 暴露其它会话、材料或工单。
type EvidenceSource interface {
	ApprovedMaterial(id string) (dialog.Attachment, []byte, error)
	ApprovedGrant(issueID string) (intake.EvidenceGrant, error)
}

// SetEvidenceSource 把 connector 的材料存储与确认记录接进 exec 入口。
// Server 自己不读材料也不调模型；没有接入时 material 操作如实报缺，不
// 伪造内容。
func (s *Server) SetEvidenceSource(src EvidenceSource) { s.evidenceSrc = src }

// materialRead 是一次受 claim 与确认记录约束的材料引用读取请求：只允许
// 确认正文把材料 ID 与定位绑定为同一条引用的组合，响应只含该定位的片段
// 信封，不含原会话或完整附件。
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

// cited 判断一行正文是否逐字引用了 token：匹配位置两侧都不能是 ID 字符，
// 避免 "lines=3" 匹配进 "lines=30"、"material_id=a1" 匹配进 "material_id=a12"。
// token 为空时直接拒绝，保证循环对任意输入终止。
func cited(body, token string) bool {
	if token == "" {
		return false
	}
	at := strings.Index(body, token)
	for at >= 0 {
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
		n := strings.Index(body[at+1:], token)
		if n < 0 {
			break
		}
		at += n + 1
	}
	return false
}

func idByte(b byte) bool {
	return b == '_' || b == '-' || b == '=' || (b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// evidence 实现受 claim 与确认记录约束的引用读取：授权依据是确认记录在
// 确认时刻绑定的正文与版本，工单正文只用于展示，单独不能授予读取权限。
// 材料与定位必须出现在确认正文的同一行，才算一条完整的引用：只引用 ID
// 或只引用定位、或两者分散在不同行，都不授予读取。获准的定位经 cv_material
// 同一套片段读取器解析，返回带原件身份、实际覆盖与缺口的片段信封。不依赖
// Intake 进程：材料与确认记录都来自持久存储。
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
	grant, err := s.evidenceSrc.ApprovedGrant(job.Issue.ID)
	if err != nil {
		return frag, errors.New("此工单没有确认时的授权记录，拒绝读取")
	}
	if grant.Project != job.Project.Name {
		return frag, errors.New("确认记录属于其它项目，拒绝读取")
	}
	cites, err := intake.LocatorCitations(req.Locate)
	if err != nil {
		return frag, err
	}
	approved := false
	for _, line := range strings.Split(grant.Body, "\n") {
		if !cited(line, "material_id="+req.ID) {
			continue
		}
		for _, c := range cites {
			if cited(line, c) {
				approved = true
			}
		}
	}
	if !approved {
		return frag, errors.New("确认记录未把此材料与该定位绑定为同一条引用，拒绝读取")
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
