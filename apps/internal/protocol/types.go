// Package protocol contains the small contract shared by the project server,
// its intake channels and a replaceable execution team. All IDs are opaque.
package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// FeedbackDigest identifies the feedback content a result acknowledged.
func FeedbackDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ErrBaseChanged is returned only when the host detected a moved target
// before attempting the write. Never use it for an ambiguous write.
var ErrBaseChanged = errors.New("target branch advanced")

// A profile is optional. Team-local names alone never establish a shared identity.
type Profile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}
type Project struct {
	WorkerProfiles    map[string]Profile `json:"worker_profiles,omitempty"`
	Name              string             `json:"name"`
	Kind              string             `json:"kind"`           // local or github
	Path              string             `json:"path"`           // absolute path of an existing local checkout
	Repo              string             `json:"repo,omitempty"` // GitHub owner/name
	Base              string             `json:"base"`
	Checks            [][]string         `json:"checks"`                   // argv, run on the candidate
	AllNewIssues      bool               `json:"all_new_issues,omitempty"` // GitHub: snapshot existing issues, accept new ones without a label
	RequiredLabel     string             `json:"required_label,omitempty"`
	Manual            bool               `json:"manual,omitempty"`
	ProtectedPaths    []string           `json:"protected_paths,omitempty"`
	ProtectedBranches []string           `json:"protected_branches,omitempty"`
	RequireSpec       bool               `json:"require_spec,omitempty"`
	RequiredCI        []string           `json:"required_ci,omitempty"`
}
type Issue struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	URL          string   `json:"url,omitempty"`
	Closed       bool     `json:"closed,omitempty"`
	Labels       []string `json:"labels,omitempty"`
	Dependencies []string `json:"dependencies,omitempty"`
}
type PR struct {
	ID     string `json:"id"`
	URL    string `json:"url,omitempty"`
	Branch string `json:"branch"`
	Head   string `json:"head"`
	Base   string `json:"base"` // SHA
	Merged bool   `json:"merged"`
	Closed bool   `json:"closed"`
}
type Review struct {
	Decision string `json:"decision"` // approve, changes, wait
	Message  string `json:"message"`
	Head     string `json:"head"`
	Base     string `json:"base"`
	Digest   string `json:"digest"`
}
type Job struct {
	ArtifactDir string  `json:"artifact_dir,omitempty"` // shared host, permanent issue outputs
	PriorPR     PR      `json:"prior_pr"`               // read at claim, independent of the local candidate branch
	Claim       string  `json:"claim"`
	Project     Project `json:"project"`
	Issue       Issue   `json:"issue"`
	Branch      string  `json:"branch"`         // stable local submission branch
	Base        string  `json:"base"`           // SHA
	Head        string  `json:"head,omitempty"` // last saved SHA, may be empty
	Digest      string  `json:"digest"`
	Feedback    string  `json:"-"` // In-process rendering only. A Team reads the Issue before its first turn.
	Board       bool    `json:"board"`
}
type Event struct {
	Profile *Profile `json:"profile,omitempty"`
	Project string   `json:"project,omitempty"`
	Issue   string   `json:"issue,omitempty"`
	ID      string   `json:"id"`   // unique per job
	Time    string   `json:"time"` // RFC3339Nano
	Agent   string   `json:"agent"`
	Role    string   `json:"role"`
	Kind    string   `json:"kind"`
	To      string   `json:"to,omitempty"`
	Text    string   `json:"text"`
}
type Result struct {
	Status         string `json:"status"` // ready, needs_input, failed, no_changes
	Summary        string `json:"summary"`
	Head           string `json:"head,omitempty"`
	Review         Review `json:"review,omitempty"`
	Evidence       string `json:"evidence,omitempty"`
	Spec           string `json:"spec,omitempty"`
	FeedbackDigest string `json:"feedback_digest,omitempty"`
}

const (
	BoardDefaultLimit = 20
	BoardMaxLimit     = 100
)

