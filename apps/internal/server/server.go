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

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var ErrStale = errors.New("execution no longer owns issue")

const ttl = 90 * time.Second

type lease struct {
	QuestionID string `json:",omitempty"`
	Job        p.Job
	Until      time.Time
	Started    bool // The Lead has a worktree and can receive comments.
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
	notify   []func(p.Item, p.Comment)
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
	key, _, _ := s.ownership(name, id)
	return key
}

// activeLease returns a copy of the lease currently holding the issue, if
// any, without ownership()'s side effects: this is a read for display, so
// an expired lease is simply absent — never cleaned up, announced or
// removed here, and no business state changes.
func (s *Server) activeLease(name, id string) (lease, bool) {
	s.leases.Lock()
	defer s.leases.Unlock()
	for _, l := range s.active {
		if s.now().Before(l.Until) && l.Job.Project.Name == name && l.Job.Issue.ID == id {
			return *l, true
		}
	}
	return lease{}, false
}
func (s *Server) ownership(name, id string) (string, bool, string) {
	s.leases.Lock()
	defer s.leases.Unlock()
	for k, l := range s.active {
		if !s.now().Before(l.Until) {
			if l.Started {
				it := p.Item{Project: l.Job.Project.Name, Issue: l.Job.Issue}
				s.announce(k, "finish", it, "#"+it.Issue.ID+" 本次执行中断，Team 的领取权已过期，尚未确认交付。")
			}
			delete(s.active, k)
			_ = os.Remove(filepath.Join(s.root, "leases", k+".json"))
			continue
		}
		if l.Job.Project.Name == name && l.Job.Issue.ID == id {
			return k, l.Started, l.QuestionID
		}
	}
	return "", false, ""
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

// Caller holds mu. Announce the result only once the project decision
// has been saved and the claim has actually been released.
func (s *Server) release(key string, issue p.Issue, d *decision) error {
	if key == "" {
		return nil
	}
	s.leases.Lock()
	l := s.active[key]
	if l == nil {
		s.leases.Unlock()
		return nil
	}
	if e := os.Remove(filepath.Join(s.root, "leases", key+".json")); e != nil && !os.IsNotExist(e) {
		s.leases.Unlock()
		return e
	}
	delete(s.active, key)
	s.leases.Unlock()
	it := s.item(l.Job.Project.Name, issue, *d)
	s.announce(key, "finish", it, "本次执行结束。"+it.Reply())
	return nil
}

// Item reads just the bound issue, including a closed one absent from List.
func (s *Server) Item(ctx context.Context, name, id string) (p.Item, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readItem(ctx, name, id)
}

func (s *Server) readItem(ctx context.Context, name, id string) (p.Item, error) {
	h := s.hosts[name]
	if h == nil || id == "" {
		return p.Item{}, errors.New("unknown project or issue")
	}
	issue, err := h.Get(ctx, id)
	if err != nil {
		return p.Item{}, err
	}
	d, err := readDecision(ctx, s.projects[name], id)
	if err != nil {
		return p.Item{}, err
	}
	return s.item(name, issue, d), nil
}
func (s *Server) item(n string, i p.Issue, d decision) p.Item {
	x := p.Item{Project: n, Issue: i, Status: d.Hold, Detail: d.Detail, Proposal: itemProposal(&d)}
	if d.Delivery != nil {
		x.PR = d.Delivery.PR
		x.TargetBranch = s.projects[n].Base
	}
	key, started, question := s.ownership(n, i.ID)
	switch {
	case i.Closed:
		x.Status = "closed"
	case d.Hold != "":
	case started:
		x.Status = "running"
		x.QuestionID = question
		if question != "" {
			x.Detail = "" // Only Discussion loads the original question from the Issue.
		}
	case key != "":
		x.Status = "starting"
	case s.waits[hash(n, i.ID)] != "":
		x.Status = "blocked"
		x.Detail = s.waits[hash(n, i.ID)]
	case !admits(s.projects[n], i):
		x.Status = "blocked"
	default:
		x.Status = "available"
	}
	return x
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
			items = append(items, s.item(n, i, d))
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
					receipt := d.Delivery.ApprovalMessage
					if err := s.recover(ctx, pr, i, &d); err != nil {
						failures = errors.Join(failures, err)
					} else if receipt != "" && (d.Delivery == nil || d.Delivery.Pending == "") && d.Hold != "approval" {
						// Reuse the normal delivery check. No separate card polling loop.
						i.Closed = d.Hold == "closed"
						it := s.item(n, i, d)
						s.emit(it, p.Comment{Role: "server", ID: receipt, Text: it.Reply(), At: s.now().UTC()})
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

// issue reads the issue as the platform holds it right now, so a Team can
// detect an edit that arrived after its claim. Same lock discipline as base.
func (s *Server) issue(ctx context.Context, key string) (p.Issue, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return p.Issue{}, err
	}
	return s.hosts[j.Project.Name].Get(ctx, j.Issue.ID)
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
	comments, e := teamComments(ctx, h, i.ID, d)
	if e != nil {
		return p.Job{}, e
	}
	// Hand over the recorded plan together with the digest it was recorded
	// against: the taking-over Team keeps it applicable on a match and shows
	// it as superseded context on a mismatch. The previous round's facts
	// travel with it, and so does the issue's full review history, so the
	// new Lead and Reviewer can judge what a change invalidated, what
	// previous reviewers found, and what is still unresolved.
	return p.Job{ArtifactDir: s.artifactDir(pr.Name, i.ID), PriorPR: old, Claim: token(), Project: pr, Issue: i, Digest: digest(i), Branch: b, Base: base, Head: head, Spec: d.Spec, SpecDigest: d.SpecDigest, Handoff: d.Handoff, Rounds: d.Rounds, Feedback: p.Transcript(comments), Board: s.board}, nil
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
	// A closed issue takes no more execution actions. Body decisions stay
	// reachable: adopt is refused honestly inside the decision, and reject
	// cleans up a leftover proposal without any external write.
	if i.Closed && a.Action != "adopt_body" && a.Action != "reject_body" {
		return errors.New("issue already closed")
	}
	d, e := readDecision(ctx, pr, i.ID)
	if e != nil {
		return e
	}
	if a.ExpectedStatus != "" && a.ExpectedStatus != s.item(pr.Name, i, d).Status {
		return errors.New("工单状态已变化，请核对最新状态")
	}
	if a.ExpectedStatus == "approval" && a.Action == "reply" && (d.Delivery == nil || a.Head == "" || d.Delivery.PR.Head != a.Head) {
		return errors.New("候选已变化，请核对最新版本")
	}
	if d.Hold == "cancelled" && a.Action != "cancel" {
		return errors.New("work on this issue was cancelled")
	}
	if d.Delivery != nil && d.Delivery.Pending != "" && d.Delivery.Pending != "checks" {
		if a.Action != "resume" {
			return errors.New("上一次交付写入结果未核实，请先恢复以核对实际结果")
		}
		return s.recover(ctx, pr, i, &d)
	}
	switch a.Action {
	case "adopt_body", "reject_body":
		if d.Proposal == nil {
			return errors.New("没有待确认的正文修改提案")
		}
		// Bind the decision to the exact proposal inside the server lock: a
		// proposal replaced on the same body version carries a new token, so
		// an entry bound to an older proposal can never act on the replacement.
		if a.Digest == "" || a.Digest != d.Proposal.ID {
			return errors.New("提案已更新或已处理，请刷新后以最新提案为准")
		}
		if e := s.audit(a); e != nil {
			return e
		}
		return s.decideBody(ctx, pr, i, &d, a)
	case "approve":
		if d.Hold != "approval" || d.Delivery == nil || a.Head == "" || a.Head != d.Delivery.PR.Head {
			return errors.New("approval requires the currently reviewed head")
		}
		if e := s.audit(a); e != nil {
			return e
		}
		d.Delivery.Authorized = true
		d.Delivery.ApprovalMessage = a.RequestID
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
			d.Delivery.ApprovalMessage = ""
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
		if a.Text != "" {
			if err := s.postComment(ctx, pr.Name, i.ID, p.Comment{Role: "user", Text: a.Text, RequestID: a.RequestID}); err != nil {
				return err
			}
		}
		if a.Action == "reply" && d.Hold == "" {
			return s.audit(a)
		}
		if a.Action == "resume" && d.Hold == "paused" && d.Delivery != nil && !d.Delivery.PR.Merged && d.Delivery.Policy == policy(pr) &&
			d.Delivery.Review.Digest == digest(i) {
			// Only the exact version its review judged resumes into approval;
			// a changed issue falls through and the round is withdrawn below
			// with its facts kept for the next claim.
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
		// The round is withdrawn: keep its verifiable facts for the next
		// claim before the delivery record goes away.
		keepRound(&d, "人工在对话中提出了新的要求，上一轮交付已退回。")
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
	return s.release(s.owner(pr.Name, i.ID), i, &d)
}
