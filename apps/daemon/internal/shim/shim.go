//go:build linux || darwin

// Package shim implements the M4 detached raw-byte-stream runner
// (docs/design/hot-upgrade.md §5): a detached `shim --dir` process that
// spawns an agent CLI in its own process group, journals its raw
// stdout/stderr/stdin traffic to an append-only ndjson frame log,
// publishes meta.json/exit.json state, and serves a minimal
// JSON-lines control protocol on a private Unix socket so a restarting
// daemon can detach and re-attach without ever killing a live child.
package shim

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// ProtocolVersion is the shim control/journal protocol version. A shim
// or client speaking a different version fails explicitly instead of
// guessing.
const ProtocolVersion = 1

// Child session kinds: KindOneshot feeds spec.Input once and closes
// stdin; KindDuplex keeps stdin open for write_stdin steering.
const (
	KindOneshot = "oneshot"
	KindDuplex  = "duplex"
)

// Inherited private pipe fds inside the shim process: fd 3 carries the
// launch configuration, fd 4 carries a startup-error record back to
// the launcher. Neither ever touches disk or argv.
const (
	launchPipeFD   = 3
	startErrPipeFD = 4
)

// LaunchSpec describes the child to run. Path may be a bare name; it
// is resolved once in Launch against the launcher's prepared PATH and
// the absolute result is handed to the shim (whose own environment is
// empty). Args, Env and Input travel only over the inherited private
// launch pipe and are never written to meta.json or argv.
type LaunchSpec struct {
	ShimID  string
	TaskID  string
	RunID   string
	ActorID string
	Role    string
	Kind    string
	Path    string
	Dir     string
	Args    []string
	Env     []string
	Input   []byte
}

// Anchor marks a turn start: the journal seq and the raw.ndjson byte
// offset recorded immediately before the stdin_attempt frame of the
// write that opens the turn.
type Anchor struct {
	ID     string `json:"id"`
	Seq    uint64 `json:"seq"`
	Offset int64  `json:"offset"`
}

// Meta is the shim's published identity and journal cursor state
// (meta.json). Dir is the absolute shim state directory (usable for
// offline Replay). It intentionally contains no child args/env/input.
type Meta struct {
	ProtocolVersion int       `json:"protocol_version"`
	ShimID          string    `json:"shim_id"`
	TaskID          string    `json:"task_id"`
	RunID           string    `json:"run_id"`
	ActorID         string    `json:"actor_id"`
	Role            string    `json:"role"`
	Kind            string    `json:"kind"`
	Dir             string    `json:"dir"`
	SocketPath      string    `json:"socket_path"`
	ShimPID         int       `json:"shim_pid"`
	ChildPID        int       `json:"child_pid"`
	ShimStartTime   string    `json:"shim_start_time"`
	ChildStartTime  string    `json:"child_start_time"`
	StartedAt       time.Time `json:"started_at"`
	TurnAnchors     []Anchor  `json:"turn_anchors,omitempty"`
}

// Frame is one journal record. Data is raw bytes (encoding/json
// serialises it as base64); Stream distinguishes stdout/stderr output
// from stdin_attempt/stdin records. WriteID links an attempt with its
// accepted result and close marker.
type Frame struct {
	Seq     uint64    `json:"seq"`
	TS      time.Time `json:"ts"`
	Stream  string    `json:"stream"`
	Data    []byte    `json:"data,omitempty"`
	WriteID string    `json:"write_id,omitempty"`
}

// Exit is the terminal child state (exit.json).
type Exit struct {
	ExitCode   int       `json:"exit_code"`
	Signal     string    `json:"signal,omitempty"`
	FinishedAt time.Time `json:"finished_at"`
	Error      string    `json:"error,omitempty"`
	LastSeq    uint64    `json:"last_seq"`
}

// Status is the live control-plane snapshot returned by status.
type Status struct {
	ProtocolVersion int    `json:"protocol_version"`
	Alive           bool   `json:"alive"`
	ChildPID        int    `json:"child_pid"`
	ChildStartTime  string `json:"child_start_time"`
	LastSeq         uint64 `json:"last_seq"`
	Exited          bool   `json:"exited"`
	ExitInfo        *Exit  `json:"exit_info,omitempty"`
}

