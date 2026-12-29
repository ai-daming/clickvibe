package team

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const queryChunk = 8192

const maxSharedEntries = 100

// memberState names one member's visible state so equal-capacity staffing is
// never misread: stopped (withdrawn by the Lead), working (inside a formal
// model session), queued (registered but waiting for a worker slot) or idle.
func memberState(m *member, busy bool) string {
	switch {
	case m.stopped:
		return "stopped"
	case busy && m.running:
		return "working"
	case busy:
		return "queued"
	case !m.sessStart.IsZero():
		// Lead turns and member discussion turns can run outside capacity.
		return "working"
	}
	return "idle"
}

// memberStatusLocked is the shared state label for the Lead's round input
// and cv_team (#871). It keeps memberState's live-session facts and adds
// the worker result state from the same integrability check integration
// uses: a current, unadopted result is returned and awaiting integration;
// an adopted one is integrated. The caller holds t.mu.
func (t *team) memberStatusLocked(id string) string {
	m := t.members[id]
	if m == nil {
		return "idle"
	}
	state := memberState(m, t.busy[id])
	if state != "idle" || m.role != "worker" {
		return state
	}
	if r := t.resultLocked(id); r != nil {
		if r.adopted {
			return "integrated"
		}
		return "returned, awaiting integration"
	}
	return state
}

// liveActivitySuffix uses only the current round's in-flight observations.
// The caller holds t.mu to keep the state, start time and tracker consistent.
func liveActivitySuffix(m *member, state string, now time.Time) string {
	if state != "working" || m.sessStart.IsZero() || m.prog == nil {
		return ""
	}
	label := protocol.SafeActivity(m.prog.activeTool())
	if label == "" {
		return ""
	}
	elapsed := max(0, now.Sub(m.sessStart)).Truncate(time.Second)
	return fmt.Sprintf(" — activity: %s, round elapsed: %s", label, elapsed)
}

// returnedWorkerLinesLocked lists the current completed results the Lead has
// not yet adopted, in roster order, from the same facts used by member
// status. Continuation rounds and superseded delegations never appear. The
// caller holds t.mu.
func (t *team) returnedWorkerLinesLocked() []string {
	var lines []string
	for _, id := range t.order {
		m := t.members[id]
		if m == nil || m.role != "worker" || m.stopped || t.busy[id] {
			continue
		}
		r := t.resultLocked(id)
		if r == nil || r.adopted {
			continue
		}
		var shas []string
		for _, c := range r.commits {
			shas = append(shas, short(c))
		}
		commits := strings.Join(shas, " ")
		if commits == "" {
			commits = "none"
		}
		lines = append(lines, fmt.Sprintf("worker %s (item %s, round %d, self-reported summary, commits %s, awaiting integration): %s",
			id, r.item, r.deleg, commits, r.summary))
	}
	return lines
}

// artifactIneligibleError marks a path that exists but is not an archivable
// regular file, including any symlink in its path components.
type artifactIneligibleError struct {
	name   string
	reason string
}

func (e *artifactIneligibleError) Error() string {
	if e.reason == "" {
		return fmt.Sprintf("artifact %q is not a regular file", e.name)
	}
	return fmt.Sprintf("artifact %q is not a regular file (%s)", e.name, e.reason)
}

// openRegularArtifact opens name under mroot only when every parent path
// component is an actual directory and the final entry is a regular file.
// The archive walk (filepath.WalkDir) never descends through a symbolic link
// directory, so a path reached through an interior symlink is not eligible.
// Each parent is checked through its own Root so the lookup itself never
// follows an interior link.
func openRegularArtifact(mroot *os.Root, name string) (*os.File, error) {
	parts := strings.Split(name, "/")
	cur := mroot
	owned := false
	defer func() {
		if owned {
			cur.Close()
		}
	}()
	for i := 0; i < len(parts)-1; i++ {
		st, err := cur.Lstat(parts[i])
		if err != nil {
			return nil, fmt.Errorf("stat artifact path: %s", protocol.Diagnostic(err.Error()))
		}
		if !st.IsDir() {
			return nil, &artifactIneligibleError{name: name, reason: fmt.Sprintf("path component %q is not a directory", strings.Join(parts[:i+1], "/"))}
		}
		next, err := cur.OpenRoot(parts[i])
		if err != nil {
			return nil, fmt.Errorf("open artifact directory: %s", protocol.Diagnostic(err.Error()))
		}
		if owned {
			cur.Close()
		}
		cur, owned = next, true
	}
	last := parts[len(parts)-1]
	st, err := cur.Lstat(last)
	if err != nil {
		return nil, fmt.Errorf("stat artifact: %s", protocol.Diagnostic(err.Error()))
	}
	if !st.Mode().IsRegular() {
		return nil, &artifactIneligibleError{name: name}
	}
	f, err := cur.OpenFile(last, os.O_RDONLY|nonblockFlag, 0)
	if err != nil {
		return nil, fmt.Errorf("open artifact: %s", protocol.Diagnostic(err.Error()))
	}
	fst, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat artifact: %s", protocol.Diagnostic(err.Error()))
	}
	if !fst.Mode().IsRegular() || !os.SameFile(st, fst) {
		f.Close()
		return nil, &artifactIneligibleError{name: name}
	}
	return f, nil
}

