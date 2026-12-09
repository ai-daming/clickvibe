package worker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
)

func TestMailboxSlowRequestDoesNotBlockDispatchAndCanBeCancelled(t *testing.T) {
	dir := testMailbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting, stopped := make(chan struct{}), make(chan struct{})
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailbox(ctx, dir, taskAuthorization{lead: "test-context"}, func(ctx context.Context, _ string, req Request) (Response, error) {
			if req.Op == "abort" {
				close(waiting)
				<-ctx.Done()
				close(stopped)
				return Response{}, ctx.Err()
			}
			return Response{Results: []runner.WorkerStatus{{State: "running"}}}, nil
		})
	}()
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	clientDone := make(chan error, 1)
	go func() {
		_, err := postTo(waitCtx, dir, "test-context", Request{Op: "abort"})
		clientDone <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("abort request was not received")
	}
	resp, err := postTo(ctx, dir, "test-context", Request{Op: "spawn"})
	if err != nil || len(resp.Results) != 1 || resp.Results[0].State != "running" {
		t.Fatalf("spawn request blocked behind abort: %+v %v", resp, err)
	}
	denied, err := postTo(ctx, dir, "wrong-context", Request{Op: "status"})
	if err != nil || denied.Error != errUnauthorized.Error() {
		t.Fatalf("wrong context was not rejected: %+v %v", denied, err)
	}
	cancelWait()
	if err := <-clientDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("abort client did not cancel: %v", err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("server did not release the cancelled request")
	}
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
}

func TestMailboxDuplicateRequestCannotDispatchAgain(t *testing.T) {
	dir := testMailbox(t)
	root, err := openMailbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailbox(ctx, dir, taskAuthorization{lead: "test-context"}, func(context.Context, string, Request) (Response, error) {
			calls.Add(1)
			return Response{}, nil
		})
	}()
	request, _, reply := fileNames(uuid.NewString())
	data, err := json.Marshal(requestEnvelope{Context: "test-context", Request: Request{Op: "spawn"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(root, request, data); err != nil {
		t.Fatal(err)
	}
	waitForMailbox(t, ctx, func() bool {
		_, err := root.Lstat(reply)
		return err == nil
	})
	if err := writeAtomic(root, request, data); err != nil {
		t.Fatal(err)
	}
	waitForMailbox(t, ctx, func() bool {
		_, err := root.Lstat(request)
		return errors.Is(err, os.ErrNotExist)
	})
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("duplicate file caused %d dispatches", n)
	}
}

func TestMailboxReadRequiresUnlinkedPrivateRegularEntryAndBounds(t *testing.T) {
	dir := testMailbox(t)
	root, err := openMailbox(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := writeAtomic(root, "data", []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegular(root, "data", 3); err == nil {
		t.Fatal("oversized file was read")
	}
	if err := root.Symlink("data", "alias"); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegular(root, "alias", 64); err == nil {
		t.Fatal("symlinked file was read")
	}
	if err := root.Link("data", "hard"); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegular(root, "hard", 64); err == nil {
		t.Fatal("hard-linked file was read")
	}
}

func testMailbox(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mailbox")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func waitFor(t *testing.T, ctx context.Context, fn func() bool) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !fn() {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForMailbox(t *testing.T, ctx context.Context, ready func() bool) {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