// Shim layout helpers.
func shimsRoot(runtimeDir string) string { return filepath.Join(runtimeDir, "shims") }
func shimDirPath(runtimeDir, id string) string {
	return filepath.Join(shimsRoot(runtimeDir), id)
}
func metaJSONPath(dir string) string { return dir + "/meta.json" }
func exitJSONPath(dir string) string { return dir + "/exit.json" }
func nowUTC() time.Time              { return time.Now().UTC() }

var shimIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func validateShimID(id string) error {
	if !shimIDPattern.MatchString(id) || id == "." || id == ".." {
		return fmt.Errorf("shim: invalid shim id %q: must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}", id)
	}
	return nil
}

// writeJSONAtomic writes v as compact JSON to path via a 0600 temp
// file plus rename.
func writeJSONAtomic(path string, v any) error {
	tmp := path + ".tmp"
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("shim: encode %s: %w", filepath.Base(path), err)
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("shim: create %s: %w", tmp, err)
	}
	if _, err := f.Write(append(data, '\n')); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("shim: write %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("shim: sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("shim: close %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("shim: publish %s: %w", path, err)
	}
	return nil
}

// trimErr keeps error text single-line and bounded; OS wait and I/O
// errors never contain env or argv, and the cap guards against
// pathological text.
func trimErr(msg string) string {
	msg = strings.NewReplacer("\n", " ", "\r", " ").Replace(msg)
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

func regularStderr() bool {
	info, err := os.Stderr.Stat()
	return err == nil && info.Mode().IsRegular()
}

// redactPaths removes executable paths from an error message so no
// arbitrary command text is recorded or surfaced.
func redactPaths(msg string, paths ...string) string {
	for _, p := range paths {
		if p != "" {
			msg = strings.ReplaceAll(msg, p, "<exec>")
		}
	}
	return msg
}

func newLeaseToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("lease-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// resolveChildPath resolves the child executable once, in the
// launcher, against the launcher's prepared PATH (the shim process
// runs with an empty environment and cannot look anything up). Paths
// with a separator are made absolute relative to the launcher's cwd.
func resolveChildPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("shim: child command path is required")
	}
	if strings.ContainsRune(path, '/') {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("shim: resolve child path %q: %w", path, err)
		}
		return abs, nil
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return "", fmt.Errorf("shim: resolve child command %q on PATH: %w", path, err)
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", fmt.Errorf("shim: absolutize child path %q: %w", resolved, err)
	}
	return abs, nil
}

// Launch starts a detached shim for spec under
// runtimeDir/shims/<ShimID> and returns its published Meta once the
// shim is fully ready (control socket bound, launch validated, meta
// complete with shim and child identities). The launch configuration —
// including child args, env and oneshot input — is delivered only over
// the inherited private pipe on fd 3; startup failures come back over
// a second private pipe on fd 4 so Launch reports the actual redacted
// OS cause instead of a bare exit status. The spawned shim runs with
// an empty environment; no secrets leak via env or argv. Launch never
// kills or detaches the shim on context cancellation; a cancelled wait
// is reported as ambiguous with the shim directory named, since the
// shim may still come up on its own.
func Launch(ctx context.Context, binary, runtimeDir string, spec LaunchSpec) (Meta, error) {
	return launchForTest(ctx, binary, runtimeDir, spec, 0)
}

