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
)

func TestMailboxLongWaitDoesNotBlockDispatchAndCanBeCanceled(t *testing.T) {
	dir := testMailbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting, stopped := make(chan struct{}), make(chan struct{})
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveMailbox(ctx, dir, "test-context", func(ctx context.Context, _ string, req Request) (Response, error) {
			if req.Op == "wait" {
				close(waiting)
				<-ctx.Done()
				close(stopped)
				return Response{}, ctx.Err()
			}
			return Response{Results: []Result{{Status: "starting"}}}, nil
		})
	}()
	waitCtx, cancelWait := context.WithCancel(ctx)
	defer cancelWait()
	clientDone := make(chan error, 1)
	go func() {
		_, err := postTo(waitCtx, dir, "test-context", Request{Op: "wait"})
		clientDone <- err
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("wait request was not received")
	}
	resp, err := postTo(ctx, dir, "test-context", Request{Op: "start"})
	if err != nil || len(resp.Results) != 1 || resp.Results[0].Status != "starting" {
		t.Fatalf("start request blocked behind wait: %+v %v", resp, err)
	}
	denied, err := postTo(ctx, dir, "wrong-context", Request{Op: "status"})
	if err != nil || denied.Error != errUnauthorized.Error() {
		t.Fatalf("wrong context was not rejected: %+v %v", denied, err)
	}
	cancelWait()
	if err := <-clientDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("wait client did not cancel: %v", err)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("server did not release the canceled waiter")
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
		serveErr <- serveMailbox(ctx, dir, "test-context", func(context.Context, string, Request) (Response, error) {
			calls.Add(1)
			return Response{}, nil
		})
	}()
	request, _, reply := fileNames(uuid.NewString())
	data, err := json.Marshal(requestEnvelope{Context: "test-context", Request: Request{Op: "start"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(root, request, data); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool {
		_, err := root.Lstat(reply)
		return err == nil
	})
	if err := writeAtomic(root, request, data); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool {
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
