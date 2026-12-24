package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const gitAdvertisement = "001e# service=git-upload-pack\n0000"

func (s *Server) execGitRead(w http.ResponseWriter, r *http.Request, key, op string) {
	advertise := op == p.ExecGitPath+"info/refs"
	if (advertise && r.Method != http.MethodGet) || (!advertise && r.Method != http.MethodPost) {
		http.Error(w, "Git method not allowed", http.StatusMethodNotAllowed)
		return
	}
	j, err := s.current(key, false)
	if err != nil {
		execGitError(w, err)
		return
	}
	if advertise && r.URL.Query().Get("service") != "git-upload-pack" {
		http.Error(w, "only git-upload-pack is available", http.StatusForbidden)
		return
	}
	pr, ok := s.projects[j.Project.Name]
	if !ok || pr.Path != j.Project.Path {
		execGitError(w, ErrStale)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.GitTransferTimeout)
	defer cancel()
	rc := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	defer rc.SetReadDeadline(time.Time{})
	defer rc.SetWriteDeadline(time.Time{})

	args := []string{"-c", "uploadpack.allowAnySHA1InWant=true", "upload-pack", "--stateless-rpc"}
	reply := &gitHTTPResponse{w: w, contentType: "application/x-git-upload-pack-result"}
	var input io.Reader
	if advertise {
		args = append(args, "--advertise-refs")
		reply.contentType = "application/x-git-upload-pack-advertisement"
		reply.prefix = gitAdvertisement
	} else {
		const maxRequest = 16 << 20
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		input = r.Body
		switch r.Header.Get("Content-Encoding") {
		case "", "identity":
		case "gzip":
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, "invalid Git request encoding", http.StatusBadRequest)
				return
			}
			defer z.Close()
			input = http.MaxBytesReader(w, z, maxRequest)
		default:
			http.Error(w, "unsupported Git request encoding", http.StatusUnsupportedMediaType)
			return
		}
	}
	cmd := gitexec.Command(ctx, append(args, "--", pr.Path)...)
	cmd.Stdin, cmd.Stdout = input, reply
	if v := r.Header.Get("Git-Protocol"); v == "version=2" || v == "version=1" {
		cmd.Env = append(cmd.Env, "GIT_PROTOCOL="+v)
	}
	if err := cmd.Run(); err != nil {
		if !reply.started && ctx.Err() != nil {
			execGitError(w, ctx.Err())
			return
		}
		if !reply.started {
			execGitError(w, errors.New("Git upload-pack failed"))
			return
		}
		// A started Git response can only fail as an interrupted stream.
		s.logGitInterrupt(ctx, pr.Name)
		panic(http.ErrAbortHandler)
	}
}

func (s *Server) logGitInterrupt(ctx context.Context, project string) {
	slog.WarnContext(ctx, "Git upload-pack interrupted", "project", project)
}

type gitHTTPResponse struct {
	w                   http.ResponseWriter
	contentType, prefix string
	started             bool
}

func (r *gitHTTPResponse) Write(data []byte) (int, error) {
	if !r.started {
		r.started = true
		r.w.Header().Set("Content-Type", r.contentType)
		r.w.Header().Set("Cache-Control", "no-store")
		if r.prefix != "" {
			if _, err := io.WriteString(r.w, r.prefix); err != nil {
				return 0, err
			}
		}
	}
	return r.w.Write(data)
}