// launchForTest is the single internal launch path. Production callers
// (Launch) pass testExitTTL == 0; the package's own tests pass a
// shortened TTL that reaches the spawned test-binary shim through the
// private launch pipe — never through the environment, which Launch
// deliberately empties so no parent env can leak into the shim.
func launchForTest(ctx context.Context, binary, runtimeDir string, spec LaunchSpec, testExitTTL time.Duration) (Meta, error) {
	if err := validateShimID(spec.ShimID); err != nil {
		return Meta{}, err
	}
	if binary == "" {
		return Meta{}, errors.New("shim: binary path is required")
	}
	if spec.Kind != KindOneshot && spec.Kind != KindDuplex {
		return Meta{}, fmt.Errorf("shim: invalid kind %q: must be %q or %q", spec.Kind, KindOneshot, KindDuplex)
	}
	childPath, err := resolveChildPath(spec.Path)
	if err != nil {
		return Meta{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := exec.LookPath(binary); err != nil {
		return Meta{}, fmt.Errorf("shim: resolve shim binary %q: %w", binary, err)
	}
	if err := os.MkdirAll(shimsRoot(runtimeDir), 0700); err != nil {
		return Meta{}, fmt.Errorf("shim: create %s: %w", shimsRoot(runtimeDir), err)
	}
	dir, err := filepath.Abs(shimDirPath(runtimeDir, spec.ShimID))
	if err != nil {
		return Meta{}, fmt.Errorf("shim: resolve shim dir: %w", err)
	}
	// Exclusive private directory: a second launch for the same shim id
	// fails instead of touching a competing shim's socket or output.
	if err := os.Mkdir(dir, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return Meta{}, fmt.Errorf("shim: directory %s already exists: %w", dir, err)
		}
		return Meta{}, fmt.Errorf("shim: create %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return Meta{}, fmt.Errorf("shim: restrict %s: %w", dir, err)
	}
	sockPath, err := sysproc.SocketPath(runtimeDir, "s", spec.ShimID)
	if err != nil {
		return Meta{}, err
	}
	// Private pipes: fd 3 carries the config to the shim, fd 4 carries
	// a startup-error record back. Each end is owned by exactly one
	// process.
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return Meta{}, fmt.Errorf("shim: create launch pipe: %w", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		return Meta{}, fmt.Errorf("shim: create startup-error pipe: %w", err)
	}
	cfg := launchConfig{
		ProtocolVersion: ProtocolVersion,
		ShimID:          spec.ShimID,
		TaskID:          spec.TaskID,
		RunID:           spec.RunID,
		ActorID:         spec.ActorID,
		Role:            spec.Role,
		Kind:            spec.Kind,
		SocketPath:      sockPath,
		Path:            childPath,
		Dir:             spec.Dir,
		Args:            spec.Args,
		Env:             spec.Env,
		Input:           spec.Input,
		TestExitTTL:     testExitTTL,
	}
	cmd := exec.Command(binary, "shim", "--dir", dir, "--report-startup")
	// The shim outlives the daemon: detached session, no context kill
	// switch, no stdin tie-in (config arrives over fd 3 instead), and
	// an empty environment so nothing inherited leaks into the shim.
	sysproc.SetDetached(cmd)
	cmd.ExtraFiles = []*os.File{pipeR, errW} // fd 3, fd 4
	cmd.Env = []string{}
	// A regular log file can outlive its original writer. A supervisor
	// pipe or stream cannot: keeping it open would delay reader EOF and
	// a shim write could block or get SIGPIPE after the reader detaches.
	if regularStderr() {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		closeAll := []*os.File{pipeR, pipeW, errR, errW}
		for _, f := range closeAll {
			_ = f.Close()
		}
		return Meta{}, fmt.Errorf("shim: start shim binary: %s", trimErr(redactPaths(err.Error(), binary)))
	}
	// Parent keeps only pipeW (config) and errR (startup errors).
	_ = pipeR.Close()
	_ = errW.Close()
	// Feed the config with a bounded write deadline: large oneshot
	// input must not block the readiness wait forever, and the pipe
	// close (EOF) is what tells the shim the config is complete.
	writeErr := make(chan error, 1)
	go func() {
		_ = pipeW.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_, werr := pipeW.Write(configLine(cfg))
		cerr := pipeW.Close()
		if werr != nil {
			writeErr <- werr
		} else {
			writeErr <- cerr
		}
	}()
	shimDone := make(chan error, 1)
	go func() { shimDone <- cmd.Wait() }() // reaps the shim either way

	meta, err := awaitReady(ctx, dir, sockPath, errR, shimDone, writeErr)
	_ = errR.Close()
	if err != nil {
		return Meta{}, err
	}
	return meta, nil
}

func configLine(cfg launchConfig) []byte {
	line, err := json.Marshal(cfg)
	if err != nil {
		// Fixed-shape struct with only marshalable fields; unreachable.
		panic(fmt.Sprintf("shim: encode launch config: %v", err))
	}
	return append(line, '\n')
}

// awaitReady polls meta.json until the shim publishes a complete meta
// (listener bound, child launched and identified) or the shim process
// exits — in which case the startup-error pipe is drained for the
// redacted OS cause — or the bound/context elapses.
func awaitReady(ctx context.Context, dir, sockPath string, errR *os.File, shimDone <-chan error, writeErr <-chan error) (Meta, error) {
	bound := 30 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		if d := time.Until(deadline); d < bound {
			bound = d
		}
	}
	timer := time.NewTimer(bound)
	defer timer.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var lastWriteErr error
	for {
		select {
		case <-ctx.Done():
			return Meta{}, fmt.Errorf("shim: startup wait cancelled: %v; the detached shim may still be starting in %s", ctx.Err(), dir)
		case err := <-shimDone:
			if meta, rerr := readMetaFile(dir); rerr == nil && metaReady(meta, sockPath) {
				return meta, nil // shim finished racing ahead of us: fine
			}
			if cause := readStartupError(errR, 2*time.Second); cause != "" {
				return Meta{}, fmt.Errorf("shim: startup failed: %s", cause)
			}
			return Meta{}, fmt.Errorf("shim: shim process exited before publishing meta in %s: %s", dir, trimErr(waitErrText(err)))
		case err := <-writeErr:
			if err != nil {
				lastWriteErr = err
			}
		case <-timer.C:
			return Meta{}, fmt.Errorf("shim: timed out after %s waiting for meta in %s", bound, dir)
		case <-ticker.C:
			if lastWriteErr != nil {
				return Meta{}, fmt.Errorf("shim: deliver launch config over pipe: %v", lastWriteErr)
			}
			meta, rerr := readMetaFile(dir)
			if rerr == nil && metaReady(meta, sockPath) {
				return meta, nil
			}
		}
	}
}

// readStartupError reads the single JSON error record the shim writes
// to its startup-error pipe before exiting; empty when the shim died
// without one.
func readStartupError(errR *os.File, wait time.Duration) string {
	if errR == nil {
		return ""
	}
	_ = errR.SetReadDeadline(time.Now().Add(wait))
	br := bufio.NewReader(io.LimitReader(errR, 64<<10))
	line, err := br.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return ""
	}
	var record struct {
		Error string `json:"error"`
	}
	if uerr := json.Unmarshal(line, &record); uerr != nil || record.Error == "" {
		return ""
	}
	return trimErr(record.Error)
}

