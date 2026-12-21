package server

// Per-issue segmented body store (#636). Execution originals are kept
// permanently: no age-based deletion, no summary-only residue. Bodies
// larger than the inline limit and originals streamed past the single
// event transfer limit are stored as Zstandard (level 3) compressed,
// self-describing segments under the issue's archive directory, rolled
// so one segment holds at most segMaxOriginal bytes of original text.
// The archive header itself records every segment's file, scope, the
// event IDs it covers, original and compressed byte counts and the
// SHA-256 over the original bytes — no separate index can drift. A
// segment file is written through the same staged-verify-rename path as
// the archive, so a half-written segment never replaces a good one, and
// a header never references a segment before the segment fully exists.
// Reading verifies every segment end to end: a corrupt or missing
// segment is a loud error, never silent truncation.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	// segMaxOriginalDef is the segment roll bound: one segment carries at
	// most this many bytes of original text (32 MiB trial starting
	// point); a longer run opens further segments. A variable only so
	// tests can exercise the roll with a small bound.
	segMaxOriginalDef = 32 << 20
	// segBodyMin: bodies below this size stay inline in the issue's
	// gzip archive record — an ordinary log line gains nothing from a
	// segment; bodies at or above it move into segments.
	segBodyMin = 512 << 10
	// segScopeIssue is the default attribution scope of a segment: the
	// issue's own record. Private conversations and other scopes share
	// the same store without changing the semantics.
	segScopeIssue = "issue"
	// segStagingDir holds streaming uploads until they verify.
	segStagingDir = "staging"
)

// segMaxOriginal is the live roll bound; a test may shrink it.
var segMaxOriginal = int64(segMaxOriginalDef)

// archiveSegment is one compressed segment's entry in the archive
// header. File is relative to the issue's segments directory; IDs lists
// exactly the event IDs whose bodies the segment holds; Original is the
// uncompressed byte count, Compressed the file's size on disk and
// SHA256 the lowercase hex digest over the original bytes.
type archiveSegment struct {
	File       string   `json:"file"`
	Scope      string   `json:"scope"`
	IDs        []string `json:"ids"`
	Original   int64    `json:"original_bytes"`
	Compressed int64    `json:"compressed_bytes"`
	SHA256     string   `json:"sha256"`
}

// segmentBody is the on-disk, self-describing segment content.
type segmentBody struct {
	Scope  string            `json:"scope"`
	Bodies map[string]string `json:"bodies"`
}

func (s *Server) segDir(project, issue string) string {
	return filepath.Join(s.iaDir(project, issue), "segments")
}

