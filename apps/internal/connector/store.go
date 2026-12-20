package connector

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// confirmRecord keeps the outcome of one draft version confirmation so a
// repeat (double click, retry, restart) never creates a second issue.
type confirmRecord struct {
	IssueID string    `json:"issue_id"`
	URL     string    `json:"url,omitempty"`
	Title   string    `json:"title,omitempty"`
	Body    string    `json:"body,omitempty"`
	At      time.Time `json:"at"`
}

// conversation is the shared Web/Feishu intake dialogue for one proposer.
type conversation struct {
	ID          string                `json:"id"`
	Kind        string                `json:"kind"` // web, development or feishu
	User        string                `json:"user"` // web username/sid or feishu open_id
	Project     string                `json:"project"`
	Chat        string                `json:"chat,omitempty"` // feishu chat_id
	Root        string                `json:"root,omitempty"` // feishu topic root message id
	IssueID     string                `json:"issue_id,omitempty"`
	IssueURL    string                `json:"issue_url,omitempty"`
	Reused      bool                  `json:"reused"`
	Messages    []message             `json:"messages"`
	Drafts      []draft               `json:"drafts"`
	Confirms    map[int]confirmRecord `json:"confirms"`
	NextVersion int                   `json:"next_version"`
	// ProgressCardID is the Feishu message id of the single progress status
	// card in the original topic; empty means no card was ever sent, so the
	// first progress tick after a restart cannot duplicate it. The reserved
	// sentinel "-" is persisted before the first POST and replaced by the
	// echoed message id, so an unknown outcome never reposts either.
	ProgressCardID string `json:"progress_card_id,omitempty"`
	// Runtime-only progress attempt bookkeeping (never persisted): progLast
	// and progAt drive the identical-summary skip and the 30s same-stage
	// throttle; progFailed suppresses same-stage retries until the stage or
	// the NeedsAction flag changes.
	progLast   protocol.ProgressSummary `json:"-"`
	progAt     time.Time                `json:"-"`
	progFailed bool                     `json:"-"`
	// Confirmable is the one draft version a new user message has not yet
	// invalidated; 0 means no confirmable draft. busy is runtime-only.
	Confirmable int           `json:"confirmable"`
	busy        bool          `json:"-"`
	confirming  chan struct{} `json:"-"`
	Pending     *draft        `json:"pending,omitempty"`
	UpdatedAt   time.Time     `json:"updated_at"`
}

// state is the whole persisted intake state. One JSON file, atomic rename.
type state struct {
	Queue    []fsJob                  `json:"queued_feishu,omitempty"`
	Convs    map[string]*conversation `json:"convs"`
	Feishu   map[string]string        `json:"feishu"` // chat+"\x00"+user -> conv id
	Creates  map[string]createRecord  `json:"creates"`
	Events   map[string]eventRecord   `json:"events"`
	NextConv int64                    `json:"next_conv"`
}

type createRecord struct {
	IssueID string    `json:"issue_id"`
	URL     string    `json:"url,omitempty"`
	Title   string    `json:"title,omitempty"`
	Body    string    `json:"body,omitempty"`
	At      time.Time `json:"at"`
}

type eventRecord struct {
	At time.Time `json:"at"`
}

const (
	maxConvs          = 500
	maxMessagesPerCov = 200
	maxDraftsPerConv  = 20
	maxCreateRecords  = 2000
	maxEventRecords   = 5000
)

type store struct {
	mu   sync.Mutex
	path string // empty: memory only
	st   state
	now  func() time.Time
	// lastTemp throttles the interrupted-write reclamation to one round
	// per hour, so a long-running process still reclaims residue that was
	// younger than the window at startup.
	lastTemp time.Time
}

func storeTempNote(note string) {
	fmt.Fprintln(os.Stderr, "connector store:", note)
}

// sweepTemp runs one reclamation round over the data directory and
// reports the actual reclaimed count.
func (s *store) sweepTemp() int {
	n := tempwrite.Reclaim(filepath.Dir(s.path), s.now(), storeTempNote)
	if n > 0 {
		fmt.Fprintf(os.Stderr, "connector store: reclaimed %d\n", n)
	}
	return n
}

