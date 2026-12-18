package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

var ErrStale = errors.New("execution no longer owns issue")

const ttl = 90 * time.Second

type lease struct {
	Job   p.Job
	Until time.Time
}
type Server struct {
	root     string
	projects map[string]p.Project
	hosts    map[string]p.Host
	board    bool
	now      func() time.Time
	mu       sync.Mutex // serialize short project-side decisions, never model calls or heartbeats
	cursor   int
	waits    map[string]string // most recent admission failure, display only
	leases   sync.Mutex
	active   map[string]*lease
	archive  sync.Mutex
}

func New(root string, projects []p.Project, hosts map[string]p.Host, board bool) (*Server, error) {
	s := &Server{waits: map[string]string{}, root: root, hosts: hosts, projects: map[string]p.Project{}, board: board, now: time.Now, active: map[string]*lease{}}
	for _, pr := range projects {
		if _, ok := s.projects[pr.Name]; ok || pr.Name == "" || hosts[pr.Name] == nil || pr.Base == "" || !filepath.IsAbs(pr.Path) {
			return nil, errors.New("invalid or duplicate project")
		}
		s.projects[pr.Name] = pr
	}
	if len(projects) == 0 {
		return nil, errors.New("no projects")
	}
	for _, dir := range []string{"leases", "events", "requests", "origins"} {
		if e := os.MkdirAll(filepath.Join(root, dir), 0700); e != nil {
			return nil, e
		}
	}
	files, e := os.ReadDir(filepath.Join(root, "leases"))
	if e != nil {
		return nil, e
	}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		var l lease
		data, e := os.ReadFile(filepath.Join(root, "leases", f.Name()))
		if e != nil {
			return nil, e
		}
		if e = json.Unmarshal(data, &l); e != nil {
			return nil, e
		}
		if pr, ok := s.projects[l.Job.Project.Name]; ok && policy(pr) == policy(l.Job.Project) && s.now().Before(l.Until) {
			s.active[l.Job.Claim] = &l
		}
	}
	return s, nil
}
func atomicWrite(path string, v any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".write-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(v)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
func token() string { var b [24]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func (s *Server) Projects() []string {
	names := make([]string, 0, len(s.projects))
	for name := range s.projects {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
func (s *Server) persist(l *lease) error {
	return atomicWrite(filepath.Join(s.root, "leases", l.Job.Claim+".json"), l)
}
func (s *Server) owner(name, id string) string {
	s.leases.Lock()
	defer s.leases.Unlock()
	for k, l := range s.active {
		if !s.now().Before(l.Until) {
			delete(s.active, k)
			_ = os.Remove(filepath.Join(s.root, "leases", k+".json"))
			continue
		}
		if l.Job.Project.Name == name && l.Job.Issue.ID == id {
			return k
		}
	}
	return ""
}
func (s *Server) current(key string, renew bool) (p.Job, error) {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || !s.now().Before(l.Until) {
		return p.Job{}, ErrStale
	}
	if renew {
		n := *l
		n.Until = s.now().Add(ttl)
		if err := s.persist(&n); err != nil {
			return p.Job{}, err
		}
		*l = n
	}
	return l.Job, nil
}
func (s *Server) release(key string) error {
	if key == "" {
		return nil
	}
	s.leases.Lock()
	defer s.leases.Unlock()
	if _, ok := s.active[key]; !ok {
		return nil
	}
	if e := os.Remove(filepath.Join(s.root, "leases", key+".json")); e != nil && !os.IsNotExist(e) {
		return e
	}
	delete(s.active, key)
	return nil
}
func (s *Server) Items(ctx context.Context, name string) ([]p.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name != "" && s.hosts[name] == nil {
		return nil, errors.New("unknown project")
	}
	items := []p.Item{}
	for _, n := range s.Projects() {
		if name != "" && name != n {
			continue
		}
		issues, e := s.hosts[n].List(ctx)
		if e != nil {
			return nil, e
		}
		for _, i := range issues {
			d, e := readDecision(ctx, s.projects[n], i.ID)
			if e != nil {
				return nil, e
			}
			x := p.Item{Project: n, Issue: i, Status: d.Hold, Detail: d.Detail}
			if d.Delivery != nil {
				x.PR = d.Delivery.PR
			}
			switch {
			case i.Closed:
				x.Status = "closed"
			case d.Hold != "":
			case s.owner(n, i.ID) != "":
				x.Status = "running"
			case s.waits[hash(n, i.ID)] != "":
				x.Status = "blocked"
				x.Detail = s.waits[hash(n, i.ID)]
			case !admits(s.projects[n], i):
				x.Status = "blocked"
			default:
				x.Status = "available"
			}
			items = append(items, x)
		}
	}
	return items, nil
}
func (s *Server) Create(ctx context.Context, name, title, body, id string) (p.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hosts[name]
	if h == nil || strings.TrimSpace(title) == "" || id == "" {
		return p.Issue{}, errors.New("project, title and request ID required")
	}
	path := filepath.Join(s.root, "requests", hash(name, id))
	var prev struct {
		Digest string
		Issue  p.Issue
	}
	if data, e := os.ReadFile(path); e == nil {
		if e = json.Unmarshal(data, &prev); e != nil {
			return p.Issue{}, e
		}
		if prev.Digest != hash(title, body) {
			return p.Issue{}, errors.New("request ID was used for different issue")
		}
		if prev.Issue.ID != "" {
			return prev.Issue, nil
		}
	} else if !os.IsNotExist(e) {
		return p.Issue{}, e
	}
	issue, e := h.Create(ctx, title, body, hash(name, id))
	if e != nil {
		return p.Issue{}, e
	}
	prev.Digest = hash(title, body)
	prev.Issue = issue
	return issue, atomicWrite(path, prev)
}
func (s *Server) Claim(ctx context.Context) (p.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := s.Projects()
	var failures error
	for offset := range names {
		idx := (s.cursor + offset) % len(names)
		n := names[idx]
		h := s.hosts[n]
		pr := s.projects[n]
		issues, e := h.List(ctx)
		if e != nil {
			failures = errors.Join(failures, e)
			continue
		}
		for _, i := range issues {
			if !admits(pr, i) || s.owner(n, i.ID) != "" {
				continue
			}
			d, e := readDecision(ctx, pr, i.ID)
			if e != nil {
				return p.Job{}, e
			}
			if d.Hold != "" {
				if d.Delivery != nil && (d.Delivery.Pending != "" || d.Hold == "approval") {
					if err := s.recover(ctx, pr, i, &d); err != nil {
						failures = errors.Join(failures, err)
					}
				}
				continue
			}
			delete(s.waits, hash(n, i.ID))
			fresh, e := h.Get(ctx, i.ID)
			if e != nil {
				failures = errors.Join(failures, e)
				continue
			}
			if err := s.eligible(ctx, pr, fresh); err != nil {
				s.waits[hash(n, i.ID)] = Safe(err)
				if !errors.Is(err, errBlocked) {
					failures = errors.Join(failures, err)
				}
				continue
			}
			j, e := s.prepare(ctx, pr, fresh, d)
			if e != nil {
				failures = errors.Join(failures, e)
				continue
			}
			if j.Claim == "" {
				continue
			}
			l := &lease{Job: j, Until: s.now().Add(ttl)}
			s.leases.Lock()
			// Archive routing outlives a lease. No historical record can
			// restore permission to act on the issue.
			err := atomicWrite(filepath.Join(s.root, "origins", hash(j.Claim)), origin{Project: n, Issue: i.ID, Profiles: pr.WorkerProfiles})
			if err == nil {
				err = s.persist(l)
			}
			if err == nil {
				s.active[j.Claim] = l
			}
			s.leases.Unlock()
			if err != nil {
				return p.Job{}, err
			}
			s.cursor = (idx + 1) % len(names)
			return j, nil
		}
	}
	return p.Job{}, failures
}

// The server owns the remote. A team can only refresh its own target.
func (s *Server) base(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return "", err
	}
	return s.projectBase(ctx, j.Project)
}

// Feedback reads the latest human decision feedback bound to a live claim.
func (s *Server) feedback(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return "", err
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return "", err
	}
	return d.Feedback, nil
}

// Read the configured branch through its host. Caller holds s.mu.
func (s *Server) projectBase(ctx context.Context, pr p.Project) (string, error) {
	tip, err := s.hosts[pr.Name].Base(ctx)
	if err != nil {
		return "", err
	}
	if err := verifyObject(ctx, pr.Path, tip); err != nil {
		return "", err
	}
	return tip, nil
}

func (s *Server) prepare(ctx context.Context, pr p.Project, i p.Issue, d decision) (p.Job, error) {
	h := s.hosts[pr.Name]
	base, e := s.projectBase(ctx, pr)
	if e != nil {
		return p.Job{}, e
	}
	b := d.Branch
	if b == "" {
		b = branch(i.ID)
	}
	old, e := h.Lookup(ctx, i.ID, b)
	if e != nil {
		return p.Job{}, e
	}
	if (old.Merged || old.Closed) && d.Partial == "" {
		d.Hold = "needs_input"
		d.Detail = "Prior PR is closed. Verify external delivery before continuing."
		return p.Job{}, d.save(ctx, pr, i.ID)
	}
	head, e := git(ctx, pr.Path, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+b)
	if e != nil {
		return p.Job{}, e
	}
	if head == "" {
		head = old.Head
	}
	if head != "" {
		if e := verifyObject(ctx, pr.Path, head); e != nil {
			return p.Job{}, e
		}
	}
	return p.Job{PriorPR: old, Claim: token(), Project: pr, Issue: i, Digest: digest(i), Branch: b, Base: base, Head: head, Feedback: d.Feedback, Board: s.board}, nil
}
func (s *Server) Act(ctx context.Context, a p.Action) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr, ok := s.projects[a.Project]
	if !ok {
		return errors.New("unknown project")
	}
	i, e := s.hosts[pr.Name].Get(ctx, a.Issue)
	if e != nil {
		return e
	}
	if i.Closed {
		return errors.New("issue already closed")
	}
	d, e := readDecision(ctx, pr, i.ID)
	if e != nil {
		return e
	}
	if d.Hold == "cancelled" && a.Action != "cancel" {
		return errors.New("work on this issue was cancelled")
	}
	if d.Delivery != nil && d.Delivery.Pending != "" && d.Delivery.Pending != "checks" {
		if a.Action != "resume" {
			return errors.New("verify the pending write before changing the decision")
		}
		return s.recover(ctx, pr, i, &d)
	}
	switch a.Action {
	case "approve":
		if d.Hold != "approval" || d.Delivery == nil || a.Head == "" || a.Head != d.Delivery.PR.Head {
			return errors.New("approval requires the currently reviewed head")
		}
		if e := s.audit(a); e != nil {
			return e
		}
		d.Delivery.Authorized = true
		if err := s.land(ctx, pr, i, &d); err != nil {
			return err
		}
		if d.Delivery == nil {
			return errors.New(d.Detail)
		}
		return nil
	case "pause", "cancel":
		if d.Delivery != nil {
			d.Delivery.Pending = ""
			d.Delivery.Authorized = false
		}
		d.Hold = "paused"
		if a.Action == "cancel" {
			d.Hold = "cancelled"
		}
		d.Detail = a.Text
	case "resume", "reply", "partial":
		if a.Action != "resume" && strings.TrimSpace(a.Text) == "" {
			return errors.New("human decision requires text")
		}
		if d.Hold == "approval" && a.Action == "resume" {
			return errors.New("approve the current candidate or provide feedback")
		}
		if a.Action == "resume" && d.Hold == "paused" && d.Delivery != nil && !d.Delivery.PR.Merged && d.Delivery.Policy == policy(pr) && d.Delivery.Review.Digest == digest(i) {
			d.Hold = "approval"
			d.Detail = d.Delivery.Summary
			break
		}
		if d.Delivery != nil && d.Delivery.PR.Merged && d.Partial != "" {
			d.Branch = branch(i.ID + "-" + d.Delivery.PR.Head)
			d.Partial = ""
		}
		if a.Action == "partial" {
			d.Partial = a.Text
		}
		if a.Text != "" {
			d.Feedback += "\n" + a.Action + ": " + a.Text
		}
		d.Hold = ""
		d.Detail = ""
		d.Delivery = nil
	default:
		return fmt.Errorf("unknown action %q", a.Action)
	}
	if e := s.audit(a); e != nil {
		return e
	}
	if err := d.save(ctx, pr, i.ID); err != nil {
		return err
	}
	if a.Action == "reply" {
		// A reply feeds the running team; its claim stays valid.
		return nil
	}
	return s.release(s.owner(pr.Name, i.ID))
}
