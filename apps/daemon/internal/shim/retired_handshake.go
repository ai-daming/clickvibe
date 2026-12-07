//go:build linux || darwin

package shim

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// retiredHandshakeName marks a shim generation whose handshake-timeout
// teardown has proven both processes exited; recovery skips it (#306).
const retiredHandshakeName = "retired-handshake.json"

// retiredHandshakeVersion is bumped whenever the marker layout changes.
const retiredHandshakeVersion = 1

// retiredHandshakeMarker is the versioned, deterministic marker content:
// byte-identical = idempotent, anything else = never replaced. TurnAnchors
// are excluded — a retired generation carries no replayable turn state.
type retiredHandshakeMarker struct {
	Version int    `json:"version"`
	ShimID  string `json:"shim_id"`
}

// validateRetiredHandshakeMeta requires a shim dir, a valid shim ID and
// no turn anchors.
func validateRetiredHandshakeMeta(meta Meta) error {
	if meta.Dir == "" {
		return fmt.Errorf("shim: retired handshake marker requires a shim directory")
	}
	if err := validateShimID(meta.ShimID); err != nil {
		return err
	}
	if len(meta.TurnAnchors) > 0 {
		return fmt.Errorf("shim: retired handshake marker for shim %s must not carry turn anchors (%d present)", meta.ShimID, len(meta.TurnAnchors))
	}
	return nil
}

// retiredHandshakeBytes returns the exact on-disk marker bytes, including
// the trailing newline writeJSONAtomic appends.
func retiredHandshakeBytes(meta Meta) ([]byte, error) {
	data, err := json.Marshal(retiredHandshakeMarker{Version: retiredHandshakeVersion, ShimID: meta.ShimID})
	if err != nil {
		return nil, fmt.Errorf("shim: encode retired handshake marker for shim %s: %w", meta.ShimID, err)
	}
	return append(data, '\n'), nil
}

func retiredHandshakePath(meta Meta) string {
	return filepath.Join(meta.Dir, retiredHandshakeName)
}

// checkRetiredHandshakeFile requires a regular file of exactly the expected
// length with byte-identical content; Lstat errors pass through raw so the
// caller detects absence via errors.Is.
func checkRetiredHandshakeFile(path string, expected []byte) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(expected)) {
		return fmt.Errorf("shim: retired handshake marker at %s exists and is not a regular marker file of the expected size; not replaced", path)
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("shim: read retired handshake marker at %s: %w", path, err)
	}
	if string(existing) != string(expected) {
		return fmt.Errorf("shim: retired handshake marker at %s exists with foreign or malformed content; not replaced", path)
	}
	return nil
}

// exitedShimGeneration confirms via exit.json that the shim finished; it
// never stands in for the caller's live-identity proof.
func exitedShimGeneration(meta Meta) error {
	exit, err := ReadExit(meta.Dir)
	if err != nil {
		return fmt.Errorf("shim: retired handshake for shim %s requires a completed exit record: %w", meta.ShimID, err)
	}
	if exit.FinishedAt.IsZero() {
		return fmt.Errorf("shim: retired handshake for shim %s requires a nonzero FinishedAt in %s", meta.ShimID, exitJSONPath(meta.Dir))
	}
	return nil
}

// MarkRetiredHandshake durably publishes the retired marker (dir entry
// synced afterwards) for a generation with a nonzero FinishedAt whose
// processes are proven exited by the caller. A valid existing marker is
// idempotent; any other existing marker is rejected, never replaced.
func MarkRetiredHandshake(meta Meta) error {
	if err := validateRetiredHandshakeMeta(meta); err != nil {
		return err
	}
	data, err := retiredHandshakeBytes(meta)
	if err != nil {
		return err
	}
	if err := exitedShimGeneration(meta); err != nil {
		return err
	}
	path := retiredHandshakePath(meta)
	if err := checkRetiredHandshakeFile(path, data); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("shim: retired handshake marker for shim %s exists and is not replaceable: %w", meta.ShimID, err)
	}
	if err := writeJSONAtomic(path, retiredHandshakeMarker{Version: retiredHandshakeVersion, ShimID: meta.ShimID}); err != nil {
		return fmt.Errorf("shim: write retired handshake marker for shim %s: %w", meta.ShimID, err)
	}
	if err := syncDir(meta.Dir); err != nil {
		return fmt.Errorf("shim: sync directory for retired handshake marker of shim %s: %w", meta.ShimID, err)
	}
	return nil
}

// IsRetiredHandshake reports a valid marker plus a completed exit; the
// marker is checked first so an unmarked shim is rejected without
// reading exit.json.
func IsRetiredHandshake(meta Meta) bool {
	if err := validateRetiredHandshakeMeta(meta); err != nil {
		return false
	}
	data, err := retiredHandshakeBytes(meta)
	if err != nil {
		return false
	}
	if err := checkRetiredHandshakeFile(retiredHandshakePath(meta), data); err != nil {
		return false
	}
	return exitedShimGeneration(meta) == nil
}

// syncDir flushes a directory entry so a renamed marker survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}
