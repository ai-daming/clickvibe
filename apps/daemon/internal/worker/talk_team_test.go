package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/google/uuid"
)

func TestTalkTeamCLIParsesAndRejectsExtraPayload(t *testing.T) {
	file := filepath.Join(t.TempDir(), "message.md")
	if err := os.WriteFile(file, []byte("coordinate the handoff"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want Request
	}{
		{[]string{"talk", "w-123", "--message", "coordinate"},
			Request{Op: talkOp, WorkerID: "w-123", Prompt: "coordinate"}},
		{[]string{"talk", "w-123", "--message-file", file},
			Request{Op: talkOp, WorkerID: "w-123", Prompt: "coordinate the handoff"}},
		{[]string{"talk", "--message", "coordinate", "w-123"},
			Request{Op: talkOp, WorkerID: "w-123", Prompt: "coordinate"}},
		{[]string{"talk", "lead", "--message", "你好美"},
			Request{Op: talkOp, WorkerID: "lead", Prompt: "你好美"}},
		{[]string{"talk", "board-daemon", "--message", "hi"},
			Request{Op: talkOp, WorkerID: "board-daemon", Prompt: "hi"}},
		{[]string{"talk", "--message", "hi", "board-daemon"},
			Request{Op: talkOp, WorkerID: "board-daemon", Prompt: "hi"}},
		{[]string{"team"}, Request{Op: teamOp}},
	} {
		req, err := cliRequest(tc.args[0], tc.args[1:])
		if err != nil || !reflect.DeepEqual(req, tc.want) {
			t.Errorf("%v: got %+v, %v, want %+v", tc.args, req, err, tc.want)
		}
	}
	for _, args := range [][]string{
		{"talk", "w-123"},
		{"talk", "--message", "coordinate"},
		{"talk", "w-123", "--message", "one", "--message-file", file},
		{"talk", "w-123", "--message", " ", "--message-file", ""},
		{"talk", "w-123", "--interrupt", "--message", "coordinate"},
		{"talk", "w-123", "--message", "coordinate", "unexpected"},
		{"talk", "board-daemon", "--message", "hi", "unexpected"},
		{"talk", "   ", "--message", "hi"},
		{"talk", "w-", "--message", "hi"},
		{"talk", "w-123", "--message", "coordinate", "--turn", "4"},
		{"team", "unexpected"},
		{"team", "--message", "coordinate"},
	} {
		if _, err := cliRequest(args[0], args[1:]); err == nil {
			t.Errorf("%v accepted", args)
		}
	}

	for _, tc := range []struct {
		name string
		data string
		want Request
	}{
		{"talk", `{"op":"talk","request_id":"` + uuid.NewString() + `","worker_id":"w-123","prompt":"coordinate"}`,
			Request{Op: talkOp, WorkerID: "w-123", Prompt: "coordinate"}},
		{"team", `{"op":"team"}`, Request{Op: teamOp}},
	} {
		var req Request
		if err := json.Unmarshal([]byte(tc.data), &req); err != nil || req.Op != tc.want.Op ||
			req.WorkerID != tc.want.WorkerID || req.Prompt != tc.want.Prompt {
			t.Errorf("%s request: got %+v, %v", tc.name, req, err)
		}
	}
	for _, selector := range []string{
		`{"op":"talk","worker_id":"w-123","prompt":"coordinate","turn_id":1}`,
		`{"op":"talk","worker_id":"w-123","prompt":"coordinate","interrupt":true}`,
		`{"op":"talk","worker_id":"w-123","prompt":"coordinate","task_id":"other"}`,
		`{"op":"talk","worker_id":"w-123","prompt":"coordinate","other":true}`,
		`{"op":"team","worker_id":"w-123"}`,
		`{"op":"team","prompt":"coordinate"}`,
		`{"op":"team","other":true}`,
	} {
		var req Request
		if err := json.Unmarshal([]byte(selector), &req); err == nil {
			t.Errorf("accepted unbound payload field: %s", selector)
		}
	}
}

func TestTaskAuthorizationBoundsWorkerIdentityToRecordTalkAndTeam(t *testing.T) {
	auth := taskAuthorization{lead: "lead-token", signingKey: "signing-key"}
	workerID := "w-" + uuid.NewString()
	credential := auth.workerCredential(workerID)

	for _, op := range []string{recordOp, talkOp, teamOp} {
		req := Request{Op: op, RequestID: uuid.NewString(), WorkerID: "w-" + uuid.NewString(), Prompt: "freeform text"}
		env := requestEnvelope{Context: recordContext(credential, req), Request: req}
		ctx, ok := auth.authenticate(context.Background(), env, req.RequestID)
		if !ok || ctx.Value(workerIdentityKey{}) != workerID {
			t.Fatalf("%s rejected its own Worker credential: %+v", op, env)
		}

		changed := req
		changed.Prompt += " changed"
		env.Request = changed
		if _, ok := auth.authenticate(context.Background(), env, changed.RequestID); ok {
			t.Fatalf("%s accepted a payload changed after signing", op)
		}
		if _, ok := auth.authenticate(context.Background(), requestEnvelope{Context: env.Context, Request: req}, uuid.NewString()); ok {
			t.Fatalf("%s accepted a different request ID", op)
		}

		_, key, _ := strings.Cut(credential, ".")
		forged := requestEnvelope{Context: recordContext("w-"+uuid.NewString()+"."+key, req), Request: req}
		if _, ok := auth.authenticate(context.Background(), forged, req.RequestID); ok {
			t.Fatalf("%s accepted another Worker identity with a copied signature key", op)
		}

		if _, ok := auth.authenticate(context.Background(), requestEnvelope{Context: auth.lead, Request: req}, req.RequestID); ok != (op != recordOp) {
			t.Fatalf("%s Lead token acceptance = %v", op, ok)
		}
	}

	for _, op := range []string{"send", "spawn", "abort", "close", "list", "status", "logs", replyRecapOp, ciDiagnoseOp} {
		req := Request{Op: op, RequestID: uuid.NewString(), WorkerID: "w-" + uuid.NewString()}
		if got := recordContext(credential, req); got != "" {
			t.Errorf("%s forwarded a Worker credential: %q", op, got)
		}
		if _, ok := auth.authenticate(context.Background(), requestEnvelope{Context: credential, Request: req}, req.RequestID); ok {
			t.Errorf("%s accepted a Worker credential", op)
		}
		if _, ok := auth.authenticate(context.Background(), requestEnvelope{Context: auth.lead, Request: req}, req.RequestID); !ok {
			t.Errorf("%s rejected the Lead token", op)
		}
	}

	record := Request{Op: recordOp, RequestID: uuid.NewString(), Prompt: "evidence"}
	if _, ok := auth.authenticate(context.Background(), requestEnvelope{Context: auth.lead, Request: record}, record.RequestID); ok {
		t.Fatal("record accepted the Lead token")
	}
	if got := recordContext(auth.lead, record); got != "" {
		t.Fatalf("record forwarded the Lead token: %q", got)
	}
	for _, op := range []string{talkOp, teamOp} {
		req := Request{Op: op, RequestID: uuid.NewString(), WorkerID: auth.lead, Prompt: "evidence"}
		if got := recordContext(auth.lead, req); got != auth.lead {
			t.Errorf("%s did not forward the Lead token: %q", op, got)
		}
		if _, ok := auth.authenticate(context.Background(), requestEnvelope{Context: auth.lead, Request: req}, req.RequestID); !ok {
			t.Errorf("%s rejected the Lead token", op)
		}
	}
}

func TestResolveTalkRecipientByUniqueLabel(t *testing.T) {
	req := &Request{Op: talkOp, RequestID: "original-id", WorkerID: "board-daemon", Prompt: "hi"}
	calls := 0
	lookup := func(ctx context.Context, r Request) (Response, error) {
		calls++
		if r.Op != teamOp || r.RequestID == "" || r.RequestID == req.RequestID ||
			r.WorkerID != "" || r.Prompt != "" {
			t.Errorf("lookup request forwarded payload or reused ID: %+v", r)
		}
		return Response{Team: &runner.TeamSnapshot{Workers: []runner.TeamMember{
			{ActorID: "w-one", Label: "board-daemon", State: "idle"},
			{ActorID: "w-two", Label: "other", State: "idle"},
		}}}, nil
	}
	if err := resolveTalkRecipient(context.Background(), req, lookup); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("lookup calls = %d, want 1", calls)
	}
	if req.WorkerID != "w-one" || req.RequestID != "original-id" || req.Prompt != "hi" {
		t.Fatalf("resolved request = %+v", req)
	}
}

