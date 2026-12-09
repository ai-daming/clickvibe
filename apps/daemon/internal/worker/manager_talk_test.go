package worker

import (
	"context"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/google/uuid"
)

// managerTalkFixture embeds workerControl so it satisfies the full control
// interface used by Manager.dispatch while only recording the methods
// exercised by the tests below.
type managerTalkFixture struct {
	workerControl

	from      string
	to        string
	id        string
	prompt    string
	requester string

	teamCalled bool
}

// Talk records the arguments it receives and returns a deterministic receipt.
func (f *managerTalkFixture) Talk(_ context.Context, from, to, id, prompt string) (runner.TalkReceipt, error) {
	f.from = from
	f.to = to
	f.id = id
	f.prompt = prompt
	return runner.TalkReceipt{MessageID: 1, Delivery: "queued"}, nil
}

// Team records the authenticated requester and returns a zero snapshot.
func (f *managerTalkFixture) Team(_ context.Context, requester string) (runner.TeamSnapshot, error) {
	f.requester = requester
	f.teamCalled = true
	return runner.TeamSnapshot{}, nil
}

func TestManagerDispatchTalk(t *testing.T) {
	requestID := uuid.New().String()
	const (
		leadWorkerID  = "w-peer-sender"
		otherWorkerID = "w-other-worker"
		promptText    = "你好美"
	)

	cases := []struct {
		name   string
		lead   bool
		wantTo string
	}{
		{
			name:   "lead sender",
			lead:   true,
			wantTo: otherWorkerID,
		},
		{
			name:   "peer sender",
			lead:   false,
			wantTo: otherWorkerID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ctx context.Context
			var wantFrom string
			if tc.lead {
				// Lead has no worker identity in context.
				ctx = context.Background()
				wantFrom = ""
			} else {
				ctx = context.WithValue(context.Background(), workerIdentityKey{}, leadWorkerID)
				wantFrom = leadWorkerID
			}
			fixture := &managerTalkFixture{}
			m := &Manager{}

			req := Request{
				Op:        talkOp,
				WorkerID:  otherWorkerID,
				Prompt:    promptText,
				RequestID: requestID,
			}

			result, err := m.dispatch(ctx, "task", requestID, "unused", fixture, req)
			if err != nil {
				t.Fatalf("dispatch(%s) error = %v", talkOp, err)
			}

			talk := result.Talk
			if talk == nil {
				t.Fatalf("dispatch(%s) returned nil Talk", talkOp)
			}
			if talk.MessageID != 1 {
				t.Errorf("Talk.ID = %d, want 1", talk.MessageID)
			}

			if fixture.from != wantFrom {
				t.Errorf("recorded sender = %q, want %q", fixture.from, wantFrom)
			}
			if fixture.to != tc.wantTo {
				t.Errorf("recorded recipient = %q, want %q", fixture.to, tc.wantTo)
			}
			if fixture.id != requestID {
				t.Errorf("recorded uuid = %q, want %q", fixture.id, requestID)
			}
			if fixture.prompt != promptText {
				t.Errorf("recorded text = %q, want %q", fixture.prompt, promptText)
			}

			if _, err := uuid.Parse(fixture.id); err != nil {
				t.Errorf("recorded uuid %q is not a valid UUID: %v", fixture.id, err)
			}
		})
	}
}

func TestManagerDispatchTeam(t *testing.T) {
	const workerID = "auth-worker"

	cases := []struct {
		name          string
		lead          bool
		wantRequester string
	}{
		{
			name:          "lead requester is empty",
			lead:          true,
			wantRequester: "",
		},
		{
			name:          "peer requester is authenticated worker id",
			lead:          false,
			wantRequester: workerID,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ctx context.Context
			if tc.lead {
				ctx = context.Background()
			} else {
				ctx = context.WithValue(context.Background(), workerIdentityKey{}, workerID)
			}

			fixture := &managerTalkFixture{}
			m := &Manager{}

			result, err := m.dispatch(ctx, "task", uuid.New().String(), "unused", fixture, Request{Op: teamOp})
			if err != nil {
				t.Fatalf("dispatch(%s) error = %v", teamOp, err)
			}
			if !fixture.teamCalled {
				t.Fatalf("dispatch(%s) did not call Team", teamOp)
			}
			if result.Team == nil {
				t.Fatalf("dispatch(%s) returned nil Team", teamOp)
			}
			if fixture.requester != tc.wantRequester {
				t.Errorf("recorded requester = %q, want %q", fixture.requester, tc.wantRequester)
			}
		})
	}
}
