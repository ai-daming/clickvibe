package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
