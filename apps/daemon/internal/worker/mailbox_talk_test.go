package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Two Workers can independently choose the same client request UUID. Their
// talk/team mailbox files must be scoped by actor, while authentication and
// manager dispatch keep the original request ID.
func TestWorkerTalkMailboxScopesFilenamesAndPreservesRequestID(t *testing.T) {
	dir := testMailbox(t)
	auth := taskAuthorization{signingKey: "signing-key"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	requestID := uuid.NewString()
	req := Request{Op: talkOp, RequestID: requestID, Prompt: "same payload"}
	workers := []string{"w-" + uuid.NewString(), "w-" + uuid.NewString()}
	if first, second := workerScopedRequestID(workers[0], requestID), workerScopedRequestID(workers[1], requestID); first == second {
		t.Fatalf("same request ID produced one Worker-scoped filename: %s", first)
	}
	firstReq, _, _ := fileNames(workerScopedRequestID(workers[0], requestID))
	secondReq, _, _ := fileNames(workerScopedRequestID(workers[1], requestID))
	if firstReq == secondReq {
		t.Fatalf("two Workers reused request filename %s", firstReq)
	}

	type dispatch struct {
		actorID   string
		requestID string
	}
	dispatches := make(chan dispatch, len(workers))
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailboxDurable(ctx, dir, auth, func(ctx context.Context, id string, _ Request) (Response, error) {
			actorID, _ := ctx.Value(workerIdentityKey{}).(string)
			dispatches <- dispatch{actorID: actorID, requestID: id}
			return Response{}, nil
		})
	}()

	for _, actorID := range workers {
		resp, err := postTo(ctx, dir, auth.workerCredential(actorID), req)
		if err != nil || resp.Error != "" {
			t.Fatalf("%s talk request: %+v %v", actorID, resp, err)
		}
	}

	seen := make(map[string]string, len(workers))
	for range workers {
		got := <-dispatches
		seen[got.actorID] = got.requestID
	}
	for _, actorID := range workers {
		if got := seen[actorID]; got != requestID {
			t.Fatalf("%s dispatched as %q, want original request ID %q", actorID, got, requestID)
		}
	}

	cancel()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
}

func TestMailboxClaimAuthenticationRejectsMismatchedFilenames(t *testing.T) {
	auth := taskAuthorization{lead: "lead-token", signingKey: "signing-key"}
	requestID := uuid.NewString()
	actorID := "w-" + uuid.NewString()
	otherID := "w-" + uuid.NewString()
	req := Request{Op: teamOp, RequestID: requestID}
	env := requestEnvelope{Context: recordContext(auth.workerCredential(actorID), req), Request: req}

	ctx, dispatchID, ok := authenticateMailboxClaim(context.Background(), env, workerScopedRequestID(actorID, requestID), auth)
	if !ok || dispatchID != requestID {
		t.Fatalf("authenticated Worker claim: dispatch %q, ok=%v", dispatchID, ok)
	}
	if got := ctx.Value(workerIdentityKey{}); got != actorID {
		t.Fatalf("authenticated identity = %v, want %s", got, actorID)
	}
	for _, fileID := range []string{requestID, workerScopedRequestID(otherID, requestID)} {
		if _, _, ok := authenticateMailboxClaim(context.Background(), env, fileID, auth); ok {
			t.Fatalf("accepted Worker claim under mismatched filename %s", fileID)
		}
	}
}

func TestMailboxClaimAuthenticationKeepsLegacyFilenames(t *testing.T) {
	auth := taskAuthorization{lead: "lead-token"}
	filenameID := uuid.NewString()
	explicit := requestEnvelope{Context: "lead-token", Request: Request{Op: "status", RequestID: filenameID}}

	_, dispatchID, ok := authenticateMailboxClaim(context.Background(), explicit, filenameID, auth)
	if !ok || dispatchID != filenameID {
		t.Fatalf("legacy explicit request ID: dispatch %q, ok=%v", dispatchID, ok)
	}
	if _, _, ok := authenticateMailboxClaim(context.Background(), explicit, uuid.NewString(), auth); ok {
		t.Fatal("accepted a filename that disagrees with the explicit request ID")
	}

	legacy := requestEnvelope{Context: "lead-token", Request: Request{Op: "status"}}
	_, dispatchID, ok = authenticateMailboxClaim(context.Background(), legacy, filenameID, auth)
	if !ok || dispatchID != filenameID {
		t.Fatalf("legacy filename-derived request ID: dispatch %q, ok=%v", dispatchID, ok)
	}
}
