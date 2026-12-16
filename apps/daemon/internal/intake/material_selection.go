package intake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	maxSelectedMaterials     = 8
	maxSelectedMaterialBytes = 20 << 20
)

type materialDirEntry struct {
	DeliveryState      string `json:"delivery_state,omitempty"`
	DeliveredMessageID string `json:"delivered_message_id,omitempty"`
	ID                 string `json:"id"`
	MessageID          string `json:"message_id"`
	Ordinal            int    `json:"ordinal"`
	Name               string `json:"name"`
	ContentType        string `json:"content_type"`
	Kind               string `json:"kind"`
}

type selectedMaterial struct {
	key      string
	name     string
	ct       string
	inline   bool
	data     []byte
	size     int64
	position int
}

func materialDirectory(rec record) []string {
	return buildDirectory(rec, nil, nil)
}

func buildDirectory(rec record, turns []intakeagent.Turn, refs map[string]string) []string {
	out := make([]string, 0)
	for msgIdx, message := range rec.Messages {
		for attIdx, attachment := range message.Attachments {
			id := attachment.ID
			if id == "" {
				id = legacyMaterialID(rec.ID, message.ID, attIdx)
			}
			name := attachment.Name
			if name == "" && msgIdx < len(turns) && attIdx < len(turns[msgIdx].Attachments) {
				name = turns[msgIdx].Attachments[attIdx].Name
			}
			if name == "" {
				name = id
			}
			if turns != nil {
				id = strconv.Itoa(len(out) + 1)
			}
			messageID, deliveredID := message.ID, attachment.DeliveredMessageID
			if refs != nil {
				messageID, deliveredID = refs[messageID], ""
			}
			line, _ := json.Marshal(materialDirEntry{
				DeliveryState: attachment.DeliveryState, DeliveredMessageID: deliveredID,
				ID: id, MessageID: messageID, Ordinal: attIdx + 1, Name: name,
				ContentType: attachment.ContentType, Kind: attachmentKind(attachment.ContentType, name),
			})
			out = append(out, string(line))
		}
	}
	return out
}

func resolveMaterialReference(rec record, ref string) string {
	ordinal, err := strconv.Atoi(ref)
	if err != nil || ordinal <= 0 || strconv.Itoa(ordinal) != ref {
		return ref
	}
	for _, message := range rec.Messages {
		if ordinal > len(message.Attachments) {
			ordinal -= len(message.Attachments)
			continue
		}
		file := message.Attachments[ordinal-1]
		if file.ID != "" {
			return file.ID
		}
		if file.DataBase64 != "" {
			return legacyMaterialID(rec.ID, message.ID, ordinal-1)
		}
		break
	}
	return ref
}

