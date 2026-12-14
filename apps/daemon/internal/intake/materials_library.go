package intake

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	MaterialRoleOriginal = "original"
	MaterialRoleDerived  = "derived"
	MaterialRoleArtifact = "artifact"
	MaterialReceived     = "received"
	MaterialParsing      = "parsing"
	MaterialReady        = "ready"
	MaterialFragment     = "fragment"
	MaterialPartial      = "partial"
	MaxMaterialBytes     = 50 << 20
)

var materialStates = map[string]bool{
	MaterialReceived: true, MaterialParsing: true, MaterialReady: true,
	MaterialFragment: true, MaterialPartial: true,
}

var materialRoles = map[string]bool{MaterialRoleOriginal: true, MaterialRoleDerived: true, MaterialRoleArtifact: true}

var ErrMaterialDigest = errors.New("intake: material digest mismatch")

type MaterialView struct {
	ID          string `json:"id"`
	IntakeID    string `json:"intake_id,omitempty"`
	ParentID    string `json:"parent_id,omitempty"`
	Role        string `json:"role,omitempty"`
	Name        string `json:"name"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	State       string `json:"state"`
	Locator     string `json:"locator,omitempty"`
	Version     int    `json:"version"`
	Source      string `json:"source"`
	Author      string `json:"author"`
	Visibility  string `json:"visibility"`
	CreatedAt   int64  `json:"created_at"`
}

type MaterialUpload struct {
	Name        string
	ContentType string
	ParentID    string
	OperationID string
	CreateKey   string
	Repo        string
	Data        []byte
}

type MaterialRegistration struct {
	Name        string
	ContentType string
	ParentID    string
	Role        string
	State       string
	Locator     string
	OperationID string
	Data        []byte
}

func materialView(m store.MaterialRow) MaterialView {
	source := "connector"
	if m.Owner != "" {
		source = "web"
	}
	return MaterialView{ID: m.ID, IntakeID: m.IntakeID, ParentID: m.ParentID, Role: m.Role, Name: m.Name,
		ContentType: m.ContentType, Size: m.Size, SHA256: m.SHA256, State: m.State, Locator: m.Locator,
		Version: m.Version, Source: source, Author: m.Author, Visibility: "session", CreatedAt: m.CreatedAt}
}

func validOperationID(id string) bool {
	return id != "" && len(id) <= maxIDLen && !strings.ContainsFunc(id, func(ch rune) bool { return unicode.IsControl(ch) || unicode.IsSpace(ch) })
}

func validMaterialContentType(ct string) bool {
	return len(ct) <= 127 && !strings.ContainsFunc(ct, unicode.IsControl)
}

func newMaterialID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate intake material id: %w", err)
	}
	return "mat_" + hex.EncodeToString(buf), nil
}

func materialDigestOK(m store.MaterialRow) bool {
	sum := sha256.Sum256(m.Data)
	return hex.EncodeToString(sum[:]) == m.SHA256
}

func replayMaterial(m store.MaterialRow, name, contentType, parentID, role, locator, digest string) (MaterialView, error) {
	if m.Name != name || m.ContentType != contentType || m.ParentID != parentID || m.Role != role || m.SHA256 != digest {
		return MaterialView{}, store.ErrConflict
	}
	if role != MaterialRoleOriginal && m.Locator != locator {
		return MaterialView{}, store.ErrConflict
	}
	return materialView(m), nil
}

func insertMaterial(tx *store.Tx, view *MaterialView, m store.MaterialRow) error {
	id, err := newMaterialID()
	if err != nil {
		return err
	}
	m.ID = id
	m.Size = int64(len(m.Data))
	version := 1
	if m.ParentID != "" {
		p, err := tx.MaterialMeta(m.ParentID)
		if err != nil {
			return err
		}
		version = p.Version + 1
	}
	m.Version = version
	if m.State == "" {
		m.State = MaterialReceived
	}
	if err := tx.InsertMaterial(m); err != nil {
		return err
	}
	*view = materialView(m)
	return nil
}

func materialParentInSession(tx *store.Tx, sessionID, parentID string) error {
	if parentID == "" {
		return nil
	}
	p, err := tx.MaterialMeta(parentID)
	if err != nil {
		return err
	}
	if p.IntakeID != sessionID {
		return store.ErrNotFound
	}
	return nil
}

func materialParentUnboundWeb(tx *store.Tx, owner, createKey, repo, parentID string) error {
	if parentID == "" {
		return nil
	}
	p, err := tx.MaterialMeta(parentID)
	if err != nil {
		return err
	}
	if p.IntakeID != "" || p.Owner != owner || p.CreateKey != createKey || !strings.EqualFold(p.Repo, repo) {
		return store.ErrNotFound
	}
	return nil
}

func materialParentUnboundChannel(tx *store.Tx, origin Origin, repo, parentID string) error {
	if parentID == "" {
		return nil
	}
	p, err := tx.MaterialMeta(parentID)
	if err != nil {
		return err
	}
	if p.IntakeID != "" || p.Connector != origin.Connector || p.Conversation != origin.Conversation ||
		p.Requester != origin.Requester || !strings.EqualFold(p.Repo, repo) {
		return store.ErrNotFound
	}
	return nil
}

func materialSource(row store.IntakeRow) (owner, connector, conversation, requester string, err error) {
	if row.Owner != "" {
		return row.Owner, "", "", "", nil
	}
	rec, err := unpack(row)
	if err != nil {
		return "", "", "", "", err
	}
	if rec.Origin == nil {
		return "", "", "", "", fmt.Errorf("%w: session origin", ErrInvalid)
	}
	return "", rec.Origin.Connector, rec.Origin.Conversation, rec.Origin.Requester, nil
}

func materialAuthor(owner, requester string) string {
	if owner != "" {
		return owner
	}
	return requester
}

func legacyMaterialID(sessionID, messageID string, index int) string {
	sum := sha256.Sum256([]byte(sessionID + "\x00" + messageID + "\x00" + strconv.Itoa(index)))
	return "leg_" + hex.EncodeToString(sum[:16])
}

func materializeLegacyAttachments(tx *store.Tx, row store.IntakeRow) error {
	rec, err := unpack(row)
	if err != nil {
		return err
	}
	for _, message := range rec.Messages {
		for j := range message.Attachments {
			a := message.Attachments[j]
			if a.ID != "" || a.DataBase64 == "" {
				continue
			}
			id := legacyMaterialID(row.ID, message.ID, j)
			if _, err := tx.MaterialMeta(id); err == nil {
				continue
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			data, err := base64.StdEncoding.DecodeString(a.DataBase64)
			if err != nil || len(data) == 0 {
				continue
			}
			sum := sha256.Sum256(data)
			name := a.Name
			if !validAttachmentName(name) {
				continue
			}
			author := message.Actor
			if author == "" {
				if row.Owner != "" {
					author = row.Owner
				} else if rec.Origin != nil {
					author = rec.Origin.Requester
				}
			}
			m := store.MaterialRow{
				ID: id, IntakeID: row.ID, Role: MaterialRoleOriginal, Name: name, ContentType: a.ContentType,
				SHA256: hex.EncodeToString(sum[:]), State: MaterialReceived, UploadKey: "legacy:" + id,
				Data: data, Size: int64(len(data)), CreatedAt: message.SentAt, Author: author, Version: 1,
			}
			if row.Owner != "" {
				m.Owner = row.Owner
			} else if rec.Origin != nil {
				m.Connector, m.Conversation, m.Requester = rec.Origin.Connector, rec.Origin.Conversation, rec.Origin.Requester
			}
			if err := tx.InsertMaterial(m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) UploadMaterial(ctx context.Context, scope MaterialScope, sessionID string, in MaterialUpload) (MaterialView, error) {
	if !scope.valid() {
		return MaterialView{}, fmt.Errorf("%w: material scope", ErrInvalid)
	}
	in.Repo = strings.TrimSpace(in.Repo)
	if !validAttachmentName(in.Name) || !validMaterialContentType(in.ContentType) || !validOperationID(in.OperationID) ||
		len(in.Data) == 0 || len(in.Data) > MaxMaterialBytes {
		return MaterialView{}, fmt.Errorf("%w: material upload fields", ErrInvalid)
	}
	sum := sha256.Sum256(in.Data)
	d := hex.EncodeToString(sum[:])
	var view MaterialView
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		if sessionID != "" {
			row, err := tx.Intake(sessionID)
			if err != nil {
				return err
			}
			if err := checkMaterialScope(row, scope); err != nil {
				return err
			}
			if prior, err := tx.MaterialByIntakeOperation(sessionID, in.OperationID); err == nil {
				view, err = replayMaterial(prior, in.Name, in.ContentType, in.ParentID, MaterialRoleOriginal, "", d)
				return err
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := materialParentInSession(tx, sessionID, in.ParentID); err != nil {
				return err
			}
			owner, connector, conversation, requester, err := materialSource(row)
			if err != nil {
				return err
			}
			author := materialAuthor(owner, requester)
			return insertMaterial(tx, &view, store.MaterialRow{
				IntakeID: sessionID, ParentID: in.ParentID, Role: MaterialRoleOriginal, Name: in.Name, ContentType: in.ContentType,
				SHA256: d, UploadKey: in.OperationID, Data: in.Data, CreatedAt: nowMilli(),
				Owner: owner, Connector: connector, Conversation: conversation, Requester: requester, Author: author,
			})
		}
		if scope.Owner != "" {
			if !validOperationID(in.CreateKey) {
				return fmt.Errorf("%w: create key", ErrInvalid)
			}
			if in.Repo == "" {
				return fmt.Errorf("%w: repo required", ErrInvalid)
			}
			if prior, err := tx.MaterialByWebOperation(scope.Owner, in.CreateKey, in.Repo, in.OperationID); err == nil {
				view, err = replayMaterial(prior, in.Name, in.ContentType, in.ParentID, MaterialRoleOriginal, "", d)
				return err
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := materialParentUnboundWeb(tx, scope.Owner, in.CreateKey, in.Repo, in.ParentID); err != nil {
				return err
			}
			return insertMaterial(tx, &view, store.MaterialRow{
				Name: in.Name, ContentType: in.ContentType, SHA256: d, ParentID: in.ParentID, Role: MaterialRoleOriginal,
				Owner: scope.Owner, Repo: in.Repo, CreateKey: in.CreateKey, UploadKey: in.OperationID, Author: scope.Owner, Data: in.Data, CreatedAt: nowMilli(),
			})
		}
		if in.CreateKey != "" {
			return fmt.Errorf("%w: trusted channel upload takes no create key", ErrInvalid)
		}
		if in.Repo == "" {
			return fmt.Errorf("%w: repo required", ErrInvalid)
		}
		if prior, err := tx.MaterialByChannelOperation(scope.Origin.Connector, scope.Origin.Conversation, scope.Origin.Requester, in.Repo, in.OperationID); err == nil {
			view, err = replayMaterial(prior, in.Name, in.ContentType, in.ParentID, MaterialRoleOriginal, "", d)
			return err
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := materialParentUnboundChannel(tx, scope.Origin, in.Repo, in.ParentID); err != nil {
			return err
		}
		return insertMaterial(tx, &view, store.MaterialRow{
			Name: in.Name, ContentType: in.ContentType, SHA256: d, ParentID: in.ParentID, Role: MaterialRoleOriginal, Repo: in.Repo,
			Connector: scope.Origin.Connector, Conversation: scope.Origin.Conversation, Requester: scope.Origin.Requester,
			UploadKey: in.OperationID, Author: scope.Origin.Requester, Data: in.Data, CreatedAt: nowMilli(),
		})
	})
	if err != nil {
		return MaterialView{}, err
	}
	return view, nil
}

func (s *Service) sessionMaterials(ctx context.Context, scope MaterialScope, sessionID string) ([]store.MaterialRow, error) {
	if !scope.valid() {
		return nil, fmt.Errorf("%w: material scope", ErrInvalid)
	}
	var rows []store.MaterialRow
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		row, err := tx.Intake(sessionID)
		if err != nil {
			return err
		}
		if err := checkMaterialScope(row, scope); err != nil {
			return err
		}
		if err := materializeLegacyAttachments(tx, row); err != nil {
			return err
		}
		rows, err = tx.MaterialsByIntake(sessionID)
		return err
	})
	return rows, err
}

func (s *Service) ListMaterials(ctx context.Context, scope MaterialScope, sessionID string) ([]MaterialView, error) {
	rows, err := s.sessionMaterials(ctx, scope, sessionID)
	if err != nil {
		return nil, err
	}
	out := make([]MaterialView, 0, len(rows))
	for _, m := range rows {
		out = append(out, materialView(m))
	}
	return out, nil
}

func (s *Service) MaterialInfo(ctx context.Context, scope MaterialScope, sessionID, id string) (MaterialView, error) {
	rows, err := s.sessionMaterials(ctx, scope, sessionID)
	if err != nil {
		return MaterialView{}, err
	}
	for _, m := range rows {
		if m.ID == id {
			return materialView(m), nil
		}
	}
	return MaterialView{}, store.ErrNotFound
}

func (s *Service) ReadMaterial(ctx context.Context, scope MaterialScope, sessionID, id string) (MaterialView, []byte, error) {
	if !scope.valid() {
		return MaterialView{}, nil, fmt.Errorf("%w: material scope", ErrInvalid)
	}
	var m store.MaterialRow
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		var row store.IntakeRow
		if sessionID != "" {
			loaded, err := tx.Intake(sessionID)
			if err != nil {
				return err
			}
			row = loaded
			if err := checkMaterialScope(row, scope); err != nil {
				return err
			}
		}
		found, err := tx.Material(id)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) || sessionID == "" {
				return err
			}
			if err := materializeLegacyAttachments(tx, row); err != nil {
				return err
			}
			if found, err = tx.Material(id); err != nil {
				return err
			}
		}
		if sessionID != "" && found.IntakeID != sessionID {
			return store.ErrNotFound
		}
		if sessionID == "" {
			if err := materialRowScope(found, scope); err != nil {
				return err
			}
		}
		m = found
		return nil
	})
	if err != nil {
		return MaterialView{}, nil, err
	}
	if !materialDigestOK(m) {
		return MaterialView{}, nil, fmt.Errorf("material %s: %w", m.ID, ErrMaterialDigest)
	}
	return materialView(m), m.Data, nil
}

func (s *Service) MaterialOperation(ctx context.Context, scope MaterialScope, sessionID, repo, createKey, operationID string) (MaterialView, error) {
	if !scope.valid() || !validOperationID(operationID) {
		return MaterialView{}, fmt.Errorf("%w: material operation", ErrInvalid)
	}
	var m store.MaterialRow
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		if sessionID != "" {
			row, err := tx.Intake(sessionID)
			if err != nil {
				return err
			}
			if err := checkMaterialScope(row, scope); err != nil {
				return err
			}
			m, err = tx.MaterialByIntakeOperation(sessionID, operationID)
			return err
		}
		if repo == "" {
			return fmt.Errorf("%w: material operation repo", ErrInvalid)
		}
		if scope.Owner != "" {
			if !validOperationID(createKey) {
				return fmt.Errorf("%w: web operation requires the create key", ErrInvalid)
			}
			found, err := tx.MaterialByWebOperation(scope.Owner, createKey, repo, operationID)
			if err != nil {
				return err
			}
			m = found
			return nil
		}
		found, err := tx.MaterialByChannelOperation(scope.Origin.Connector, scope.Origin.Conversation, scope.Origin.Requester, repo, operationID)
		if err != nil {
			return err
		}
		m = found
		return nil
	})
	if err != nil {
		return MaterialView{}, err
	}
	return materialView(m), nil
}

func (s *Service) RegisterMaterial(ctx context.Context, scope MaterialScope, sessionID string, in MaterialRegistration) (MaterialView, error) {
	if !scope.valid() {
		return MaterialView{}, fmt.Errorf("%w: material scope", ErrInvalid)
	}
	var view MaterialView
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		row, err := tx.Intake(sessionID)
		if err != nil {
			return err
		}
		if err := checkMaterialScope(row, scope); err != nil {
			return err
		}
		view, err = registerMaterial(tx, row, in)
		return err
	})
	return view, err
}

func registerMaterial(tx *store.Tx, row store.IntakeRow, in MaterialRegistration) (MaterialView, error) {
	sessionID := row.ID
	if !materialRoles[in.Role] || !validAttachmentName(in.Name) || !validOperationID(in.OperationID) ||
		!validMaterialContentType(in.ContentType) || len(in.Data) > MaxMaterialBytes {
		return MaterialView{}, fmt.Errorf("%w: material registration fields", ErrInvalid)
	}
	if in.State == "" {
		in.State = MaterialReceived
	}
	if !materialStates[in.State] {
		return MaterialView{}, fmt.Errorf("%w: material state %q", ErrInvalid, in.State)
	}
	sum := sha256.Sum256(in.Data)
	d := hex.EncodeToString(sum[:])
	var view MaterialView
	if prior, err := tx.MaterialByIntakeOperation(sessionID, in.OperationID); err == nil {
		return replayMaterial(prior, in.Name, in.ContentType, in.ParentID, in.Role, in.Locator, d)
	} else if !errors.Is(err, store.ErrNotFound) {
		return MaterialView{}, err
	}
	if in.Role == MaterialRoleDerived && in.ParentID == "" {
		return MaterialView{}, fmt.Errorf("%w: derived material requires a parent", ErrInvalid)
	}
	if err := materialParentInSession(tx, sessionID, in.ParentID); err != nil {
		return MaterialView{}, err
	}
	owner, connector, conversation, requester, srcErr := materialSource(row)
	if srcErr != nil {
		return MaterialView{}, srcErr
	}
	err := insertMaterial(tx, &view, store.MaterialRow{
		IntakeID: sessionID, ParentID: in.ParentID, Role: in.Role, Name: in.Name, ContentType: in.ContentType,
		SHA256: d, State: in.State, Locator: in.Locator, UploadKey: in.OperationID, Data: in.Data, CreatedAt: nowMilli(),
		Owner: owner, Connector: connector, Conversation: conversation, Requester: requester, Author: "assistant",
	})
	return view, err
}

func (s *Service) SetMaterialState(ctx context.Context, scope MaterialScope, sessionID, id, state, locator string) error {
	if !scope.valid() || !materialStates[state] {
		return fmt.Errorf("%w: material state", ErrInvalid)
	}
	row, err := s.DB.ReadIntake(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := checkMaterialScope(row, scope); err != nil {
		return err
	}
	err = s.DB.Change(ctx, func(tx *store.Tx) error {
		m, err := tx.MaterialMeta(id)
		if err != nil {
			return err
		}
		if m.IntakeID != sessionID {
			return store.ErrNotFound
		}
		return tx.SaveMaterialState(id, state, locator)
	})
	return err
}

func (s *Service) CleanupMaterials(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := s.DB.Change(ctx, func(tx *store.Tx) error {
		removed, err := tx.DeleteUnboundMaterials(cutoff.UnixMilli())
		n = removed
		return err
	})
	return n, err
}

func (s *Service) makeAgentRequest(ctx context.Context, o WorkerOptions, row store.IntakeRow, r record, repo config.Repo) (intakeagent.Request, func(), error) {
	return buildAgentRequest(ctx, s.DB, row, o, r, repo)
}

type materialItem struct {
	id, inline, name, ct string
	size                 int64
	msgIndex, attIndex   int
	current              bool
}

func agentRequestHeader(r record, repo config.Repo) (intakeagent.Request, error) {
	if r.Origin == nil || r.Origin.Requester == "" {
		return intakeagent.Request{}, errors.New("intake requester is unavailable")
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
	return req, nil
}

func agentTurnItems(r record) ([]intakeagent.Turn, []materialItem) {
	current := r.ApprovedID
	if r.IssueKey != "" {
		current = ""
	}
	for idx := len(r.Messages) - 1; idx >= 0 && current == ""; idx-- {
		if r.Messages[idx].Role == intakeagent.RoleUser {
			current = r.Messages[idx].ID
		}
	}
	turns := make([]intakeagent.Turn, 0, len(r.Messages))
	var items []materialItem
	for msgIdx, message := range r.Messages {
		turn := intakeagent.Turn{
			MessageID: message.ID, SenderOpenID: message.Actor, Role: message.Role, Text: message.Text,
			CreatedAt: time.UnixMilli(message.SentAt), Handled: message.ID != current,
			AfterPreflight: r.PreflightAt > 0 && message.SentAt > r.PreflightAt,
		}
		turns = append(turns, turn)
		for attIdx, attachment := range message.Attachments {
			ref := intakeagent.AttachmentRef{Name: attachment.Name, Kind: attachmentKind(attachment.ContentType, attachment.Name)}
			turns[msgIdx].Attachments = append(turns[msgIdx].Attachments, ref)
			items = append(items, materialItem{
				id: attachment.ID, inline: attachment.DataBase64, name: attachment.Name,
				ct: attachment.ContentType, msgIndex: msgIdx, attIndex: attIdx, current: message.ID == current,
			})
		}
	}
	return turns, items
}

func materialFileName(id string, msgIndex, attIndex int, name string) string {
	file := sanitizeMaterialName(name)
	if id != "" {
		file = id + "_" + file
	} else {
		file = fmt.Sprintf("%d-%d-%s", msgIndex, attIndex, file)
	}
	if len(file) > 255 {
		file = file[:255]
	}
	return file
}

func writeMaterialFile(o WorkerOptions, dir *string, file string, data []byte) (string, error) {
	if *dir == "" {
		if err := os.MkdirAll(o.AttachmentDir, 0700); err != nil {
			return "", errors.New("prepare private intake attachments")
		}
		created, err := os.MkdirTemp(o.AttachmentDir, "turn-")
		if err != nil {
			return "", errors.New("prepare private intake attachments")
		}
		*dir = created
	}
	path := filepath.Join(*dir, file)
	if err := os.WriteFile(path, data, 0600); err != nil {
		return "", errors.New("write private intake attachment")
	}
	return path, nil
}

func buildAgentRequest(ctx context.Context, db *store.Store, row store.IntakeRow, o WorkerOptions, r record, repo config.Repo) (intakeagent.Request, func(), error) {
	req, err := agentRequestHeader(r, repo)
	if err != nil {
		return intakeagent.Request{}, func() {}, err
	}
	var items []materialItem
	req.Turns, items = agentTurnItems(r)
	var dir string
	cleanup := func() {
		if dir != "" {
			_ = os.RemoveAll(dir)
		}
	}
	const maxFiles = 8
	const maxBytes = 20 << 20
	for i := range items {
		if items[i].id == "" || db == nil {
			continue
		}
		meta, err := db.ReadSessionMaterialMeta(ctx, row.ID, items[i].id)
		if err != nil {
			continue
		}
		if items[i].name == "" {
			items[i].name = meta.Name
			req.Turns[items[i].msgIndex].Attachments[items[i].attIndex].Name = meta.Name
		}
		items[i].size = meta.Size
		ref := &req.Turns[items[i].msgIndex].Attachments[items[i].attIndex]
		if items[i].ct == "" {
			ref.Kind = attachmentKind(meta.ContentType, items[i].name)
		}
		ref.Size = meta.Size
	}
	sort.SliceStable(items, func(a, b int) bool {
		if items[a].current != items[b].current {
			return items[a].current
		}
		if items[a].msgIndex != items[b].msgIndex {
			return items[a].msgIndex > items[b].msgIndex
		}
		return items[a].attIndex > items[b].attIndex
	})
	var count int
	var total int64
	admitted := func(size int64) bool {
		return size > 0 && count < maxFiles && total+size <= maxBytes
	}
	for _, item := range items {
		if item.id == "" && item.inline == "" {
			continue
		}
		var data []byte
		if item.id != "" {
			if db == nil || !admitted(item.size) {
				continue
			}
			m, err := db.ReadSessionMaterial(ctx, row.ID, item.id)
			if err != nil || !materialDigestOK(m) {
				continue
			}
			data = m.Data
		} else {
			size := int64(base64.StdEncoding.DecodedLen(len(item.inline)))
			if !admitted(size) {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(item.inline)
			if err != nil {
				continue
			}
			data = decoded
		}
		if len(data) == 0 {
			continue
		}
		path, writeErr := writeMaterialFile(o, &dir, materialFileName(item.id, item.msgIndex, item.attIndex, item.name), data)
		if writeErr != nil {
			cleanup()
			return intakeagent.Request{}, cleanup, writeErr
		}
		ref := &req.Turns[item.msgIndex].Attachments[item.attIndex]
		ref.Path = path
		ref.Size = int64(len(data))
		count++
		total += int64(len(data))
	}
	return req, cleanup, nil
}

func attachmentKind(contentType, name string) string {
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mediaType, "image/") {
		return intakeagent.AttachmentKindImage
	}
	if contentType == "" && isImageExt(name) {
		return intakeagent.AttachmentKindImage
	}
	return intakeagent.AttachmentKindFile
}

func isImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	}
	return false
}

func sanitizeMaterialName(name string) string {
	cleaned := strings.Map(func(ch rune) rune {
		if ch == '/' || ch == '\\' || unicode.IsControl(ch) || (ch != ' ' && unicode.IsSpace(ch)) {
			return '_'
		}
		return ch
	}, name)
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return "material"
	}
	return cleaned
}
