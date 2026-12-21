package connector

import (
	"net/http"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
)

// ApprovedMaterial 按全局唯一 ID 返回一件已存原件的身份与字节，供 Server
// 受 claim 与确认记录约束的交接证据入口使用。它不暴露会话：调用方拿不到
// 列表、其它会话内容或任何其它材料，只有请求的这一件。未登记或已回收的
// ID 如实报 404，不返回空内容。
func (e *Engine) ApprovedMaterial(id string) (Attachment, []byte, error) {
	if !validMaterialID(id) {
		return Attachment{}, nil, failStatus(404, "材料", "没有此材料")
	}
	e.mu.Lock()
	_, registered := e.st.st.Materials[id]
	var a Attachment
	if registered {
		for _, c := range e.st.st.Convs {
			for _, m := range c.Messages {
				for _, att := range m.Attachments {
					if att.ID == id {
						a = att
					}
				}
			}
		}
	}
	e.mu.Unlock()
	if !registered {
		return Attachment{}, nil, failStatus(404, "材料", "没有此材料")
	}
	if a.ID == "" {
		// 归档会话的附件身份在档案里；字节仍属本 store。身份按内容识别，
		// 大小按真实文件取，不伪造出处。
		a = Attachment{ID: id}
		root, err := e.materialRoot()
		if err == nil {
			if info, lerr := root.Lstat(id); lerr == nil && info.Mode().IsRegular() {
				a.Size = int(info.Size())
			}
			root.Close()
		}
	}
	b, err := e.readFile(a)
	if err != nil {
		return Attachment{}, nil, err
	}
	a.Data = b
	if a.Size == 0 {
		a.Size = len(b)
	}
	if a.ContentType == "" {
		a.ContentType = http.DetectContentType(b)
	}
	return a, b, nil
}

// ApprovedGrant 返回绑定到该工单的确认记录授权事实：来源会话、项目、草稿
// 版本与确认时的正文。确认记录随 store 持久化，冷重启后仍可核对。未经本
// 引擎确认创建的工单没有授权事实，如实报 404：工单正文只是展示，单独不能
// 授予读取权限。
func (e *Engine) ApprovedGrant(issueID string) (intake.EvidenceGrant, error) {
	var g intake.EvidenceGrant
	if issueID == "" {
		return g, failStatus(404, "工单", "没有此工单的确认记录")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.st.st.Convs {
		for v, rec := range c.Confirms {
			if rec.IssueID == issueID {
				return intake.EvidenceGrant{SessionID: c.ID, Project: c.Project, Version: v, Body: rec.Body, At: rec.At}, nil
			}
		}
	}
	return g, failStatus(404, "工单", "没有此工单的确认记录")
}