func (s *Server) execGitBundle(w http.ResponseWriter, r *http.Request, key string) {
	if r.Method != http.MethodPost {
		http.Error(w, "Git bundle requires POST", http.StatusMethodNotAllowed)
		return
	}
	j, err := s.current(key, false)
	if err != nil {
		execGitError(w, err)
		return
	}
	log := w.(*requestLog)
	log.secrets = append([]string{j.Project.Path, s.root}, log.secrets...)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(p.GitTransferTimeout))
	defer rc.SetReadDeadline(time.Time{})
	const maxUpload = p.MaxGitBundleBytes + p.MaxGitResultBytes + (64 << 10)
	if r.ContentLength > maxUpload {
		execGitError(w, &http.MaxBytesError{Limit: maxUpload})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	form, err := r.MultipartReader()
	if err != nil {
		execGitError(w, errors.New("invalid Git bundle request"))
		return
	}
	meta, err := form.NextPart()
	if err != nil {
		execGitError(w, errors.New("missing Git delivery result"))
		return
	}
	if meta.FormName() == p.ExecBundleProgressPart {
		s.execGitProgress(w, r, key, form, meta, rc)
		return
	}
	if meta.FormName() != "result" {
		execGitError(w, errors.New("missing Git delivery result"))
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, meta, p.MaxGitResultBytes))
	dec.DisallowUnknownFields()
	var result p.Result
	if err := dec.Decode(&result); err != nil {
		execGitError(w, fmt.Errorf("invalid Git delivery result: %w", err))
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		execGitError(w, errors.New("trailing Git delivery result"))
		return
	}
	if result.Status != "ready" || !p.GitOID(result.Head) {
		execGitError(w, errors.New("invalid Git delivery candidate"))
		return
	}
	part, err := form.NextPart()
	transfer := &candidateTransfer{}
	if err != io.EOF {
		if err != nil {
			execGitError(w, errors.New("invalid Git bundle part"))
			return
		}
		var cleanup func()
		transfer, cleanup, err = receiveCandidateBundle(w, s, form, part)
		if err != nil {
			return
		}
		defer cleanup()
	}
	_ = rc.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	if err := s.finish(ctx, key, result, transfer); err != nil {
		execGitError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// The development-progress upload rides the same endpoint and bundle
// channel as a formal delivery, but it is mutually exclusive with the
// result part: a progress write never calls Finish and never releases the
// lease, so the two request shapes must never be confused.
func (s *Server) execGitProgress(w http.ResponseWriter, r *http.Request, key string, form *multipart.Reader, meta *multipart.Part, rc *http.ResponseController) {
	dec := json.NewDecoder(http.MaxBytesReader(w, meta, p.MaxGitResultBytes))
	dec.DisallowUnknownFields()
	var upload p.ProgressUpload
	if err := dec.Decode(&upload); err != nil {
		execGitError(w, fmt.Errorf("invalid development progress upload: %w", err))
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		execGitError(w, errors.New("trailing development progress upload"))
		return
	}
	part, err := form.NextPart()
	if err == io.EOF {
		execGitError(w, errors.New("development progress requires its Git bundle"))
		return
	}
	if err != nil {
		execGitError(w, errors.New("invalid Git bundle part"))
		return
	}
	transfer, cleanup, err := receiveCandidateBundle(w, s, form, part)
	if err != nil {
		return
	}
	defer cleanup()
	_ = rc.SetReadDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	if err := s.saveProgress(ctx, key, upload.Progress, transfer); err != nil {
		execGitError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// receiveCandidateBundle stages one uploaded bundle part in a disposable
// payload directory. On a rejected request it has already written the
// error response and returns a nil transfer. The returned cleanup must be
// deferred by the caller so the staged pack stays readable until delivery
// or progress validation finishes.
func receiveCandidateBundle(w http.ResponseWriter, s *Server, form *multipart.Reader, part *multipart.Part) (*candidateTransfer, func(), error) {
	if part == nil || part.FormName() != "bundle" {
		err := errors.New("invalid Git bundle part")
		execGitError(w, err)
		return nil, nil, err
	}
	transfer := &candidateTransfer{}
	lock, tmp, err := tempwrite.Create(filepath.Join(s.root, "tmp"), tempwrite.DirPrefix)
	if err != nil {
		err = errors.New("create Git bundle staging")
		execGitError(w, err)
		return nil, nil, err
	}
	cleanup := func() { tempwrite.Note(tempwrite.Finish(lock, tmp)) }
	fail := func(err error) (*candidateTransfer, func(), error) {
		execGitError(w, err)
		cleanup()
		return nil, nil, err
	}
	transfer.dir = filepath.Join(tmp, tempwrite.PayloadName)
	if err := os.Mkdir(transfer.dir, 0700); err != nil {
		return fail(errors.New("create Git bundle payload"))
	}
	transfer.bundle = filepath.Join(transfer.dir, "candidate.bundle")
	if err := receiveGitBundle(transfer.bundle, http.MaxBytesReader(w, part, p.MaxGitBundleBytes)); err != nil {
		return fail(fmt.Errorf("receive Git bundle: %w", err))
	}
	if _, err := form.NextPart(); err != io.EOF {
		return fail(errors.New("trailing Git bundle payload"))
	}
	return transfer, cleanup, nil
}

func execGitError(w http.ResponseWriter, err error) {
	var oversized *http.MaxBytesError
	var progress *progressOutcomeError
	var retryable *progressRetryableError
	status := http.StatusUnprocessableEntity
	msg := err.Error()
	switch {
	case errors.Is(err, p.ErrProgressExpectMismatch):
		// The compare-and-swap lost: another confirmed write owns the ref.
		status = http.StatusPreconditionFailed
	case errors.As(err, &progress), errors.As(err, &retryable):
		status = http.StatusInternalServerError
	case errors.Is(err, ErrStale):
		w.Header().Set("X-ClickVibe-Lease-Expired", "1")
		msg, status = "execution claim is not active", http.StatusConflict
	case errors.As(err, &oversized):
		msg, status = "Git request exceeds size limit", http.StatusRequestEntityTooLarge
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		msg, status = "Git operation timed out", http.StatusRequestTimeout
	}
	log := w.(*requestLog)
	log.cause = log.SafeError(msg)
	http.Error(w, log.cause, status)
}

func receiveGitBundle(path string, body io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, body)
	return errors.Join(err, f.Close())
}

type candidateTransfer struct {
	dir, bundle, pack string
}

// Stage in a disposable bare repo whose alternate is the project's object
// database. The bundle cannot name a project ref to update, and pack
// verification and the delivery proofs can read the new objects in isolation.
func (x *candidateTransfer) stage(ctx context.Context, pr p.Project, j p.Job, head string) (p.Project, error) {
	if x.bundle == "" {
		if j.Queue != nil || j.Head == "" || j.Head != head {
			return pr, errors.New("candidate delivery requires its Git bundle")
		}
		return pr, nil
	}
	staged, err := x.stageHead(ctx, pr, head)
	if err != nil {
		return pr, err
	}
	// Ordinary delivery checks this in verify, after resolving the
	// review baseline. Queue synthesis uses separate verification.
	if j.Queue != nil {
		if err := verifyNoProgressHistory(ctx, staged.Path, j.Base, head); err != nil {
			return pr, err
		}
	}
	return staged, nil
}

func (x *candidateTransfer) stageHead(ctx context.Context, pr p.Project, head string) (p.Project, error) {
	ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	format, err := git(ctx, pr.Path, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return pr, errors.New("read project object format")
	}
	objects, err := git(ctx, pr.Path, nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil || strings.ContainsAny(objects, "\r\n") {
		return pr, errors.New("locate project object database")
	}
	staging := filepath.Join(x.dir, "repo.git")
	if err := gitexec.Command(ctx, "init", "--bare", "--template=", "--object-format="+format, staging).Run(); err != nil {
		return pr, errors.New("initialize Git bundle staging")
	}
	if err := os.WriteFile(filepath.Join(staging, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
		return pr, errors.New("set Git bundle prerequisites")
	}
	staged := pr
	staged.Path = staging
	var heads bytes.Buffer
	list := gitexec.Command(ctx, "-C", staging, "bundle", "list-heads", x.bundle)
	list.Stdout = &boundedArtifactWriter{w: &heads, remaining: 4096}
	err = list.Run()
	fields := strings.Fields(heads.String())
	if err != nil || len(fields) != 2 || fields[0] != head {
		return pr, errors.New("Git bundle must advertise exactly the submitted candidate")
	}
	cmd := gitexec.Command(ctx, "-C", staging, "bundle", "unbundle", x.bundle)
	if err := cmd.Run(); err != nil {
		return pr, errors.New("Git bundle unpack failed: invalid pack or missing prerequisites")
	}
	dir := filepath.Join(staging, "objects", "pack")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return pr, errors.New("read staged Git pack")
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".pack" {
			if x.pack != "" {
				return pr, errors.New("multiple staged Git packs")
			}
			x.pack = filepath.Join(dir, entry.Name())
		}
	}
	if x.pack == "" {
		return pr, errors.New("missing staged Git pack")
	}
	if err := gitexec.Command(ctx, "-C", staging, "index-pack", "--strict", "--verify", x.pack).Run(); err != nil {
		return pr, errors.New("Git candidate pack failed strict validation")
	}
	return staged, nil
}

// Import only the already validated pack, without interpreting any names
// from bundle metadata or altering project refs during the import.
func (x *candidateTransfer) promote(ctx context.Context, pr p.Project) error {
	if x == nil || x.pack == "" {
		return nil
	}
	f, err := os.Open(x.pack)
	if err != nil {
		return errors.New("open staged Git pack")
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
	defer cancel()
	cmd := gitexec.Command(ctx, "-C", pr.Path, "index-pack", "--stdin")
	cmd.Stdin = f
	if err := cmd.Run(); err != nil {
		return errors.New("install verified Git candidate pack")
	}
	return nil
}

func (s *Server) acceptTaskRef(ctx context.Context, key string, pr p.Project, branch, head, previous string, x *candidateTransfer) error {
	if !strings.HasPrefix(branch, "clickvibe/") || branch == pr.Base || slices.Contains(pr.ProtectedBranches, branch) {
		return errors.New("refusing protected task branch")
	}
	if _, err := s.current(key, false); err != nil {
		return err
	}
	if err := x.promote(ctx, pr); err != nil {
		return err
	}
	if _, err := s.current(key, false); err != nil {
		return err
	}
	_, err := git(ctx, pr.Path, nil, "update-ref", "--no-deref", "refs/heads/"+branch, head, previous)
	if err != nil && ctx.Err() == nil && currentHead(ctx, pr, branch, head) == nil {
		// A previous delivery may have installed this exact candidate just
		// before losing its receipt. The ref proves no write is needed.
		return nil
	}
	return err
}
