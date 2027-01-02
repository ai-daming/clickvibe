package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// Private intake archive (#641) -------------------------------------------
//
// The Server persists, per private conversation, every pre-issue fact the
// Connector and Intake send: original messages, draft versions, model
// calls with their inputs, outputs, tool results, materials, native
// session evidence and usage, confirmations/refusals and attachment
// bytes. Records are key-idempotent so archival retries never duplicate
// facts; visibility follows the original conversation — a read outside
// the record's scope, including one driven by an Issue binding, is
// refused. This is persistence only: wiring capture and authentication
// into Connector and Intake happens in their own packages.

const (
	// intakeArchiveRoot is the managed top-level directory.
	intakeArchiveRoot = "intake_archive"
	// Read-back page clamping, mirroring the board's pattern.
	intakeArchiveDefaultLimit = 100
	intakeArchiveMaxLimit     = 500
)

// intakeArchiveDir returns the per-conversation record directory. The
// hash covers the whole scope, so two conversations that differ in any
// identity field never share a directory.
func (s *Server) intakeArchiveDir(scope p.IntakeScope) string {
	return filepath.Join(s.root, intakeArchiveRoot, "conversations",
		hash(scope.Channel, scope.Conversation, scope.User, scope.Project, scope.Chat, scope.Bot, scope.Root))
}

func intakeAttachmentsDir(root string) string {
	return filepath.Join(root, intakeArchiveRoot, "attachments")
}

func intakeRecordPath(s *Server, scope p.IntakeScope, key string) string {
	return filepath.Join(s.intakeArchiveDir(scope), hash(key)+".json")
}

// readIntakeRecord reads and validates one existing record. A missing
// file reports exists=false; a malformed or out-of-scope record is an
// error, never treated as absent (which would let a write overwrite it).
func readIntakeRecord(path string, scope p.IntakeScope) (p.IntakeRecord, bool, error) {
	var rec p.IntakeRecord
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return rec, false, fmt.Errorf("malformed archived intake record: %w", err)
	}
	if err := rec.Validate(); err != nil {
		return rec, false, fmt.Errorf("malformed archived intake record: %w", err)
	}
	if rec.Scope != scope {
		return rec, false, errors.New("malformed archived intake record: scope mismatch")
	}
	return rec, true, nil
}