// encodeSegment compresses one segment body with Zstandard level 3
// (SpeedDefault), the agreed trial default.
func encodeSegment(seg segmentBody) ([]byte, error) {
	b, err := json.Marshal(seg)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	z, err := zstd.NewWriter(&buf, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, err
	}
	if _, err = z.Write(b); err != nil {
		return nil, err
	}
	if err = z.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeSegment decompresses and fully verifies one segment file's
// stream, then checks its own recorded scope and body keys against the
// header entry. A truncated, corrupt or mismatching segment is an
// error — never a partial read.
func decodeSegment(path string, seg archiveSegment) (segmentBody, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return segmentBody{}, err
	}
	if int64(len(b)) != seg.Compressed {
		return segmentBody{}, fmt.Errorf("segment %s is %d bytes, header records %d", seg.File, len(b), seg.Compressed)
	}
	z, err := zstd.NewReader(bytes.NewReader(b))
	if err != nil {
		return segmentBody{}, err
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		return segmentBody{}, err
	}
	if int64(len(raw)) != seg.Original {
		return segmentBody{}, fmt.Errorf("segment %s expands to %d bytes, header records %d", seg.File, len(raw), seg.Original)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != seg.SHA256 {
		return segmentBody{}, fmt.Errorf("segment %s content digest mismatch", seg.File)
	}
	var body segmentBody
	if err = json.Unmarshal(raw, &body); err != nil {
		return segmentBody{}, err
	}
	if seg.Scope != "" && body.Scope != seg.Scope {
		return segmentBody{}, fmt.Errorf("segment %s scope %q does not match its header %q", seg.File, body.Scope, seg.Scope)
	}
	if len(body.Bodies) != len(seg.IDs) {
		return segmentBody{}, fmt.Errorf("segment %s holds %d bodies, header lists %d", seg.File, len(body.Bodies), len(seg.IDs))
	}
	for _, id := range seg.IDs {
		if _, ok := body.Bodies[id]; !ok {
			return segmentBody{}, fmt.Errorf("segment %s misses body %s", seg.File, id)
		}
	}
	return body, nil
}

// segFileNum extracts the monotonic number of a managed segment name
// (seg-%06d.json.zst); anything else is not reclaimable residue and
// never overwritten.
func segFileNum(name string) (int64, bool) {
	if !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".json.zst") {
		return 0, false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".json.zst")
	if len(mid) != 6 {
		return 0, false
	}
	var n int64
	for _, c := range mid {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}

// nextSegName picks the next free segment number from the segments
// directory itself, so an orphaned file from an aborted round can never
// be overwritten by a later round.
func nextSegName(dir string) (string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	max := int64(0)
	for _, e := range ents {
		if n, ok := segFileNum(e.Name()); ok && n > max {
			max = n
		}
	}
	return fmt.Sprintf("seg-%06d.json.zst", max+1), nil
}

// writeSegmentFile stages one segment through tempwrite, verifies the
// staged copy by full decompression and byte comparison against a
// re-encoding, and only then renames it into place — the same atomic
// publish contract as the archive itself.
func (s *Server) writeSegmentFile(dir, name string, seg segmentBody) (archiveSegment, error) {
	raw, err := json.Marshal(seg)
	if err != nil {
		return archiveSegment{}, err
	}
	sum := sha256.Sum256(raw)
	want, err := encodeSegment(seg)
	if err != nil {
		return archiveSegment{}, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return archiveSegment{}, err
	}
	stage := filepath.Join(dir, name+".new")
	if err := tempwrite.Save(stage, filepath.Join(s.root, "tmp"), 0o600, func(w io.Writer) error {
		_, err := w.Write(want)
		return err
	}); err != nil {
		return archiveSegment{}, err
	}
	got, err := os.ReadFile(stage)
	if err != nil || !bytes.Equal(got, want) {
		os.Remove(stage)
		if err == nil {
			err = fmt.Errorf("staged segment content mismatch")
		}
		return archiveSegment{}, err
	}
	ids := make([]string, 0, len(seg.Bodies))
	for id := range seg.Bodies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	meta := archiveSegment{File: name, Scope: seg.Scope, IDs: ids, Original: int64(len(raw)), Compressed: int64(len(want)), SHA256: hex.EncodeToString(sum[:])}
	if _, err = decodeSegment(stage, meta); err != nil {
		os.Remove(stage)
		return archiveSegment{}, err
	}
	if err = os.Rename(stage, filepath.Join(dir, name)); err != nil {
		os.Remove(stage)
		return archiveSegment{}, err
	}
	return meta, nil
}

// appendSegments writes pending bodies as new immutable segment files
// (rolling at segMaxOriginal original bytes), appending their header
// entries. Segment files are written first; the caller persists the
// header afterwards, so the header never references a missing segment.
// A failed write leaves no header change — the caller aborts the round
// with every source intact, and the next round allocates fresh names.
func (s *Server) appendSegments(dir string, scope string, bodies map[string]string, a *issueArchive) error {
	if len(bodies) == 0 {
		return nil
	}
	ids := make([]string, 0, len(bodies))
	for id := range bodies {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	pending := map[string]string{}
	var pendingBytes int64
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		name, err := nextSegName(dir)
		if err != nil {
			return err
		}
		meta, err := s.writeSegmentFile(dir, name, segmentBody{Scope: scope, Bodies: pending})
		if err != nil {
			return err
		}
		a.Segments = append(a.Segments, meta)
		pending = map[string]string{}
		pendingBytes = 0
		return nil
	}
	for _, id := range ids {
		b := int64(len(bodies[id]))
		if pendingBytes > 0 && pendingBytes+b > segMaxOriginal {
			if err := flush(); err != nil {
				return err
			}
		}
		pending[id] = bodies[id]
		pendingBytes += b
	}
	return flush()
}

// verifySegments verifies every header-listed segment end to end and
// reattaches its bodies to the archive's events: a query or a replay
// verdict sees the record exactly as it was authored, whatever the
// on-disk compression. An unreferenced extra segment file on disk is
// an orphan from an aborted round — harmless, never read.
func verifySegments(dir string, a *issueArchive) error {
	for _, seg := range a.Segments {
		if !segFileNumValid(seg.File) {
			return fmt.Errorf("archive segment name %q is not a managed segment", seg.File)
		}
		body, err := decodeSegment(filepath.Join(dir, seg.File), seg)
		if err != nil {
			return err
		}
		for id, text := range body.Bodies {
			for i := range a.Events {
				if a.Events[i].ID == id && a.Events[i].Text == "" {
					a.Events[i].Text = text
					break
				}
			}
		}
	}
	return nil
}

func segFileNumValid(name string) bool {
	_, ok := segFileNum(name)
	return ok
}

// segIDValid guards a streaming upload's staged name: only a lowercase
// hex event ID can enter a staged path, so no traversal or foreign
// name ever leaves the staging directory.
func segIDValid(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// StageBodyChunk appends one streamed chunk of an original to the
// issue's staging copy at the given offset. A chunk at offset 0 starts
// a fresh staging copy; a later chunk may land only at the current end.
// The staged copy is a recoverable duplicate: nothing is published,
// referenced or reclaimed until publishBodies verifies it in full, and
// any failure — disconnection, process exit, a short write — leaves the
// staged bytes untouched for resumption. The returned count is what
// this call durably appended.
func (s *Server) StageBodyChunk(project, issue, id string, offset int64, r io.Reader) (int64, error) {
	if !segIDValid(id) {
		return 0, fmt.Errorf("staging: invalid body id")
	}
	if offset < 0 {
		return 0, fmt.Errorf("staging: negative offset")
	}
	dir := filepath.Join(s.segDir(project, issue), segStagingDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return 0, fmt.Errorf("staging: %w", err)
	}
	path := filepath.Join(dir, id)
	flag := os.O_WRONLY | os.O_CREATE
	if offset == 0 {
		flag |= os.O_TRUNC
	} else {
		info, err := os.Lstat(path)
		if err != nil {
			return 0, fmt.Errorf("staging: %w", err)
		}
		if !info.Mode().IsRegular() || info.Size() != offset {
			return 0, fmt.Errorf("staging: offset %d does not match the staged copy (%d bytes)", offset, info.Size())
		}
		// The chunk lands exactly at the verified end, never over the
		// bytes already staged.
		flag |= os.O_APPEND
	}
	f, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return 0, fmt.Errorf("staging: %w", err)
	}
	defer f.Close()
	n, err := io.Copy(f, r)
	if err != nil {
		return n, fmt.Errorf("staging: %w", err)
	}
	return n, nil
}

// bodyManifest is one streamed original's identity: its event ID, the
// attribution scope it belongs to, the expected original byte count and
// the lowercase hex SHA-256 over those bytes.
type bodyManifest struct {
	ID       string `json:"id"`
	Scope    string `json:"scope,omitempty"`
	Original int64  `json:"original_bytes"`
	SHA256   string `json:"sha256"`
}

// publishBodies verifies each staged copy against its manifest (size
// and digest, fully read), then integrates the bodies into the segment
// store and the archive header through one atomic publish: segments
// written and verified first, the header persisted and verified second,
// and only then the staged copies reclaimed. A verification failure or
// a write failure keeps every staged copy and the good archive exactly
// as they were, with the failing phase named in the error. An event ID
// already carrying a published body is a dedupe when the digest matches
// and an explicit conflict when it differs — never a silent replacement.
func (s *Server) publishBodies(project, issue string, manifest []bodyManifest) error {
	if len(manifest) == 0 {
		return nil
	}
	stageDir := filepath.Join(s.segDir(project, issue), segStagingDir)
	// The header is the authority on what is already published: an
	// archive read failure stops the publish with every staged copy
	// intact. A body already published dedupes or conflicts on the
	// manifest digest alone — it never needs its staged bytes again.
	s.archive.Lock()
	defer s.archive.Unlock()
	a, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if !have {
		a = issueArchive{Project: project, Issue: issue, Phase: "compressed", Prints: map[string]string{}}
	}
	published, err := s.publishedBodies(s.segDir(project, issue), &a)
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	type pending struct {
		m    bodyManifest
		raw  []byte
		path string
	}
	pend := []pending{}
	seen := map[string]bool{}
	for _, m := range manifest {
		if seen[m.ID] {
			return fmt.Errorf("verify: duplicate body %s in the publish manifest", m.ID)
		}
		seen[m.ID] = true
		if !segIDValid(m.ID) {
			return fmt.Errorf("verify: invalid body id %q", m.ID)
		}
		if m.Original < 0 || !digestHex(m.SHA256) {
			return fmt.Errorf("verify: body %s has an invalid size or digest", m.ID)
		}
		scope := m.Scope
		if scope == "" {
			scope = segScopeIssue
		}
		if old, ok := published[m.ID]; ok {
			if old != m.SHA256 {
				return fmt.Errorf("publish: body conflict: %s is already published with another content", m.ID)
			}
			continue // exact replay of a confirmed publish: dedupe
		}
		path := filepath.Join(stageDir, m.ID)
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("verify: body %s has no staged copy: %w", m.ID, err)
		}
		if int64(len(raw)) != m.Original {
			return fmt.Errorf("verify: body %s is %d bytes, the manifest records %d", m.ID, len(raw), m.Original)
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != m.SHA256 {
			return fmt.Errorf("verify: body %s digest mismatch", m.ID)
		}
		pend = append(pend, pending{m: bodyManifest{ID: m.ID, Scope: scope, Original: m.Original, SHA256: m.SHA256}, raw: raw, path: path})
	}
	// Phase two — segments first, then the header; a failure keeps the
	// staged copies for the next attempt.
	byScope := map[string]map[string]string{}
	for _, pg := range pend {
		scope := pg.m.Scope
		if byScope[scope] == nil {
			byScope[scope] = map[string]string{}
		}
		byScope[scope][pg.m.ID] = string(pg.raw)
	}
	for scope, bodies := range byScope {
		if err = s.appendSegments(s.segDir(project, issue), scope, bodies, &a); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
	}
	if len(byScope) > 0 {
		if err = s.saveArchive(s.iaDir(project, issue), a); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
	}
	// Phase three — reclaim only after the record durably carries the
	// bodies; a failed removal is retried by the next identical publish.
	for _, pg := range pend {
		if err = os.Remove(pg.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("reclaim: %w", err)
		}
	}
	return nil
}

// digestHex reports a lowercase hex SHA-256 digest.
func digestHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// publishedBodies maps every body the archive header references to its
// own content digest, so a publish can dedupe or conflict without its
// staged bytes. The header records each segment's digest over the whole
// segment, so the per-body digests come from decoding the segments —
// a corrupt segment fails the publish loudly instead of misjudging.
func (s *Server) publishedBodies(dir string, a *issueArchive) (map[string]string, error) {
	out := map[string]string{}
	for _, seg := range a.Segments {
		body, err := decodeSegment(filepath.Join(dir, seg.File), seg)
		if err != nil {
			return nil, err
		}
		for id, text := range body.Bodies {
			sum := sha256.Sum256([]byte(text))
			out[id] = hex.EncodeToString(sum[:])
		}
	}
	return out, nil
}

// ReadBody returns one archived original's bytes by its event ID. A
// missing body is (nil, false, nil) — an explicit "unknown", never a
// fabricated empty value — and a corrupt archive or segment is a loud
// error naming the record.
func (s *Server) ReadBody(project, issue, id string) ([]byte, bool, error) {
	a, have, err := loadArchive(filepath.Join(s.iaDir(project, issue), issueArchiveFile))
	if err != nil || !have {
		return nil, false, err
	}
	for _, seg := range a.Segments {
		for _, sid := range seg.IDs {
			if sid != id {
				continue
			}
			body, err := decodeSegment(filepath.Join(s.segDir(project, issue), seg.File), seg)
			if err != nil {
				return nil, false, fmt.Errorf("工单归档损坏: %s", Safe(err))
			}
			text, ok := body.Bodies[id]
			if !ok {
				return nil, false, nil
			}
			return []byte(text), true, nil
		}
	}
	return nil, false, nil
}
