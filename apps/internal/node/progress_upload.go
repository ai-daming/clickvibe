package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (c *Client) uploadProgress(ctx context.Context, meta p.ProgressCommitMeta, version, expected, bundlePath string) (progressOutcome, string, error) {
	upload := p.ProgressUpload{Progress: p.JobProgress{
		Ref:       c.progressRef,
		Candidate: meta.Candidate,
		Base:      meta.Base,
		Target:    meta.Target,
		Digest:    meta.Digest,
		Sources:   meta.Sources,
		Version:   version,
		Expect:    expected,
	}}
	metaJSON, err := json.Marshal(upload)
	if err != nil {
		return progressUploadRejected, "", fmt.Errorf("encode progress: %w", err)
	}
	if len(metaJSON) > p.MaxGitResultBytes {
		return progressUploadRejected, "", errors.New("progress metadata exceeds size limit")
	}
	var envelope bytes.Buffer
	w := multipart.NewWriter(&envelope)
	part, err := w.CreateFormField(p.ExecBundleProgressPart)
	if err != nil {
		return progressUploadRejected, "", err
	}
	if _, err := part.Write(metaJSON); err != nil {
		return progressUploadRejected, "", err
	}
	f, st, err := openLocalArtifact(bundlePath)
	if err != nil {
		return progressUploadRejected, "", err
	}
	defer f.Close()
	size := st.Size()
	if size > p.MaxGitBundleBytes {
		return progressUploadRejected, "", errors.New("progress bundle exceeds size limit")
	}
	if _, err := w.CreateFormFile("bundle", "progress.bundle"); err != nil {
		return progressUploadRejected, "", err
	}
	prefix := bytes.Clone(envelope.Bytes())
	envelope.Reset()
	if err := w.Close(); err != nil {
		return progressUploadRejected, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/api/v1/exec/"+p.ExecBundlePath,
		io.MultiReader(bytes.NewReader(prefix), f, &envelope))
	if err != nil {
		return progressUploadRejected, "", errors.New("create progress request")
	}
	req.ContentLength = int64(len(prefix)+envelope.Len()) + size
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-ClickVibe-Claim", c.key)
	req.Header.Set("Expect", "100-continue")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return progressUploadUnknown, "", errors.New("progress upload timed out")
		}
		return progressUploadUnknown, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	detail := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	if resp.StatusCode == http.StatusOK {
		return progressUploadSaved, "", nil
	}
	switch resp.StatusCode {
	case http.StatusConflict:
		if resp.Header.Get("X-ClickVibe-Lease-Expired") == "1" {
			return progressUploadRejected, detail, errLeaseExpired
		}
		return progressUploadRejected, detail, ErrRevoked
	case http.StatusPreconditionFailed:
		return progressUploadMismatch, detail, nil
	case http.StatusRequestTimeout:
		return progressUploadUnknown, detail, nil
	default:
		if resp.StatusCode >= 500 {
			return progressUploadUnknown, detail, nil
		}
		return progressUploadRejected, detail, nil
	}
}
