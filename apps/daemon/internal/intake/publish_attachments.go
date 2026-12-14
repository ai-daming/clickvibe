package intake

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	writeIssue      = "issue"
	writeAttachment = "attachment"
	issueBodyLimit  = 60 << 10
)

type attachmentPublisher interface {
	IntakeRepositoryID(context.Context, config.Repo) (int64, error)
	UploadIntakeAttachment(context.Context, config.Repo, int64, string, string, string) (string, error)
}

var imageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

type publishFile struct {
	key, name, path, mediaType string
}

func publishFiles(req intakeagent.Request, authorized ...map[string]bool) []publishFile {
	if len(authorized) == 0 {
		return nil
	}
	allow := authorized[0]
	var files []publishFile
	for _, turn := range req.Turns {
		for j, a := range turn.Attachments {
			if !allow[turn.MessageID+":"+strconv.Itoa(j)] {
				continue
			}
			mediaType := imageTypes[strings.ToLower(filepath.Ext(a.Name))]
			if len(a.Name) > 255 || strings.IndexFunc(a.Name, unicode.IsControl) >= 0 {
				mediaType = ""
			}
			files = append(files, publishFile{turn.MessageID + ":" + strconv.Itoa(j), a.Name, a.Path, mediaType})
		}
	}
	return files
}

func (r *record) setAsset(key, url string) {
	if key != "" {
		if r.Assets == nil {
			r.Assets = make(map[string]string)
		}
		r.Assets[key] = url
	}
}

// publishAttachments journals each dispatch and reuses completed URLs on later
// attempts. If any remote outcome is unknown, the caller cannot create an Issue.
func (s *Service) publishAttachments(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo, files []publishFile) (store.IntakeRow, bool, error) {
	publisher, ok := o.GitHub.(attachmentPublisher)
	if !ok || strings.TrimSpace(repo.GHConfigDir) == "" {
		return row, true, nil
	}
	var repoID int64
	for _, file := range files {
		if _, settled := r.Assets[file.key]; settled || file.path == "" || file.mediaType == "" {
			continue
		}
		if !admitting(ctx, o) {
			return row, false, ctx.Err()
		}
		if repoID == 0 {
			var err error
			repoID, err = publisher.IntakeRepositoryID(ctx, repo)
			if err != nil {
				return row, false, s.failRead(ctx, row, "查找附件目标仓库", err, github.RetryableIntakeRead(err))
			}
		}
		writing, err := s.mutate(ctx, row, func(next *store.IntakeRow, rec *record) error {
			if !rec.validApproval() || rec.Writing || rec.Pending != pendingSummary {
				return store.ErrConflict
			}
			rec.Writing, rec.WritePhase, rec.UploadKey = true, writeAttachment, file.key
			next.NextAt = nowMilli()
			return nil
		})
		if err != nil {
			return row, false, err
		}
		if !admitting(ctx, o) {
			return row, false, s.clearUnsentWrite(ctx, writing)
		}
		assetURL, uploadErr := publisher.UploadIntakeAttachment(ctx, repo, repoID, file.name, file.mediaType, file.path)
		settled, canContinue, err := s.settleAttachment(ctx, writing, file.key, assetURL, uploadErr)
		if err != nil || !canContinue {
			return settled, false, err
		}
		row = settled
	}
	return row, true, nil
}

// clearUnsentWrite is only called before making the external request.
func (s *Service) clearUnsentWrite(ctx context.Context, row store.IntakeRow) error {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := s.mutate(settle, row, func(_ *store.IntakeRow, r *record) error {
		r.Writing, r.WritePhase, r.UploadKey = false, "", ""
		return nil
	})
	return err
}

func (s *Service) settleAttachment(ctx context.Context, row store.IntakeRow, key, url string, uploadErr error) (store.IntakeRow, bool, error) {
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if uploadErr == nil && url == "" {
		uploadErr = errors.New("GitHub 未返回附件地址")
	}
	unknown := uploadErr != nil && !errors.Is(uploadErr, github.ErrIntakeAttachmentRejected)
	next, err := s.mutate(settle, row, func(next *store.IntakeRow, r *record) error {
		if unknown {
			setWriteUnknown(next, r, uploadErr)
			return nil
		}
		r.Writing, r.WritePhase, r.UploadKey = false, "", ""
		r.setAsset(key, url)
		return nil
	})
	return next, !unknown, err
}

func renderAttachments(body string, files []publishFile, assets map[string]string) string {
	if len(files) == 0 {
		return body
	}
	var upload, manual []string
	for _, file := range files {
		name := github.SummarizeDiagnostic(file.name)
		if url := assets[file.key]; url != "" {
			name = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "<", "&lt;").Replace(name)
			upload = append(upload, fmt.Sprintf("![%s](%s)", name, url))
		} else {
			name = strings.NewReplacer("`", "'", "<", "&lt;").Replace(name)
			manual = append(manual, "- `"+name+"`")
		}
	}
	body += "\n## Attachments\n\n"
	if len(upload) > 0 {
		body += strings.Join(upload, "\n\n") + "\n\n"
	}
	if len(manual) > 0 {
		body += "以下附件原件请向需求提出人获取。\n\n" + strings.Join(manual, "\n") + "\n"
	}
	return body
}