func metaReady(m Meta, sockPath string) bool {
	return m.ProtocolVersion == ProtocolVersion && m.ShimPID > 0 && m.ChildPID > 0 &&
		m.SocketPath == sockPath && !m.StartedAt.IsZero()
}

func waitErrText(err error) string {
	if err == nil {
		return "exit 0"
	}
	return err.Error()
}

// ReadMeta loads meta.json from a shim directory.
func ReadMeta(dir string) (Meta, error) {
	return readMetaFile(dir)
}

func readMetaFile(dir string) (Meta, error) {
	var meta Meta
	data, err := os.ReadFile(metaJSONPath(dir))
	if err != nil {
		return Meta{}, fmt.Errorf("shim: read meta in %s: %w", dir, err)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return Meta{}, fmt.Errorf("shim: parse meta in %s: %w", dir, err)
	}
	return meta, nil
}

// ReadExit loads exit.json; it errors while the child has not finished.
func ReadExit(dir string) (Exit, error) {
	data, err := os.ReadFile(exitJSONPath(dir))
	if err != nil {
		return Exit{}, fmt.Errorf("shim: read exit in %s: %w", dir, err)
	}
	var exit Exit
	if err := json.Unmarshal(data, &exit); err != nil {
		return Exit{}, fmt.Errorf("shim: parse exit in %s: %w", dir, err)
	}
	return exit, nil
}

// Replay streams every journal frame with Seq >= fromSeq, in order, to
// consume. An incomplete trailing frame left by an unclean stop and
// any sequence gap are clear errors, never silent truncation.
func Replay(ctx context.Context, dir string, fromSeq uint64, consume func(Frame) error) error {
	rawPath, _, _ := journalPaths(dir)
	fr, err := openFrameReader(rawPath, 0)
	if err != nil {
		return err
	}
	defer fr.close()
	expected := uint64(1) // the journal starts at seq 1
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame, ok, err := fr.next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if frame.Seq != expected {
			return fmt.Errorf("shim: %s: sequence gap: frame %d where %d expected", rawPath, frame.Seq, expected)
		}
		expected = frame.Seq + 1
		if frame.Seq < fromSeq {
			continue
		}
		if cerr := consume(frame); cerr != nil {
			return fmt.Errorf("shim: replay consumer at seq %d: %w", frame.Seq, cerr)
		}
	}
}