// BoardFilter narrows a shared-board read. IDs, including the cursor, are opaque.
type BoardFilter struct {
	Project string `json:"project,omitempty"`
	Issue   string `json:"issue,omitempty"`
	Worker  string `json:"worker,omitempty"`
	Mine    bool   `json:"mine,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	Before  string `json:"before,omitempty"`
}

type BoardRequest struct {
	ID     string       `json:"id"`
	Agent  string       `json:"agent"`
	Role   string       `json:"role"`
	Op     string       `json:"op"` // read or post
	Text   string       `json:"text,omitempty"`
	Query  string       `json:"query,omitempty"`
	Filter *BoardFilter `json:"filter,omitempty"`
	Quotes []string     `json:"quotes,omitempty"`
}

type BoardQuote struct {
	ID            string `json:"id"`
	Project       string `json:"project"`
	Issue         string `json:"issue"`
	AuthorDisplay string `json:"author_display"`
	Role          string `json:"role"`
	Excerpt       string `json:"excerpt"`
}

type Post struct {
	Profile *Profile `json:"profile,omitempty"`
	BoardRequest
	Time    string `json:"time"`
	Project string `json:"project"`
	Issue   string `json:"issue"`
	// Read-only metadata. Keep the execution API's array response for existing clients.
	AuthorDisplay string       `json:"author_display,omitempty"`
	QuotePreviews []BoardQuote `json:"quote_previews,omitempty"`
	NextBefore    string       `json:"next_before,omitempty"` // last returned post only, if another page exists
}

// DisplayAuthor uses the identity captured at publication, even after a profile changes.
func (p Post) DisplayAuthor() string {
	if p.AuthorDisplay != "" {
		return p.AuthorDisplay
	}
	if p.Profile != nil && p.Profile.Name != "" {
		return p.Profile.Name
	}
	return p.Agent
}

// Host is always bound to exactly one project. The caller serializes writes.
type Host interface {
	Comments(ctx context.Context, issue string) ([]Comment, error)
	Comment(ctx context.Context, issue string, c Comment) error
	List(ctx context.Context) ([]Issue, error)
	Get(ctx context.Context, id string) (Issue, error)
	Create(ctx context.Context, title, body, requestID string) (Issue, error)
	Base(ctx context.Context) (string, error)
	Lookup(ctx context.Context, issueID, branch string) (PR, error) // empty PR if absent
	Publish(ctx context.Context, issue Issue, branch, head, base, summary string) (PR, error)
	RecordReview(ctx context.Context, pr PR, review Review) error
	Merge(ctx context.Context, pr PR) error // verify exact head/base and configured checks
	Close(ctx context.Context, id string) error
}

// Sink is already bound to the current claim. Calls must be safe concurrently.
type Sink interface {
	Base(context.Context) (string, error)
	Comments(context.Context) ([]Comment, error)
	Comment(context.Context, Comment) error
	Log(context.Context, Event) error
	Board(context.Context, BoardRequest) ([]Post, error)
}
type Models struct {
	ShellFallback  []string `json:"shell_fallback,omitempty"` // authorized wrapper executable paths without native commands
	Lead           []string `json:"lead"`
	Worker         []string `json:"worker"`
	Reviewer       []string `json:"reviewer"`
	MaxWorkers     int      `json:"max_workers"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}
type Item struct {
	QuestionID string `json:"question_id,omitempty"` // Active Lead's unanswered comment request ID.
	Project    string `json:"project"`
	Issue      Issue  `json:"issue"`
	Status     string `json:"status"` // available,starting,running,blocked,needs_input,approval,closed,paused
	Detail     string `json:"detail,omitempty"`
	PR         PR     `json:"pr"`

	// The configured destination for delivery notices. PR.Base is a commit.
	TargetBranch string `json:"-"`
}
type Action struct {
	ExpectedStatus string `json:"expected_status,omitempty"`
	RequestID      string `json:"request_id,omitempty"`
	Project        string `json:"project"`
	Issue          string `json:"issue"`
	Action         string `json:"action"` // reply,approve,pause,resume,cancel,partial
	Text           string `json:"text"`
	Head           string `json:"head,omitempty"`
}

// Desk is the server's authenticated intake and console facade.
type Desk interface {
	OnIssueMessage(func(Item, Comment))
	Item(context.Context, string, string) (Item, error)
	Discussion(ctx context.Context, project, issue string) (Item, []Comment, error)
	Comment(ctx context.Context, project, issue string, c Comment) error
	Projects() []string
	Items(context.Context, string) ([]Item, error)                         // empty name selects all projects
	Create(context.Context, string, string, string, string) (Issue, error) // project,title,body,request ID
	Act(context.Context, Action) error
	Logs(context.Context, string, string) ([]Event, error)
	Posts(context.Context, string) ([]Post, error) // query
}