// archiveIntakeLocked writes one record under the archive lock: an
// already archived key accepts only identical content and otherwise
// conflicts, keeping the original authoritative. Caller holds s.archive.
func (s *Server) archiveIntakeLocked(r p.IntakeRecord) error {
	path := intakeRecordPath(s, r.Scope, r.Key)
	old, exists, err := readIntakeRecord(path, r.Scope)
	if err != nil {
		return err
	}
	if exists {
		if !old.SameContent(r) {
			return p.ErrIntakeKeyConflict
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return s.atomicWrite(path, r)
}

// ArchiveIntake persists one private fact. The per-key file name is
// stable, so a retry is decided by reading the existing record: same
// content is a no-op, different content is a conflict and the original
// stays authoritative. Attachment records are created only by
// ArchiveIntakeAttachment, so this entry point cannot mint a reference to
// bytes stored for another conversation.
func (s *Server) ArchiveIntake(ctx context.Context, r p.IntakeRecord) error {
	if err := r.Validate(); err != nil {
		return err
	}
	// Attachment references are minted only by the byte store; a gap marker
	// (Kind attachment with no payload and a Missing reason) is allowed so a
	// missing original can be recorded honestly without inventing bytes.
	if r.Kind == p.IntakeKindAttachment && r.Attachment != nil {
		return p.ErrIntakeRecord
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	return s.archiveIntakeLocked(r)
}

// verifyAttachmentFile confirms exact bytes and regular-file identity for
// one content-addressed attachment.
func verifyAttachmentFile(path, digest string, size int64) error {
	f, info, err := openRegularNoFollow(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if size >= 0 && info.Size() != size {
		return fmt.Errorf("stored attachment size mismatch: %s", digest)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("stored attachment digest mismatch: %s", digest)
	}
	return nil
}

// ensureIntakeAttachmentBytesLocked places staged bytes at their digest
// path if not stored yet; existing bytes are verified and left untouched.
// Caller holds s.archive. A missing stored file may be restored by an
// idempotent retry of the same record.
func (s *Server) ensureIntakeAttachmentBytesLocked(digest, stagedPath string, size int64) error {
	dir := intakeAttachmentsDir(s.root)
	dst := filepath.Join(dir, digest)
	info, err := os.Lstat(dst)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("stored attachment is not a regular file: %s", digest)
		}
		return verifyAttachmentFile(dst, digest, size)
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Rename(stagedPath, dst)
}

// ArchiveIntakeAttachment stores original bytes once under their SHA-256
// digest and records the fact under key. Re-submission of identical bytes
// and metadata for the same key is a no-op; different bytes or metadata
// are a conflict and the original record/bytes stay authoritative. A
// failed read leaves neither bytes nor a record.
func (s *Server) ArchiveIntakeAttachment(ctx context.Context, scope p.IntakeScope, key string, meta p.IntakeAttachmentMeta, r io.Reader) (p.IntakeAttachment, error) {
	if err := scope.Valid(); err != nil {
		return p.IntakeAttachment{}, err
	}
	if key == "" || r == nil {
		return p.IntakeAttachment{}, p.ErrIntakeRecord
	}
	if err := ctx.Err(); err != nil {
		return p.IntakeAttachment{}, err
	}
	s.sweepTemp()
	lock, tmp, err := tempwrite.Create(filepath.Join(s.root, "tmp"), tempwrite.DirPrefix)
	if err != nil {
		return p.IntakeAttachment{}, err
	}
	defer func() { tempwrite.Note(tempwrite.Finish(lock, tmp)) }()
	payload := filepath.Join(tmp, tempwrite.PayloadName)
	f, err := os.OpenFile(payload, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return p.IntakeAttachment{}, err
	}
	h := sha256.New()
	size, err := io.Copy(io.MultiWriter(f, h), r)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(payload, 0o600)
	}
	if err != nil {
		return p.IntakeAttachment{}, err
	}
	if err := ctx.Err(); err != nil {
		return p.IntakeAttachment{}, err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	candidate := p.IntakeRecord{
		Scope: scope, Key: key, Kind: p.IntakeKindAttachment,
		Attachment: &p.IntakeAttachment{
			Digest: digest, Name: meta.Name, ContentType: meta.ContentType, Size: size,
		},
	}
	if err := candidate.Validate(); err != nil {
		return p.IntakeAttachment{}, err
	}
	s.archive.Lock()
	defer s.archive.Unlock()
	path := intakeRecordPath(s, scope, key)
	old, exists, err := readIntakeRecord(path, scope)
	if err != nil {
		return p.IntakeAttachment{}, err
	}
	if exists {
		if !old.SameContent(candidate) {
			return p.IntakeAttachment{}, p.ErrIntakeKeyConflict
		}
		if err := s.ensureIntakeAttachmentBytesLocked(digest, payload, size); err != nil {
			return p.IntakeAttachment{}, err
		}
		return *old.Attachment, nil
	}
	if err := s.ensureIntakeAttachmentBytesLocked(digest, payload, size); err != nil {
		return p.IntakeAttachment{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return p.IntakeAttachment{}, err
	}
	if err := s.atomicWrite(path, candidate); err != nil {
		return p.IntakeAttachment{}, err
	}
	return *candidate.Attachment, nil
}

// IntakeAttachment returns attachment or archived native-session bytes,
// but only when the given conversation's archive actually references the
// digest. Knowing a digest alone never grants access, and neither does an
// Issue binding: scope is the original conversation, nothing else.
func (s *Server) IntakeAttachment(ctx context.Context, scope p.IntakeScope, digest string) ([]byte, error) {
	if err := scope.Valid(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !p.ValidIntakeDigest(digest) {
		return nil, p.ErrIntakeScope
	}
	referenced, err := s.intakeDigestReferenced(scope, digest)
	if err != nil {
		return nil, err
	}
	if !referenced {
		return nil, p.ErrIntakeForbidden
	}
	dst := filepath.Join(intakeAttachmentsDir(s.root), digest)
	f, _, err := openRegularNoFollow(dst)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("%w: %s", p.ErrIntakeAttachmentMissing, digest)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, fmt.Errorf("attachment digest mismatch: %s", digest)
	}
	return b, nil
}

// intakeDigestReferenced reports whether one of the conversation's own
// records references the digest.
func (s *Server) intakeDigestReferenced(scope p.IntakeScope, digest string) (bool, error) {
	rows, err := s.intakeAllRecords(scope)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(r p.IntakeRecord) bool {
		return r.Attachment != nil && r.Attachment.Digest == digest
	}), nil
}

// intakeAllRecords decodes and validates every record of one conversation
// in filename order. A missing directory is an empty archive, not an
// error; a malformed or misfiled record fails the whole read — no partial
// success.
func (s *Server) intakeAllRecords(scope p.IntakeScope) ([]p.IntakeRecord, error) {
	rows, err := entries[p.IntakeRecord](s.intakeArchiveDir(scope))
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Scope != scope {
			return nil, errors.New("malformed archived intake record: scope mismatch")
		}
		if err := rows[i].Validate(); err != nil {
			return nil, fmt.Errorf("malformed archived intake record: %w", err)
		}
	}
	return rows, nil
}

// IntakeRecords serves the read-back query over one conversation's
// private facts, oldest first by Seq then key. The filter is scoped to
// exactly one conversation; there is no cross-conversation or Issue-based
// query, so a project reader or an Issue binding cannot enumerate private
// bodies.
func (s *Server) IntakeRecords(ctx context.Context, f p.IntakeArchiveFilter) ([]p.IntakeRecord, error) {
	if err := f.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows, err := s.intakeAllRecords(f.Scope)
	if err != nil {
		return nil, err
	}
	// #1194: the call's credential-selection record is an admin-only
	// sidecar. Ordinary read-back keeps the record valid but serves no
	// credential attribution — the trim happens here, at the one public
	// re-serialization surface, together with the writer that archives it.
	admin := adminRequest(ctx)
	out := make([]p.IntakeRecord, 0, len(rows))
	for _, r := range rows {
		if !admin && r.Call != nil {
			r.Call.CredentialSelection = nil
		}
		if f.Kind != "" && r.Kind != f.Kind {
			continue
		}
		if f.Key != "" && r.Key != f.Key {
			continue
		}
		if r.Seq < f.FromSeq {
			continue
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Seq != out[j].Seq {
			return out[i].Seq < out[j].Seq
		}
		return out[i].Key < out[j].Key
	})
	// After is an opaque cursor: a record Key from a previous page. It
	// excludes itself; an unknown cursor is a rejected filter.
	if f.After != "" {
		idx := slices.IndexFunc(out, func(r p.IntakeRecord) bool { return r.Key == f.After })
		if idx < 0 {
			return nil, p.ErrIntakeScope
		}
		out = out[idx+1:]
	}
	limit := intakeArchiveDefaultLimit
	if f.Limit > 0 {
		limit = min(f.Limit, intakeArchiveMaxLimit)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// The Server implements the complete shared private archive contract.
var _ p.IntakeArchive = (*Server)(nil)
