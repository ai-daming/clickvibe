package node

// The runner-owned launch acknowledgement for sandbox-exec wrapped platform
// verify commands (#1131). The wrapper's apply stage cannot be proven from
// the candidate afterwards: a started failing candidate can print the same
// opening sandbox_apply diagnostic through the shared stdout/stderr, so
// shared output never proves a no-start. The proof instead comes from the
// actual launch: after sandbox-exec has applied the boundary and before the
// original argv executes, a runner-owned /bin/sh writes one marker line to
// a dedicated pipe on fd 3 — a channel separate from the candidate output —
// then closes fd 3 and execs the original argv in the same process via
// "$@". The script is a fixed literal and the original argv reaches the
// exec as literal positional arguments, so the exact argv, shell safety,
// the single execution and the shared deadline are all preserved. Closing
// fd 3 before the exec keeps the pipe's writer inside the script itself:
// the acknowledged candidate and its descendants never inherit it, so the
// runner's bounded collection always sees EOF once the launch is resolved.
//
// The acknowledgement is fail-closed in both directions. The marker can
// only be written after the boundary was applied, so any observed marker
// proves the isolation was in force before the candidate started and every
// later failure stays the candidate's own — including one that prints a
// wrapper-looking diagnostic, which is indistinguishable by output but
// irrelevant once the acknowledgement is in. No marker with a non-zero exit
// proves the wrapper refused to apply the boundary or the acknowledged
// launch never happened: the candidate provably never started, so the
// result stays an untested pre-start refusal. The one case the marker
// cannot separate is a boundary that was applied but whose original argv
// then failed to exec: it is recorded as the command's own executed failure
// — conservative and non-replayable — because the acknowledgement had
// already been written.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// verifyAckShell is the minimal runner-owned shell that acknowledges the
// applied boundary before exec'ing the original argv. It is granted as an
// exact read file like any selected executable.
const verifyAckShell = "/bin/sh"

// verifyAckScript is the fixed acknowledgement script. It writes the marker
// to the runner-owned pipe on fd 3, closes fd 3 and execs the original argv
// — passed as literal positional arguments after the script, never
// re-quoted by the shell — in the same process. A failed marker write keeps
// the shell from exec'ing the command, so a candidate can never start
// without the acknowledgement having been observed first, and the close
// keeps the candidate from inheriting the pipe writer.
const verifyAckScript = `printf 'sandbox-boundary-applied\n' >&3 && exec 3>&- && exec "$@"`

// verifyAckWriterGrace bounds how long the runner waits for the pipe to
// reach EOF after the launch itself has been resolved. The script closes
// fd 3 before exec'ing the original argv, so a well-behaved launch never
// needs this grace; it only bounds the wait when a surviving descendant
// still holds an inherited writer, so the Runner can never hang past its
// own bounded verification.
var verifyAckWriterGrace = 2 * time.Second

// verifyAckOutcome classifies one launch's acknowledgement collection.
// Only a definitive, clean outcome is ever used as evidence; an uncertain
// one is always treated conservatively and never becomes a replayable
// no-start.
type verifyAckOutcome int

const (
	// verifyAckSeen: the marker was observed — the boundary was applied
	// before the original argv started.
	verifyAckSeen verifyAckOutcome = iota
	// verifyAckCleanEOF: the pipe reached EOF without any marker and the
	// reads themselves stayed healthy — definitive clean no-start evidence.
	verifyAckCleanEOF
	// verifyAckUncertain: the pipe hit the bounded grace without EOF (a
	// surviving descendant holds the writer) or a read failed — unknown,
	// never usable as either an acknowledgement or a no-start proof.
	verifyAckUncertain
)

// verifyLaunchAcknowledger owns one launch's acknowledgement pipe. The write
// end rides to the wrapped launch as an extra file (fd 3); the read end is
// drained concurrently and any observed byte proves the boundary was
// applied before the original argv started.
type verifyLaunchAcknowledger struct {
	write *os.File
	read  *os.File
	seen  bool
	// readErr records a read failure other than EOF; such a collection can
	// never be classified as clean no-start evidence.
	readErr error
	done    chan struct{}
}

// verifyLaunchAck wraps one already boxed launch's inner argv in the
// acknowledgement. Only a sandbox-exec wrapped launch is wrapped further;
// any other launcher (and any platform whose boundary does not go through
// the wrapper) comes back unchanged with no acknowledger. An error means
// the launch contract could not be established and nothing must run.
func verifyLaunchAck(boxed []string) ([]string, *verifyLaunchAcknowledger, error) {
	if len(boxed) == 0 || filepath.Base(boxed[0]) != "sandbox-exec" {
		return boxed, nil, nil
	}
	sep := -1
	for i, a := range boxed {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep <= 0 || sep+1 >= len(boxed) {
		return nil, nil, errors.New("sandbox-exec launch without an inner argv after \"--\"")
	}
	inner := boxed[sep+1:]
	if inner[0] == "" {
		return nil, nil, errors.New("sandbox-exec launch with an empty inner argv[0]")
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("launch acknowledgement pipe: %w", err)
	}
	launch := make([]string, 0, len(boxed)+5)
	launch = append(launch, boxed[:sep+1]...)
	// sh -c script name args... exposes name as $0 and only args... as "$@",
	// so the original argv[0] is passed twice: once as $0 and once as the
	// first exec argument. The candidate keeps its exact original argv.
	launch = append(launch, verifyAckShell, "-c", verifyAckScript, inner[0], inner[0])
	launch = append(launch, inner[1:]...)
	ack := &verifyLaunchAcknowledger{write: pw, read: pr, done: make(chan struct{})}
	go ack.collect()
	return launch, ack, nil
}

// collect drains the pipe; the first observed byte is enough to prove the
// acknowledgement, so the drain finishes as soon as the marker is read —
// it never keeps waiting for a writer that may never close. A healthy EOF
// without any marker is the only other definitive outcome; a read failure
// is recorded and left to settle as uncertain.
func (a *verifyLaunchAcknowledger) collect() {
	defer close(a.done)
	buf := make([]byte, 64)
	for {
		n, err := a.read.Read(buf)
		if n > 0 {
			a.seen = true
			_ = a.read.Close()
			return
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				a.readErr = err
			}
			_ = a.read.Close()
			return
		}
	}
}

// settled closes the runner's write end and classifies the collection
// within the bounded writer grace. A launch whose script closed fd 3 before
// exec reaches EOF promptly; a surviving descendant that retained the
// writer only costs the grace, never an unbounded hang. The result is
// definitive (marker observed or clean no-marker EOF) or uncertain.
func (a *verifyLaunchAcknowledger) settled() verifyAckOutcome {
	_ = a.write.Close()
	timer := time.NewTimer(verifyAckWriterGrace)
	defer timer.Stop()
	select {
	case <-a.done:
		if a.seen {
			return verifyAckSeen
		}
		if a.readErr != nil {
			return verifyAckUncertain
		}
		return verifyAckCleanEOF
	case <-timer.C:
		_ = a.read.Close()
		return verifyAckUncertain
	}
}
