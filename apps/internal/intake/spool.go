package intake

// Durable local call spool: one directory per captured call, group-addressed
// by the original conversation scope and key, persisted before the model
// runs so a crash or archive outage never loses original input or native
// session bytes. All later archival retries read only these persisted files.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Config.DataDir is the optional Intake state root. When omitted, the durable
// archive spool lives under the user's configuration directory so old
// intake.json files keep working without manual changes.
func intakeDataRoot(cfg Config) string {
	if strings.TrimSpace(cfg.DataDir) != "" {
		return cfg.DataDir
	}
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, "clickvibe-intake")
	}
	return filepath.Join(os.TempDir(), "clickvibe-intake")
}

type callSpool struct {
	root string
}

func newCallSpool(cfg Config) *callSpool {
	return &callSpool{root: filepath.Join(intakeDataRoot(cfg), "call-spool")}
}

func (s *callSpool) entriesDir() string { return filepath.Join(s.root, "entries") }

func spoolDirFor(root string, scope protocol.IntakeScope, key string) string {
	raw, _ := json.Marshal(scope)
	h := sha256.Sum256(append(append(raw, 0), []byte(key)...))
	return filepath.Join(root, "entries", hex.EncodeToString(h[:]))
}

// spoolEnvelope is the local durable form of one pending call record. The
// archive token is a conversation-scoped handoff credential kept beside the
// record so a restarted Intake can send it without a live user round.
type spoolEnvelope struct {
	Record       protocol.IntakeRecord `json:"record"`
	ArchiveToken string                `json:"archive_token,omitempty"`
}

type spoolHandoff struct {
	Version  int `json:"version"`
	Uploaded map[string]struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"uploaded,omitempty"`
}

var spoolActive = struct {
	sync.Mutex
	m map[string]bool
}{m: map[string]bool{}}

func markSpoolActive(dir string) {
	spoolActive.Lock()
	spoolActive.m[dir] = true
	spoolActive.Unlock()
}

func unmarkSpoolActive(dir string) {
	spoolActive.Lock()
	delete(spoolActive.m, dir)
	spoolActive.Unlock()
}

func spoolIsActive(dir string) bool {
	spoolActive.Lock()
	defer spoolActive.Unlock()
	return spoolActive.m[dir]
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

func readSpoolEnvelope(dir string) (spoolEnvelope, error) {
	var env spoolEnvelope
	raw, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		return env, err
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return env, fmt.Errorf("malformed spool record: %w", err)
	}
	if err := env.Record.Validate(); err != nil {
		return env, fmt.Errorf("invalid spool record: %w", err)
	}
	return env, nil
}

func persistSpoolEnvelope(dir string, env spoolEnvelope) error {
	if err := env.Record.Validate(); err != nil {
		return err
	}
	return writeJSONAtomic(filepath.Join(dir, "record.json"), env)
}

func pendingEnvelopeDir(root string) string {
	return filepath.Join(root, "pending")
}

func pendingEnvelopePath(root, dir string) string {
	return filepath.Join(pendingEnvelopeDir(root), filepath.Base(dir)+".json")
}

func persistPendingEnvelope(root, dir string, env spoolEnvelope) error {
	if err := env.Record.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(pendingEnvelopeDir(root), 0o700); err != nil {
		return err
	}
	return writeJSONAtomic(pendingEnvelopePath(root, dir), env)
}

func removePendingEnvelope(root, dir string) error {
	err := os.Remove(pendingEnvelopePath(root, dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// recoverPendingSpool merges a durable pending sidecar into its call
// directory before handoff. The sidecar is written only when a primary
// write failed, so it carries the latest output, judgment and links while
// the begin-time record stays intact. Recovery never invents bytes and
// leaves the sidecar in place until the primary write succeeds.
func recoverPendingSpool(dir string) error {
	root := filepath.Dir(filepath.Dir(dir))
	p := pendingEnvelopePath(root, dir)
	pinfo, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var env spoolEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("malformed pending spool record: %w", err)
	}
	if err := env.Record.Validate(); err != nil {
		return fmt.Errorf("invalid pending spool record: %w", err)
	}
	recordPath := filepath.Join(dir, "record.json")
	if rinfo, rerr := os.Stat(recordPath); rerr == nil && !rinfo.ModTime().Before(pinfo.ModTime()) {
		// A later primary write already superseded this sidecar.
		_ = os.Remove(p)
		return nil
	}
	if err := persistSpoolEnvelope(dir, env); err != nil {
		return err
	}
	_ = os.Remove(p)
	return nil
}

func readHandoff(dir string) spoolHandoff {
	h := spoolHandoff{Version: 1, Uploaded: map[string]struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	}{}}
	if raw, err := os.ReadFile(filepath.Join(dir, "handoff.json")); err == nil {
		_ = json.Unmarshal(raw, &h)
	}
	if h.Uploaded == nil {
		h.Uploaded = map[string]struct {
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		}{}
	}
	return h
}

func markHandoffUploaded(dir, rel, digest string, size int64) error {
	h := readHandoff(dir)
	h.Version = 1
	h.Uploaded[rel] = struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	}{Digest: digest, Size: size}
	return writeJSONAtomic(filepath.Join(dir, "handoff.json"), h)
}

// appendMissingRecord updates the record-level Missing field; kept separate
// because IntakeCall has no Missing field and the contract places honest gap
// markers on the record envelope.
func appendMissingRecord(rec *protocol.IntakeRecord, gap string) {
	gap = strings.TrimSpace(gap)
	if gap == "" {
		return
	}
	if rec.Missing == "" {
		rec.Missing = gap
		return
	}
	if !strings.Contains(rec.Missing, gap) {
		rec.Missing = strings.TrimSpace(rec.Missing + "; " + gap)
	}
	if r := []rune(rec.Missing); len(r) > 1200 {
		rec.Missing = string(r[:1200]) + "…"
	}
}

func verifySpoolFile(path string, want protocol.JournalEntry) error {
	f, err := fileopen.ReadNoFollow(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("spool original is not a regular file")
	}
	if info.Size() != want.Size {
		return errors.New("spool original size mismatch")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want.Digest {
		return errors.New("spool original digest mismatch")
	}
	return nil
}
