package shim

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"time"
)

// Wire operation names (hot-upgrade.md §5.4): the shim exposes exactly
// these five JSON-lines primitives over its Unix socket.
const (
	opStatus     = "status"
	opSubscribe  = "subscribe"
	opWriteStdin = "write_stdin"
	opSignal     = "signal"
	opAckExit    = "ack_exit"
)

// Frame journal stream names. stdout/stderr carry raw child output
// chunks (not lines); stdin_attempt is journalled before the bytes are
// handed to the child and stdin carries the accepted result afterwards,
// both tagged with the same WriteID.
const (
	streamStdout       = "stdout"
	streamStderr       = "stderr"
	streamStdinAttempt = "stdin_attempt"
	streamStdin        = "stdin"
	streamStdinClosed  = "stdin_closed"
)

// Bounds for the JSON-lines control protocol: a single request or
// response line may never exceed these sizes, so a runaway peer cannot
// exhaust memory.
const (
	maxRequestLine  = 16 << 20 // 16 MiB (bounds write_stdin payloads)
	maxResponseLine = 64 << 20 // 64 MiB (bounds replayed data frames)
)

// MaxStdinChunkSize bounds one write_stdin frame on the wire. The
// client chunks larger writes internally (serialized round trips, the
// anchor riding only the first chunk and the final close riding the
// last) so a single oversized frame is never handed to the transport;
// journaled bytes stay raw in every chunk.
const MaxStdinChunkSize = 8 << 20

// ErrLeaseSuperseded is returned (wrapped) to clients whose generation
// lease was replaced by a newer Attach.
var ErrLeaseSuperseded = errors.New("control lease superseded by a newer attach")

// codeLeaseSuperseded is the wire code that lets the client map the
// server-side rejection onto ErrLeaseSuperseded.
const codeLeaseSuperseded = "lease_superseded"

// launchConfig is the sole bootstrap payload for a shim process. It is
// passed exclusively over the inherited private pipe on fd 3 and never
// touches disk or argv, so child command args, environment and oneshot
// input (which may carry secrets) stay out of meta.json and process
// listings.
type launchConfig struct {
	ProtocolVersion int      `json:"protocol_version"`
	ShimID          string   `json:"shim_id"`
	TaskID          string   `json:"task_id"`
	RunID           string   `json:"run_id"`
	ActorID         string   `json:"actor_id"`
	Role            string   `json:"role"`
	Kind            string   `json:"kind"`
	SocketPath      string   `json:"socket_path"`
	Path            string   `json:"path"`
	Dir             string   `json:"dir"`
	Args            []string `json:"args,omitempty"`
	Env             []string `json:"env,omitempty"`
	Input           []byte   `json:"input,omitempty"`

	// TestExitTTL overrides the shim's exit TTL (how long an exited
	// shim keeps serving ack_exit before self-exit). It is set only by
	// the package's own tests via launchForTest; production Launch
	// always leaves it zero, so the 24h default applies. It travels on
	// the private fd 3 pipe and never touches disk.
	TestExitTTL time.Duration `json:"test_exit_ttl,omitempty"`
}

// request is one control-plane JSON line.
type request struct {
	Op         string `json:"op"`
	Lease      string `json:"lease,omitempty"`
	FromSeq    uint64 `json:"from_seq,omitempty"`
	Data       []byte `json:"data,omitempty"`
	CloseStdin bool   `json:"close_stdin,omitempty"`
	Anchor     string `json:"anchor,omitempty"`
	Signal     string `json:"signal,omitempty"`

	// Attach handshake (status with an empty lease). The client proves
	// its own identity and states the shim identity it expects; the
	// shim validates all of it before invalidating any previous lease.
	ProtocolVersion    int    `json:"protocol_version,omitempty"`
	ControllerPID      int    `json:"controller_pid,omitempty"`
	ControllerMarker   string `json:"controller_marker,omitempty"`
	ExpectedShimPID    int    `json:"expected_shim_pid,omitempty"`
	ExpectedShimMarker string `json:"expected_shim_marker,omitempty"`
}

// response is one control-plane JSON line. Subscribe streams Frame
// responses and terminates with a final response carrying Exit.
type response struct {
	OK     bool        `json:"ok"`
	Code   string      `json:"code,omitempty"`
	Error  string      `json:"error,omitempty"`
	Lease  string      `json:"lease,omitempty"`
	Status *statusWire `json:"status,omitempty"`
	Frame  *Frame      `json:"frame,omitempty"`
	Exit   *Exit       `json:"exit,omitempty"`
}

// statusWire extends the published Status with the wire-only peer
// identity a client must verify on attach: the controller-facing shim
// pid plus its start-time marker, and the shim's uid.
type statusWire struct {
	Status
	ShimPID       int    `json:"shim_pid"`
	ShimStartTime string `json:"shim_start_time"`
	UID           int    `json:"uid"`
}

// signalName renders sig in the compact wire form (TERM, KILL).
func signalName(sig syscall.Signal) string {
	switch sig {
	case syscall.SIGTERM:
		return "TERM"
	case syscall.SIGKILL:
		return "KILL"
	default:
		return sig.String()
	}
}

// parseSignal accepts only the two hard-stop signals the protocol
// allows (hot-upgrade.md §5.4); anything else is an explicit error and
// is never forwarded to the child group.
func parseSignal(name string) (syscall.Signal, error) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "TERM", "SIGTERM", "15":
		return syscall.SIGTERM, nil
	case "KILL", "SIGKILL", "9":
		return syscall.SIGKILL, nil
	default:
		return 0, fmt.Errorf("unsupported signal %q: only SIGTERM and SIGKILL are allowed", name)
	}
}