// openArtifact opens a regular file under dir/artifacts/<member>/<name>.
// member must be a single path element and name a valid slash-relative
// path. The artifacts directory and the member directory are resolved
// with Lstat to reject symlinked members; every path component under the
// member is checked without following symlinks, matching archiveOutputs'
// WalkDir eligibility. O_NONBLOCK keeps named pipes from blocking on open;
// they are rejected by the regular-file check afterwards.
func openArtifact(dir, member, name string) (*os.File, error) {
	if member == "" || name == "" || name == "." {
		return nil, fmt.Errorf("member and artifact name required")
	}
	if member == "." || !fs.ValidPath(member) || strings.Contains(member, "/") {
		return nil, fmt.Errorf("invalid member %q", member)
	}
	if !fs.ValidPath(name) {
		return nil, fmt.Errorf("invalid artifact name %q", name)
	}
	mroot, err := artifactRoot(dir, member)
	if err != nil {
		return nil, err
	}
	defer mroot.Close()
	return openRegularArtifact(mroot, name)
}

// queryTeam answers a cv_team call with member and/or artifact set. Memory
// state is read under t.mu; filesystem access happens after the lock is
// released.
func (t *team) queryTeam(id, artifact string, offset *int64) (string, error) {
	if offset != nil && (*offset < 0 || artifact == "") {
		return "", fmt.Errorf("offset requires an artifact and must not be negative")
	}
	t.mu.Lock()
	mem := t.members[id]
	if artifact == "" {
		r, err := t.recoveredSelectionLocked(id)
		if err != nil {
			t.mu.Unlock()
			return "", err
		}
		if r != nil {
			detail := t.recoveredDetailLocked(r)
			t.mu.Unlock()
			return bound(detail), nil
		}
	}
	if mem == nil {
		t.mu.Unlock()
		return "", fmt.Errorf("unknown member %q", id)
	}
	// memberStatusLocked reads mem.stopped, mem.running and the current
	// result, which the worker goroutines and handlers mutate under t.mu:
	// keep it inside the critical section.
	task, state := mem.task, t.memberStatusLocked(id)
	activity := liveActivitySuffix(mem, state, time.Now())
	item, round := mem.item, mem.deleg
	desc := mem.role
	if mem.prof != nil {
		desc += ", specialist " + mem.prof.def.ID
	}
	progress := strings.Join(mem.progress, "\n")
	var res *workResult
	resultStatus := ""
	if r := t.res[id]; r != nil {
		cp := *r
		res = &cp
		if cur := t.resultLocked(id); cur == r {
			if r.adopted {
				resultStatus = "integrated"
			} else {
				resultStatus = "returned, awaiting integration"
			}
		}
	}
	t.mu.Unlock()

	if artifact != "" {
		return t.readArtifactPage(id, artifact, offset)
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("%s (%s, %s)%s", id, desc, state, activity))
	if task != "" {
		lines = append(lines, "task: "+task)
	}
	if item != "" {
		lines = append(lines, fmt.Sprintf("item: %s, round: %d", item, round))
	}
	if res != nil {
		if res.summary != "" {
			status := ""
			if resultStatus != "" {
				status = ", " + resultStatus
			}
			lines = append(lines, fmt.Sprintf("last result (item %s, round %d%s): %s", res.item, res.deleg, status, res.summary))
		}
		if len(res.commits) > 0 {
			lines = append(lines, "commits: "+strings.Join(res.commits, ", "))
		}
		if res.err != nil {
			lines = append(lines, "last failure: "+protocol.Diagnostic(res.err.Error()))
		}
	}
	files, err := t.sharedFiles(id)
	if err != nil {
		return "", err
	}
	if len(files) > 0 {
		lines = append(lines, "shared files:", strings.Join(files, "\n"))
	} else {
		lines = append(lines, "shared files: none")
	}
	if progress != "" {
		lines = append(lines, "recent commands:", progress)
	}
	return bound(strings.Join(lines, "\n")), nil
}

