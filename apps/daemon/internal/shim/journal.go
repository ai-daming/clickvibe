//go:build linux || darwin

package shim

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// journal is the append-only raw.ndjson frame log plus the exit.json
// terminal state (hot-upgrade.md §5.3). One mutex guards the write
// cursor (seq, byte offset), appends and the exit transition; the
// state snapshot publishes a byte boundary and the change-notification
// channel together, so subscribers read the file up to that boundary
// on their own handle without ever holding the journal lock while
// delivering frames over the network. A shim never resumes a
// previously dead directory: the log is created O_EXCL and existing
// data is never truncated.
type journal struct {
	mu     sync.Mutex
	w      *os.File
	path   string
	seq    uint64
	offset int64 // byte offset of the last complete, synced frame

	exited   bool
	exitInfo *Exit
	// fatal is set after a write or fsync of the raw log fails: the
	// record may be partially on disk with the cursor not advanced, so
	// every later append is refused to keep the seq sequence exact and
	// duplicate-free.
	fatal   error
	changed chan struct{}
}

func journalPaths(dir string) (rawPath, exitPath, metaPath string) {
	return dir + "/raw.ndjson", dir + "/exit.json", dir + "/meta.json"
}

// openJournal creates the frame log exclusively with mode 0600. An
// existing file means a dead shim's directory is being reused, which
// is always an error — crash data is never truncated.
func openJournal(dir string) (*journal, error) {
	rawPath, _, _ := journalPaths(dir)
	w, err := os.OpenFile(rawPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("shim: %s already exists: a previous shim ran in this directory; resuming it is not supported: %w", rawPath, err)
		}
		return nil, fmt.Errorf("shim: create %s: %w", rawPath, err)
	}
	return &journal{w: w, path: rawPath, changed: make(chan struct{})}, nil
}

// append writes one frame, fsyncs it, and advances the cursor. It
// returns the frame with its assigned seq plus the byte offset
// recorded immediately before the append, so anchors can be captured
// atomically with the write in the same critical section. Appends are
// rejected once the child has exited: no writes after setExit.
func (j *journal) append(stream string, data []byte, writeID string) (Frame, int64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.fatal != nil {
		return Frame{}, 0, fmt.Errorf("shim: append %s refused after earlier journal failure: %v", j.path, j.fatal)
	}
	if j.exited {
		return Frame{}, 0, errors.New("shim: journal closed for writes: child already exited")
	}
	preOffset := j.offset
	frame := Frame{
		Seq:     j.seq + 1,
		TS:      nowUTC(),
		Stream:  stream,
		Data:    data,
		WriteID: writeID,
	}
	line, err := json.Marshal(frame)
	if err != nil {
		return Frame{}, 0, fmt.Errorf("shim: encode frame: %w", err)
	}
	line = append(line, '\n')
	if _, err := j.w.Write(line); err != nil {
		j.fatal = err
		return Frame{}, 0, fmt.Errorf("shim: append %s: %w", j.path, err)
	}
	if err := j.w.Sync(); err != nil {
		j.fatal = err
		return Frame{}, 0, fmt.Errorf("shim: sync %s: %w", j.path, err)
	}
	j.seq = frame.Seq
	j.offset = preOffset + int64(len(line))
	j.signalLocked()
	return frame, preOffset, nil
}

// journalState is one consistent snapshot of the journal cursor and
// exit state; Changed is closed (and replaced) on every append and on
// exit, and must be captured in the same snapshot as Offset/Seq.
type journalState struct {
	Offset   int64
	Seq      uint64
	Exited   bool
	ExitInfo *Exit
	Changed  <-chan struct{}
}

func (j *journal) state() journalState {
	j.mu.Lock()
	defer j.mu.Unlock()
	return journalState{
		Offset:   j.offset,
		Seq:      j.seq,
		Exited:   j.exited,
		ExitInfo: j.exitInfo,
		Changed:  j.changed,
	}
}

func (j *journal) signalLocked() {
	close(j.changed)
	j.changed = make(chan struct{})
}

// setExit records the terminal child state, writes exit.json atomically
// with the final seq watermark, and wakes all subscribers. The in-memory
// exit state is recorded even when exit.json cannot be written (the
// failure surfaces via the returned error and the recorded Exit.Error);
// after this the journal refuses further writes. Idempotent.
func (j *journal) setExit(info Exit) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.exited {
		return nil
	}
	info.LastSeq = j.seq
	ferr := writeJSONAtomic(exitJSONPath(dirOf(j.path)), &info)
	if ferr != nil {
		info.Error = joinErrText(info.Error, "exit.json write failed: "+trimErr(ferr.Error()))
		if retryErr := writeJSONAtomic(exitJSONPath(dirOf(j.path)), &info); retryErr != nil {
			ferr = retryErr
		} else {
			ferr = nil
		}
	}
	j.exited = true
	j.exitInfo = &info
	j.signalLocked()
	return ferr
}

func (j *journal) close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.w.Close(); err != nil {
		return fmt.Errorf("shim: close %s: %w", j.path, err)
	}
	return nil
}

func dirOf(path string) string { return filepath.Dir(path) }

func joinErrText(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}

// frameReader reads frames sequentially from an independent handle
// with its own bufio.Reader, up to a synced byte boundary. It never
// holds the journal lock and never buffers the backlog in memory: one
// frame at a time.
type frameReader struct {
	f      *os.File
	br     *bufio.Reader
	path   string
	offset int64
}

func openFrameReader(path string, start int64) (*frameReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("shim: open %s: %w", path, err)
	}
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("shim: seek %s: %w", path, err)
		}
	}
	return &frameReader{f: f, br: bufio.NewReaderSize(f, 1<<20), path: path, offset: start}, nil
}

// next returns the next complete frame. ok=false means the reader
// reached end (of the bounded range in bounded mode). A line without a
// terminating newline at EOF is an explicit incomplete-frame error.
func (fr *frameReader) next() (Frame, bool, error) {
	line, err := fr.br.ReadBytes('\n')
	if len(line) > 0 && line[len(line)-1] != '\n' {
		return Frame{}, false, fmt.Errorf("shim: %s: incomplete trailing frame at byte %d (unclean stop): replay stops here", fr.path, fr.offset)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return Frame{}, false, nil
		}
		return Frame{}, false, fmt.Errorf("shim: read %s: %w", fr.path, err)
	}
	var frame Frame
	if uerr := json.Unmarshal(line, &frame); uerr != nil {
		return Frame{}, false, fmt.Errorf("shim: %s: corrupt frame at offset %d: %w", fr.path, fr.offset, uerr)
	}
	fr.offset += int64(len(line))
	return frame, true, nil
}

func (fr *frameReader) close() error { return fr.f.Close() }