func TestResolveTalkRecipientRefusesAmbiguousOrFailedLookup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		label   string
		resp    Response
		readErr error
	}{
		{"missing", "absent", Response{Team: &runner.TeamSnapshot{Workers: []runner.TeamMember{
			{ActorID: "w-one", Label: "other", State: "idle"},
		}}}, nil},
		{"duplicate", "board-daemon", Response{Team: &runner.TeamSnapshot{Workers: []runner.TeamMember{
			{ActorID: "w-one", Label: "board-daemon", State: "idle"},
			{ActorID: "w-two", Label: "board-daemon", State: "idle"},
		}}}, nil},
		{"nil team", "board-daemon", Response{}, nil},
		{"server error", "board-daemon", Response{Error: "team unavailable"}, nil},
		{"read error", "board-daemon", Response{}, errors.New("lookup failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &Request{Op: talkOp, RequestID: "original-id", WorkerID: tc.label, Prompt: "hi"}
			err := resolveTalkRecipient(context.Background(), req, func(context.Context, Request) (Response, error) {
				return tc.resp, tc.readErr
			})
			if err == nil {
				t.Fatal("accepted unresolved talk recipient")
			}
			if !strings.Contains(err.Error(), "cv-worker team") {
				t.Errorf("error lacks team usage hint: %v", err)
			}
			if req.WorkerID != tc.label || req.RequestID != "original-id" || req.Prompt != "hi" {
				t.Fatalf("request mutated on failure: %+v", req)
			}
		})
	}
}

func TestTalkDirectRecipientsBypassLabelResolution(t *testing.T) {
	for _, id := range []string{"lead", "w-123", "w-" + uuid.NewString()} {
		if isTalkLabel(id) {
			t.Errorf("%q treated as a label", id)
		}
	}
	if !isTalkLabel("board-daemon") {
		t.Error("board-daemon not treated as a label")
	}
}

func TestTalkLabelFailureDiagnostic(t *testing.T) {
	const token = "fixture-private-context"
	t.Setenv(envToken, token)
	cause := "team unreachable " + token + "\n" + strings.Repeat("detail ", 120)
	for _, server := range []bool{false, true} {
		req := Request{Op: talkOp, WorkerID: "board-daemon"}
		err := resolveTalkRecipient(t.Context(), &req, func(context.Context, Request) (Response, error) {
			if server {
				return Response{Error: cause}, nil
			}
			return Response{}, errors.New(cause)
		})
		if err == nil || !strings.Contains(err.Error(), "team unreachable") || !strings.Contains(err.Error(), "cv-worker team") ||
			strings.Contains(err.Error(), token) || strings.ContainsAny(err.Error(), "\r\n") || len([]rune(err.Error())) > 243 {
			t.Fatal("expected a bounded, redacted talk lookup failure with cause and team guidance")
		}
	}
}
