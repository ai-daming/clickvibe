package intake

import (
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

// makeAgentRequest keeps the model's material tied to the persisted input.
// Temporary files never become public attachment paths or durable references.
func makeAgentRequest(opts WorkerOptions, r record, repo config.Repo) (intakeagent.Request, func(), error) {
	if r.Origin == nil || r.Origin.Requester == "" {
		return intakeagent.Request{}, func() {}, errors.New("intake requester is unavailable")
	}
	req := intakeagent.Request{Repo: repo.Repo, BaseBranch: repo.BaseBranch, GHConfigDir: repo.GHConfigDir, RequesterOpenID: r.Origin.Requester}
	req.PendingPreflight = r.Preflight
	if r.Branch != "" {
		req.BaseBranch = r.Branch
		req.ExplicitBranch = r.ExplicitBranch
	}
	if r.DuplicateNumber > 0 && r.DuplicateChoice != "" {
		req.PendingQuestion = fmt.Sprintf("是否沿用已有 Issue #%d？", r.DuplicateNumber)
	}
	current := r.ApprovedID
	for i := len(r.Messages) - 1; i >= 0 && current == ""; i-- {
		if r.Messages[i].Role == intakeagent.RoleUser {
			current = r.Messages[i].ID
		}
	}
	var dir string
	cleanup := func() {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
	const maxFiles = 8
	const maxBytes = 20 << 20
	var count, total int
	for i, message := range r.Messages {
		turn := intakeagent.Turn{
			MessageID: message.ID, SenderOpenID: message.Actor, Role: message.Role, Text: message.Text,
			CreatedAt: time.UnixMilli(message.SentAt), Handled: message.ID != current,
			AfterPreflight: r.PreflightAt > 0 && message.SentAt > r.PreflightAt,
		}
		for j, attachment := range message.Attachments {
			kind := intakeagent.AttachmentKindFile
			mediaType, _, _ := mime.ParseMediaType(attachment.ContentType)
			if strings.HasPrefix(mediaType, "image/") {
				kind = intakeagent.AttachmentKindImage
			}
			ref := intakeagent.AttachmentRef{Name: attachment.Name, Kind: kind}
			length := base64.StdEncoding.DecodedLen(len(attachment.DataBase64))
			if length == 0 || count >= maxFiles || total+length > maxBytes {
				turn.Attachments = append(turn.Attachments, ref)
				continue
			}
			if dir == "" {
				var err error
				if err = os.MkdirAll(opts.AttachmentDir, 0700); err == nil {
					dir, err = os.MkdirTemp(opts.AttachmentDir, "turn-")
				}
				if err != nil {
					return intakeagent.Request{}, cleanup, errors.New("prepare private intake attachments")
				}
			}
			data, err := base64.StdEncoding.DecodeString(attachment.DataBase64)
			if err != nil {
				cleanup()
				return intakeagent.Request{}, func() {}, errors.New("read stored intake attachment")
			}
			name := strings.Map(func(ch rune) rune {
				if ch == '/' || ch == '\\' || unicode.IsControl(ch) || (ch != ' ' && unicode.IsSpace(ch)) {
					return '_'
				}
				return ch
			}, attachment.Name)
			ref.Path = filepath.Join(dir, fmt.Sprintf("%d-%d-%s", i, j, name))
			ref.Size = int64(len(data))
			if err := os.WriteFile(ref.Path, data, 0600); err != nil {
				cleanup()
				return intakeagent.Request{}, func() {}, errors.New("write private intake attachment")
			}
			count++
			total += len(data)
			turn.Attachments = append(turn.Attachments, ref)
		}
		req.Turns = append(req.Turns, turn)
	}
	return req, cleanup, nil
}
