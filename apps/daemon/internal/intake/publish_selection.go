package intake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type ledgerRef struct {
	key       string
	messageID string
	index     int
}

func publishableAttachmentKind(att Attachment) bool {
	if att.Name == "" {
		if att.ContentType == "" {
			return att.ID != ""
		}
		media, _, _ := mime.ParseMediaType(att.ContentType)
		return media == "image/png" || media == "image/jpeg" || media == "image/gif"
	}
	ext := strings.ToLower(filepath.Ext(att.Name))
	if !publishImageExtSupported(ext) {
		return false
	}
	if att.ContentType == "" {
		return true
	}
	media, _, _ := mime.ParseMediaType(att.ContentType)
	return media == imageTypes[ext]
}

func ledgerPublicationRefs(rec record, wanted map[string]bool) ([]ledgerRef, error) {
	if rec.Origin == nil || rec.Origin.Requester == "" {
		return nil, fmt.Errorf("%w: intake publication origin requester is missing", ErrInvalid)
	}
	var refs []ledgerRef
	for _, message := range rec.Messages {
		for idx, att := range message.Attachments {
			var key string
			switch {
			case att.ID != "":
				key = att.ID
			case att.DataBase64 != "":
				key = legacyMaterialID(rec.ID, message.ID, idx)
			default:
				continue
			}
			if !wanted[key] {
				continue
			}
			if message.Role != intakeagent.RoleUser || message.Actor == "" || message.Actor != rec.Origin.Requester {
				return nil, fmt.Errorf("%w: intake publication material %s is referenced outside the requester's own turn", ErrInvalid, key)
			}
			if !publishableAttachmentKind(att) {
				return nil, fmt.Errorf("%w: intake publication material %s is not a supported image", ErrInvalid, key)
			}
			refs = append(refs, ledgerRef{key: key, messageID: message.ID, index: idx})
		}
	}
	return refs, nil
}

func publicationKeys(rec record, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	keys, err := selectionKeys(ids)
	if err != nil {
		return nil, err
	}
	if len(keys) > maxSelectedMaterials {
		return nil, fmt.Errorf("%w: intake publication requests %d materials, limit is %d", ErrInvalid, len(keys), maxSelectedMaterials)
	}
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	refs, err := ledgerPublicationRefs(rec, wanted)
	if err != nil {
		return nil, err
	}
	last := make(map[string]ledgerRef, len(keys))
	for _, ref := range refs {
		last[ref.key] = ref
	}
	allow := make(map[string]bool, len(last))
	found := make(map[string]bool, len(keys))
	for key, ref := range last {
		allow[ref.messageID+":"+strconv.Itoa(ref.index)] = true
		found[key] = true
	}
	for _, key := range keys {
		if !found[key] {
			return nil, fmt.Errorf("%w: intake publication material %s is not in the session ledger", ErrInvalid, key)
		}
	}
	return allow, nil
}

func ledgerDeclaredTypes(rec record) map[string]string {
	out := make(map[string]string)
	for _, message := range rec.Messages {
		for idx, att := range message.Attachments {
			if key := message.ID + ":" + strconv.Itoa(idx); att.ContentType != "" {
				out[key] = att.ContentType
			}
		}
	}
	return out
}

func checkPublishableFile(file publishFile, declaredType string) error {
	ext := strings.ToLower(filepath.Ext(file.name))
	if !publishImageExtSupported(ext) {
		return fmt.Errorf("%w: intake publication file %s has no available image decoder", ErrInvalid, file.name)
	}
	if file.mediaType == "" || file.mediaType != imageTypes[ext] {
		return fmt.Errorf("%w: intake publication file %s media type does not match its extension", ErrInvalid, file.name)
	}
	if declaredType != "" {
		media, _, _ := mime.ParseMediaType(declaredType)
		if media != "" && media != file.mediaType {
			return fmt.Errorf("%w: intake publication file %s declares %s but its extension resolves to %s", ErrInvalid, file.name, media, file.mediaType)
		}
	}
	data, err := os.ReadFile(file.path)
	if err != nil || len(data) == 0 {
		return fmt.Errorf("%w: intake publication file %s is unreadable or empty", ErrInvalid, file.name)
	}
	cfg, _, _, err := decodePublishableImageFull(ext, data)
	if err != nil {
		return fmt.Errorf("%w: intake publication file %s is not a decodable image: %v", ErrInvalid, file.name, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Errorf("%w: intake publication file %s has no usable image dimensions", ErrInvalid, file.name)
	}
	return nil
}

func publishImageExtSupported(ext string) bool {
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif":
		return true
	}
	return false
}

