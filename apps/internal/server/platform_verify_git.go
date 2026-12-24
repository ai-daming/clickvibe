package server

// Read-only candidate fetch under a verification lease (#828). The lease
// authorizes exactly one thing: the Git Smart HTTP upload-pack channel of
// the bound project's repository, restricted to want lines naming the
// binding's exact candidate head. No ref is created or updated anywhere,
// no bundle is accepted, and the lease can never renew or replace an issue
// claim.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// verifyWants scans one stateless upload-pack request body for its want
// lines and returns the requested object names. Malformed pkt-lines make
// the whole request unparseable, so ok=false rejects it outright.
func verifyWants(body []byte) (wants []string, ok bool) {
	for i := 0; i+4 <= len(body); {
		n := 0
		for _, c := range body[i : i+4] {
			switch {
			case c >= '0' && c <= '9':
				n = n*16 + int(c-'0')
			case c >= 'a' && c <= 'f':
				n = n*16 + int(c-'a') + 10
			default:
				return nil, false
			}
		}
		if n == 0 {
			break // flush-pkt: the wants are complete
		}
		if n < 4 || i+n > len(body) {
			return nil, false
		}
		line := body[i+4 : i+n]
		line = bytes.TrimRight(line, "\n")
		if fields := strings.Fields(string(line)); len(fields) > 0 && fields[0] == "want" {
			if len(fields) < 2 {
				return nil, false
			}
			wants = append(wants, fields[1])
		}
		i += n
	}
	return wants, true
}

// execGitVerify serves the advertisement and the fetch for a claim holding
// a verification lease. Every want must be the binding's exact candidate
// head, so the Runner pins its checkout to exactly the reviewed candidate
// and nothing else in the repository.
func (s *Server) execGitVerify(w http.ResponseWriter, r *http.Request, lease, op string) {
	advertise := op == p.ExecGitPath+"info/refs"
	if (advertise && r.Method != http.MethodGet) || (!advertise && r.Method != http.MethodPost) {
		http.Error(w, "Git method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rec := s.verifyByLease(lease)
	if rec == nil {
		http.Error(w, "verification lease is not active", http.StatusForbidden)
		return
	}
	pr, ok := s.projects[rec.Request.Binding.Project]
	if !ok {
		http.Error(w, "verification lease is not active", http.StatusForbidden)
		return
	}
	log := w.(*requestLog)
	log.project = pr.Name

	var input io.Reader
	reply := &gitHTTPResponse{w: w, contentType: "application/x-git-upload-pack-result"}
	if advertise {
		if r.URL.Query().Get("service") != "git-upload-pack" {
			http.Error(w, "only git-upload-pack is available", http.StatusForbidden)
			return
		}
		reply.contentType = "application/x-git-upload-pack-advertisement"
		reply.prefix = gitAdvertisement
	} else {
		const maxRequest = 16 << 20
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Git request exceeds size limit", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				http.Error(w, "invalid Git request encoding", http.StatusBadRequest)
				return
			}
			defer z.Close()
			if body, err = io.ReadAll(http.MaxBytesReader(w, z, maxRequest)); err != nil {
				http.Error(w, "invalid Git request encoding", http.StatusBadRequest)
				return
			}
		} else if r.Header.Get("Content-Encoding") != "" && r.Header.Get("Content-Encoding") != "identity" {
			http.Error(w, "unsupported Git request encoding", http.StatusUnsupportedMediaType)
			return
		}
		wants, ok := verifyWants(body)
		if !ok || len(wants) == 0 {
			http.Error(w, "verification fetch must want the pinned candidate", http.StatusForbidden)
			return
		}
		for _, want := range wants {
			if want != rec.Request.Binding.Head {
				http.Error(w, "verification fetch is limited to the pinned candidate head", http.StatusForbidden)
				return
			}
		}
		input = bytes.NewReader(body)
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
	if advertise {
		args = append(args, "--advertise-refs")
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
		s.logGitInterrupt(ctx, pr.Name)
	}
}
