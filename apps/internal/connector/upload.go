package connector

import (
	"bytes"
	"io"
	"mime"
	"net/http"
)

func isUpload(r *http.Request) bool {
	if r.Method != "POST" || r.URL.Path != "/api/conversations/talk" {
		return false
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && ct == "multipart/form-data"
}

// The payload is the normal talk request, with repeatable files parts.
// Read through the same total budget regardless of client-side checks.
func parseTalk(r *http.Request, req *talkRequest) ([]Attachment, error) {
	if !isUpload(r) {
		return nil, decodeJSON(r, req)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, failStatus(400, "上传附件", "无效的 multipart 请求")
	}
	var files []Attachment
	seen := false
	left := int64(webMaterialBytes)
	for {
		p, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, causef("上传附件", nil, err)
		}
		switch p.FormName() {
		case "payload":
			if seen {
				return nil, failStatus(400, "上传附件", "请求包含多份会话信息")
			}
			seen = true
			b, err := io.ReadAll(io.LimitReader(p, maxBody+1))
			if err != nil || len(b) > maxBody {
				return nil, failStatus(400, "上传附件", "会话信息过大或不完整")
			}
			if err := decodeSingle(bytes.NewReader(b), req); err != nil {
				return nil, err
			}
		case "files":
			if len(files) >= maxAttachments {
				return nil, failStatus(400, "上传附件", "每轮最多 %d 个附件", maxAttachments)
			}
			_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
			if err != nil {
				return nil, failStatus(400, "上传附件", "文件信息无效")
			}
			data, err := io.ReadAll(io.LimitReader(p, left+1))
			if int64(len(data)) > left {
				return nil, failStatus(413, "上传附件", "每轮文件总计不能超过 50 MiB")
			}
			if err != nil {
				return nil, failStatus(400, "上传附件", "文件接收不完整")
			}
			a, err := uploaded(params["filename"], data)
			if err != nil {
				return nil, err
			}
			files = append(files, a)
			left -= int64(len(data))
		default:
			return nil, failStatus(400, "上传附件", "未知的数据段")
		}
	}
	if !seen {
		return nil, failStatus(400, "上传附件", "缺少会话信息")
	}
	return files, nil
}