func (service *Service) prepareModelRequest(ctx context.Context, options WorkerOptions, row store.IntakeRow, rec record, repo config.Repo, ids []string) (intakeagent.Request, func(), error) {
	var req intakeagent.Request
	var beforeMedia []intakeagent.Turn
	var cleanup func()
	var err error
	if ids == nil {
		req, cleanup, err = service.makeAgentRequest(ctx, options, row, rec, repo)
		beforeMedia = req.Turns
	} else {
		resolved := make([]string, len(ids))
		for index, ref := range ids {
			resolved[index] = resolveMaterialReference(rec, ref)
		}
		req, cleanup, err = service.selectMaterials(ctx, options, row, rec, repo, resolved)
	}
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return intakeagent.Request{}, func() {}, err
	}
	mediaCleanup, err := prepareMedia(ctx, &req)
	if err != nil {
		mediaCleanup()
		cleanup()
		return intakeagent.Request{}, func() {}, err
	}

	// Only the Daemon needs platform identifiers. Keep quote, edit and
	// delivery links in terms of the numbered turns shown in this prompt.
	var refs map[string]string
	if rec.IssueKey == "" {
		refs = make(map[string]string)
		for i, t := range req.Turns {
			if t.MessageID != "" {
				refs[t.MessageID] = fmt.Sprintf("消息%d", i+1)
			}
		}
		for _, d := range rec.Decisions {
			if d.DeliveredMessageID != "" && refs[d.DeliveryID] != "" {
				refs[d.DeliveredMessageID] = refs[d.DeliveryID]
			}
		}
	}
	if ids == nil {
		req.MaterialDirectory = buildDirectory(rec, beforeMedia, refs)
	}
	ref := func(id string) string {
		if id == "" || rec.IssueKey != "" {
			return id
		}
		if name, ok := refs[id]; ok {
			return name
		}
		return "未关联的消息"
	}
	for _, message := range rec.Messages {
		if message.ParentMessageID != "" || message.ReplacesMessageID != "" {
			data, _ := json.Marshal(map[string]string{"message_id": ref(message.ID), "parent_message_id": ref(message.ParentMessageID), "replaces_message_id": ref(message.ReplacesMessageID)})
			req.RecordEvidence = append(req.RecordEvidence, string(data))
		}
	}
	for _, decision := range rec.Decisions {
		if rec.IssueKey == "" {
			decision.Basis, decision.SourceID = ref(decision.Basis), ref(decision.SourceID)
			decision.DeliveryID, decision.DeliveredMessageID = ref(decision.DeliveryID), ""
			if decision.Actor == req.RequesterOpenID {
				decision.Actor = "需求提出人"
			} else {
				decision.Actor = "其他"
			}
		}
		data, _ := json.Marshal(decision)
		req.RecordEvidence = append(req.RecordEvidence, string(data))
	}
	if ids != nil {
		data, _ := json.Marshal(ids)
		req.RecordEvidence = append(req.RecordEvidence, "本轮按请求重新展开的材料："+string(data))
	}
	if rec.Pending == pendingSummary && rec.validApproval() && rec.ConfirmedOfferID != "" {
		req.ConfirmedScope, req.ConfirmedOfferID = rec.ProposedScope, rec.ConfirmedOfferID
	}
	// A bound design turn shares the topic and repository scope. Its own
	// tool list still limits which operations the Lead can request.
	if rec.Pending == pendingDiscussion || rec.Pending == pendingSummary || (rec.IssueKey != "" && rec.Status == statusCompleted) {
		req.ConversationID = rec.ID
		if rec.Pending == pendingDiscussion && rec.Proposal.Status == statusAwaitingConfirmation {
			req.ConfirmedScope, req.ConfirmedOfferID = rec.ProposedScope, rec.Proposal.DeliveryID
		}
	}
	if req.ConversationID != "" && options.GitHub != nil {
		req.LoadOpenIssues = func(ctx context.Context) ([]intakeagent.IssueRef, error) {
			refs, err := intakeCandidates(ctx, options.GitHub, repo)
			if err != nil {
				return nil, fmt.Errorf("查询已有 Issue：%w", err)
			}
			return refs, nil
		}
	}
	return req, func() { mediaCleanup(); cleanup() }, nil
}

func materialLedgerKey(sessionID string, messages []Message, item materialItem) string {
	if item.id != "" {
		return item.id
	}
	if item.inline != "" {
		return legacyMaterialID(sessionID, messages[item.msgIndex].ID, item.attIndex)
	}
	return ""
}

func selectionKeys(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: intake material selection has no material ids", ErrInvalid)
	}
	seen := make(map[string]bool, len(ids))
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if id == "" {
			return nil, fmt.Errorf("%w: intake material selection has an empty material id", ErrInvalid)
		}
		if strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
			return nil, fmt.Errorf("%w: intake material selection id looks like a path", ErrInvalid)
		}
		keys = append(keys, id)
	}
	return keys, nil
}