func decodePublishableImageFull(ext string, data []byte) (image.Config, image.Image, string, error) {
	switch ext {
	case ".png":
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return image.Config{}, nil, "", err
		}
		img, err := png.Decode(bytes.NewReader(data))
		return cfg, img, ext, err
	case ".jpg", ".jpeg":
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return image.Config{}, nil, "", err
		}
		img, err := jpeg.Decode(bytes.NewReader(data))
		return cfg, img, ext, err
	case ".gif":
		cfg, err := gif.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return image.Config{}, nil, "", err
		}
		img, err := gif.Decode(bytes.NewReader(data))
		return cfg, img, ext, err
	}
	return image.Config{}, nil, "", errors.New("no decoder available")
}

func (s *Service) preparePublication(ctx context.Context, opts WorkerOptions, row store.IntakeRow, rec record, repo config.Repo, ids []string) ([]publishFile, func(), error) {
	if len(ids) == 0 {
		return nil, func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, func() {}, err
	}
	ledger, err := unpack(row)
	if err != nil {
		return nil, func() {}, err
	}
	allow, err := publicationKeys(ledger, ids)
	if err != nil {
		return nil, func() {}, err
	}
	if allow == nil {
		return nil, func() {}, nil
	}
	keys, err := selectionKeys(ids)
	if err != nil {
		return nil, func() {}, err
	}
	explicit := make(map[string]bool, len(keys))
	positions := make(map[string]string, len(keys))
	for _, message := range ledger.Messages {
		for idx, att := range message.Attachments {
			pos := message.ID + ":" + strconv.Itoa(idx)
			if att.ID != "" && allow[pos] {
				explicit[att.ID] = true
				positions[pos] = att.ID
			}
		}
	}
	metaTypes := make(map[string]string, len(keys))
	for _, key := range keys {
		if !explicit[key] {
			continue
		}
		meta, metaErr := s.DB.ReadSessionMaterialMeta(ctx, row.ID, key)
		if metaErr != nil {
			return nil, func() {}, fmt.Errorf("%w: intake publication material %s is not registered in the material library: %v", ErrInvalid, key, metaErr)
		}
		if meta.Role != MaterialRoleOriginal || meta.Author == "assistant" || meta.Author != ledger.Origin.Requester {
			return nil, func() {}, fmt.Errorf("%w: intake publication material %s is not a requester-provided original", ErrInvalid, key)
		}
		ext := strings.ToLower(filepath.Ext(meta.Name))
		if !publishImageExtSupported(ext) || meta.ContentType != imageTypes[ext] {
			return nil, func() {}, fmt.Errorf("%w: intake publication material %s metadata does not declare a decodable image type", ErrInvalid, key)
		}
		metaTypes[key] = meta.ContentType
	}
	declaredMeta := make(map[string]string, len(positions))
	for pos, key := range positions {
		declaredMeta[pos] = metaTypes[key]
	}
	req, cleanup, err := s.selectMaterials(ctx, opts, row, rec, repo, ids)
	if err != nil {
		return nil, cleanup, err
	}
	fail := func(err error) ([]publishFile, func(), error) {
		cleanup()
		return nil, cleanup, err
	}
	files := publishFiles(req, allow)
	if len(files) != len(keys) {
		return fail(fmt.Errorf("%w: intake publication authorized %d materials but prepared %d files", ErrInvalid, len(keys), len(files)))
	}
	declared := ledgerDeclaredTypes(ledger)
	for _, file := range files {
		declaredType, ok := declaredMeta[file.key]
		if !ok {
			declaredType = declared[file.key]
		}
		if err := checkPublishableFile(file, declaredType); err != nil {
			return fail(err)
		}
	}
	return files, cleanup, nil
}