func (t *team) readArtifactPage(id, name string, offset *int64) (string, error) {
	f, err := openArtifact(t.dir, id, name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return artifactPage(f, name, offset)
}

// Cache only digest-verified HTTP downloads, so paging always reads the
// same bytes and does not fetch the entire file again for every offset.
func (t *team) readArchivedArtifactPage(ctx context.Context, name, digest string, offset *int64) (string, error) {
	if name == "" || !protocol.ArtifactDigest(digest) || (offset != nil && *offset < 0) {
		return "", errors.New("archived artifact needs a name, lowercase digest and non-negative offset")
	}
	sink, ok := t.sink.(protocol.ArtifactSink)
	if !ok {
		return "", errors.New("execution artifact transport unavailable")
	}
	path := filepath.Join(t.dir, "download-"+digest)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		if err := tempwrite.Save(path, t.dir, 0600, func(dst io.Writer) error {
			return sink.FetchArtifact(ctx, "artifact", digest, dst)
		}); err != nil {
			return "", fmt.Errorf("fetch archived artifact: %s", protocol.ExecutionDiagnosticText(err.Error(), t.dir))
		}
	}
	f, err := openReadNoFollow(path)
	if err != nil {
		return "", errors.New("open downloaded artifact")
	}
	defer f.Close()
	return artifactPage(f, name, offset)
}

func artifactPage(f *os.File, name string, offset *int64) (string, error) {
	var at int64
	if offset != nil {
		at = *offset
	}
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat artifact: %s", protocol.Diagnostic(err.Error()))
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("artifact is not a regular file")
	}
	if at >= st.Size() {
		return fmt.Sprintf("%s: offset %d is past end of file (%d bytes)", name, at, st.Size()), nil
	}
	buf := make([]byte, min(queryChunk, st.Size()-at))
	n, err := f.ReadAt(buf, at)
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("read artifact: %s", protocol.Diagnostic(err.Error()))
	}
	buf = buf[:n]
	next := at + int64(len(buf))
	if next < st.Size() && len(buf) > 0 {
		// Trim an incomplete trailing UTF-8 rune split by the page
		// boundary; the next page starts at the rune. Only a valid
		// leading byte (0xC2-0xF4) with an incomplete rune counts;
		// invalid binary bytes are never trimmed.
		i := len(buf) - 1
		for i > 0 && len(buf)-i < utf8.UTFMax && buf[i]&0xC0 == 0x80 {
			i--
		}
		if b := buf[i]; b >= 0xC2 && b <= 0xF4 && !utf8.FullRune(buf[i:]) {
			buf = buf[:i]
			next = at + int64(len(buf))
		}
	}
	binary := bytes.IndexByte(buf, 0) >= 0 || (len(buf) > 0 && !utf8.Valid(buf))
	var out strings.Builder
	if binary {
		fmt.Fprintf(&out, "%s (binary, base64, bytes %d-%d):\n%s", name, at, next, base64.StdEncoding.EncodeToString(buf))
	} else {
		fmt.Fprintf(&out, "%s (bytes %d-%d):\n%s", name, at, next, buf)
	}
	if next < st.Size() {
		fmt.Fprintf(&out, "\n[next offset: %d]", next)
	}
	return out.String(), nil
}

// artifactRoot resolves dir/artifacts/<member> as an os.Root, rejecting
// symlinked artifacts or member directories along the way. Each level is
// opened through the previous root rather than by path, so a symlinked
// artifacts directory cannot anchor the lookup elsewhere.
func artifactRoot(dir, member string) (*os.Root, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open workspace: %w", err)
	}
	defer root.Close()
	art, err := root.OpenRoot("artifacts")
	if err != nil {
		return nil, fmt.Errorf("open artifacts: %w", err)
	}
	defer art.Close()
	st, err := root.Lstat("artifacts")
	if err != nil {
		return nil, fmt.Errorf("artifacts directory: %w", err)
	}
	if !st.Mode().IsDir() {
		return nil, fmt.Errorf("artifacts is not a directory")
	}
	st, err = art.Lstat(member)
	if err != nil {
		return nil, fmt.Errorf("member artifacts %q: %w", member, err)
	}
	if !st.Mode().IsDir() {
		return nil, fmt.Errorf("member artifacts %q is not a directory", member)
	}
	mroot, err := art.OpenRoot(member)
	if err != nil {
		return nil, fmt.Errorf("open member artifacts %q: %w", member, err)
	}
	return mroot, nil
}

// sharedFiles lists regular files under the member's artifacts directory
// through the member root, capped at maxSharedEntries. I/O errors are
// surfaced; a missing directory simply means no shared files.
func (t *team) sharedFiles(id string) ([]string, error) {
	mroot, err := artifactRoot(t.dir, id)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list shared files: %s", protocol.Diagnostic(err.Error()))
	}
	defer mroot.Close()
	var files []string
	capped := false
	err = fs.WalkDir(mroot.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("walk shared files: %w", err)
		}
		if d.IsDir() {
			return nil
		}
		if len(files) >= maxSharedEntries {
			capped = true
			return fs.SkipAll
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		files = append(files, fmt.Sprintf("%s (%d bytes)", path, info.Size()))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list shared files: %s", protocol.Diagnostic(err.Error()))
	}
	if capped {
		files = append(files, fmt.Sprintf("…[capped at %d entries]", maxSharedEntries))
	}
	return files, nil
}