func (s *Service) selectMaterials(ctx context.Context, opts WorkerOptions, row store.IntakeRow, rec record, repo config.Repo, ids []string) (intakeagent.Request, func(), error) {
	if err := ctx.Err(); err != nil {
		return intakeagent.Request{}, func() {}, err
	}
	ledger, err := unpack(row)
	if err != nil {
		return intakeagent.Request{}, func() {}, err
	}
	if row.ID == "" || ledger.ID != row.ID || rec.ID != row.ID || ledger.Origin == nil || rec.Origin == nil || *ledger.Origin != *rec.Origin {
		return intakeagent.Request{}, func() {}, fmt.Errorf("%w: intake material selection session mismatch", ErrInvalid)
	}
	req, err := agentRequestHeader(ledger, repo)
	if err != nil {
		return intakeagent.Request{}, func() {}, err
	}
	var dir string
	cleanup := func() {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
	turns, items := agentTurnItems(ledger)
	req.Turns = turns
	keys, err := selectionKeys(ids)
	if err != nil {
		return intakeagent.Request{}, cleanup, err
	}
	if len(keys) > maxSelectedMaterials {
		return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection requests %d materials, limit is %d", len(keys), maxSelectedMaterials)
	}
	positions := make(map[string]int, len(keys))
	for idx, item := range items {
		key := materialLedgerKey(row.ID, ledger.Messages, item)
		if key == "" {
			continue
		}
		positions[key] = idx
	}
	selected := make([]selectedMaterial, 0, len(keys))
	var total int64
	for seq, key := range keys {
		pos, ok := positions[key]
		if !ok {
			return intakeagent.Request{}, cleanup, fmt.Errorf("%w: intake material selection item %d is not in the session ledger", store.ErrNotFound, seq+1)
		}
		first := items[pos]
		sel := selectedMaterial{key: key, name: first.name, ct: first.ct, position: pos}
		if first.id == "" && first.inline != "" {
			decoded, decodeErr := base64.StdEncoding.DecodeString(first.inline)
			if decodeErr != nil || len(decoded) == 0 {
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: inline material %s is unreadable", key)
			}
			sel.inline = true
			sel.data = decoded
			sel.size = int64(len(decoded))
		} else {
			meta, metaErr := s.DB.ReadSessionMaterialMeta(ctx, row.ID, key)
			if metaErr != nil {
				if errors.Is(metaErr, store.ErrNotFound) {
					return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: material %s is missing from session %s: %w", key, row.ID, store.ErrNotFound)
				}
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: read material meta: %w", metaErr)
			}
			sel.size = meta.Size
			if sel.name == "" {
				sel.name = meta.Name
			}
			if sel.ct == "" {
				sel.ct = meta.ContentType
			}
		}
		selected = append(selected, sel)
		total += sel.size
	}
	if total > maxSelectedMaterialBytes {
		return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: %d bytes of materials exceeds the %d byte (20 MiB) budget", total, int64(maxSelectedMaterialBytes))
	}
	byKey := make(map[string]*selectedMaterial, len(selected))
	for idx := range selected {
		byKey[selected[idx].key] = &selected[idx]
	}
	for _, item := range items {
		key := materialLedgerKey(row.ID, ledger.Messages, item)
		if key == "" {
			continue
		}
		ref := &req.Turns[item.msgIndex].Attachments[item.attIndex]
		var name, ct string
		var size int64
		if sel := byKey[key]; sel != nil {
			name, ct, size = sel.name, sel.ct, sel.size
		} else if item.id != "" {
			meta, metaErr := s.DB.ReadSessionMaterialMeta(ctx, row.ID, item.id)
			switch {
			case metaErr == nil:
				name, ct, size = meta.Name, meta.ContentType, meta.Size
			case errors.Is(metaErr, store.ErrNotFound):
				name, ct = item.name, item.ct
			default:
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: read material meta: %w", metaErr)
			}
		} else {
			name, ct = item.name, item.ct
		}
		if name == "" {
			name = key
		}
		ref.Name = name
		ref.Kind = attachmentKind(ct, name)
		ref.Size = size
	}
	for _, sel := range selected {
		var data []byte
		if sel.inline {
			data = sel.data
		} else {
			matRow, readErr := s.DB.ReadSessionMaterial(ctx, row.ID, sel.key)
			if readErr != nil {
				cleanup()
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: material %s: %w", sel.key, readErr)
			}
			if !materialDigestOK(matRow) {
				cleanup()
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: material %s: %w", sel.key, ErrMaterialDigest)
			}
			if int64(len(matRow.Data)) != sel.size {
				cleanup()
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: material %s: %w", sel.key, ErrMaterialDigest)
			}
			if len(matRow.Data) == 0 {
				cleanup()
				return intakeagent.Request{}, cleanup, fmt.Errorf("intake material selection: material %s is empty", sel.key)
			}
			data = matRow.Data
		}
		first := items[sel.position]
		path, writeErr := writeMaterialFile(opts, &dir, materialFileName(sel.key, first.msgIndex, first.attIndex, sel.name), data)
		if writeErr != nil {
			cleanup()
			return intakeagent.Request{}, cleanup, writeErr
		}
		ref := &req.Turns[first.msgIndex].Attachments[first.attIndex]
		ref.Path = path
		ref.Size = int64(len(data))
	}
	return req, cleanup, nil
}