func newStore(dataDir string) (*store, error) {
	s := &store{now: time.Now, st: state{
		Convs:   map[string]*conversation{},
		Feishu:  map[string]string{},
		Creates: map[string]createRecord{},
		Events:  map[string]eventRecord{},
	}}
	if dataDir == "" {
		return s, nil
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, causef("store", nil, err)
	}
	s.path = filepath.Join(dataDir, "connector-state.json")
	// Residue from an interrupted write of a previous process predates
	// this one, so it cannot belong to a live writer here.
	s.lastTemp = s.now()
	s.sweepTemp()
	raw, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(raw, &s.st); err != nil {
			return nil, failf("store", "状态文件损坏: %v", err)
		}
		if s.st.Convs == nil {
			s.st.Convs = map[string]*conversation{}
		}
		if s.st.Feishu == nil {
			s.st.Feishu = map[string]string{}
		}
		if s.st.Creates == nil {
			s.st.Creates = map[string]createRecord{}
		}
		if s.st.Events == nil {
			s.st.Events = map[string]eventRecord{}
		}
	} else if !os.IsNotExist(err) {
		return nil, causef("store", nil, err)
	}
	return s, nil
}

// save persists the state atomically; callers hold the lock.
func (s *store) save() error {
	if s.path == "" {
		return nil
	}
	if d := s.now().Sub(s.lastTemp); d >= time.Hour {
		s.lastTemp = s.now()
		s.sweepTemp()
	}
	raw, err := json.Marshal(&s.st)
	if err != nil {
		return causef("store", nil, err)
	}
	// The same marked atomic-save mechanism as the server: a crash leaves
	// a reclaimable .tmpwrite-* directory, never a same-named legacy file.
	err = tempwrite.Save(s.path, filepath.Dir(s.path), 0o600, func(w io.Writer) error {
		_, werr := w.Write(raw)
		return werr
	})
	if err != nil {
		return causef("store", nil, err)
	}
	return nil
}

// newConversation allocates the next opaque conversation id.
func (s *store) newConversation(kind, user, project, chat string) *conversation {
	s.st.NextConv++
	id := "c" + strconv.FormatInt(s.st.NextConv, 10)
	conv := &conversation{
		ID:          id,
		Kind:        kind,
		User:        user,
		Project:     project,
		Chat:        chat,
		Confirms:    map[int]confirmRecord{},
		NextVersion: 1,
		UpdatedAt:   s.now(),
	}
	s.st.Convs[id] = conv
	if chat != "" {
		s.st.Feishu[chat+"\x00"+user] = id
	}
	return conv
}

// Only unbound history competes for the discussion cache. Binding records
// outlive the cache. Counting them would evict every new discussion as
// soon as the number of completed handoffs reached maxConvs.
func (s *store) evict() {
	eligible := func(c *conversation) bool { return !c.busy && c.IssueID == "" && c.Pending == nil }
	count := 0
	for _, c := range s.st.Convs {
		if eligible(c) {
			count++
		}
	}
	for ; count > maxConvs; count-- {
		oldest := ""
		var oldestAt time.Time
		for id, c := range s.st.Convs {
			if !eligible(c) {
				continue
			}
			if oldest == "" || c.UpdatedAt.Before(oldestAt) {
				oldest, oldestAt = id, c.UpdatedAt
			}
		}
		if oldest == "" {
			break
		}
		s.dropConv(oldest)
	}
	for key, id := range s.st.Feishu {
		if _, ok := s.st.Convs[id]; !ok {
			delete(s.st.Feishu, key)
		}
	}
	for len(s.st.Creates) > maxCreateRecords {
		s.dropOldestCreate()
	}
	for len(s.st.Events) > maxEventRecords {
		s.dropOldestEvent()
	}
}

func (s *store) dropConv(id string) {
	c := s.st.Convs[id]
	delete(s.st.Convs, id)
	if c != nil && c.Chat != "" {
		// Only clear the Feishu index when it points at the conv being
		// dropped; it may already point at a newer conversation.
		key := c.Chat + "\x00" + c.User
		if s.st.Feishu[key] == id {
			delete(s.st.Feishu, key)
		}
	}
}

func (s *store) dropOldestCreate() {
	oldestKey, oldestAt := "", time.Time{}
	for k, v := range s.st.Creates {
		if oldestKey == "" || v.At.Before(oldestAt) {
			oldestKey, oldestAt = k, v.At
		}
	}
	if oldestKey != "" {
		delete(s.st.Creates, oldestKey)
	}
}

func (s *store) dropOldestEvent() {
	oldestKey, oldestAt := "", time.Time{}
	for k, v := range s.st.Events {
		if oldestKey == "" || v.At.Before(oldestAt) {
			oldestKey, oldestAt = k, v.At
		}
	}
	if oldestKey != "" {
		delete(s.st.Events, oldestKey)
	}
}
