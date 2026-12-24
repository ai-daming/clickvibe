package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (c *Client) uploadProgress(ctx context.Context, meta p.ProgressCommitMeta, version, expected, bundlePath string) (progressOutcome, string, error) {
	upload := p.ProgressUpload{Progress: p.JobProgress{
		Ref:       c.progressRef,
		Start:     meta.Start,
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
	resp, cleanup, err := c.postBundle(ctx, "progress", p.ExecBundleProgressPart, "progress.bundle", metaJSON, bundlePath)
	if err != nil {
		var transport *bundleTransportError
		if errors.As(err, &transport) {
			if ctx.Err() != nil {
				return progressUploadUnknown, "", errors.New("progress upload timed out")
			}
			return progressUploadUnknown, "", transport.err
		}
		return progressUploadRejected, "", err
	}
	defer cleanup()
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
