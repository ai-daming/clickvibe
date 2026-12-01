package worker

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

const (
	mailboxPoll      = 25 * time.Millisecond
	mailboxHeartbeat = 2 * time.Second
	mailboxStale     = 15 * time.Second
	requestFileMax   = 32 << 20 // A 4 MiB decoded prompt can expand when JSON-escaped.
	heartbeatName    = "heartbeat"
)

type requestEnvelope struct {
	Context string  `json:"context"`
	Request Request `json:"request"`
}

func openMailbox(dir string) (*os.Root, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return nil, errors.New("worker endpoint must be a canonical absolute directory")
	}
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if canonical != dir {
		return nil, errors.New("worker endpoint cannot be a symlink")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || !opened.IsDir() || opened.Mode().Perm() != 0o700 {
		_ = root.Close()
		return nil, errors.New("worker endpoint must be a private 0700 directory")
	}
	return root, nil
}

func post(ctx context.Context, req Request) (Response, error) {
	return postTo(ctx, os.Getenv(envEndpoint), os.Getenv(envToken), req)
}

func postTo(ctx context.Context, dir, token string, req Request) (Response, error) {
	if token == "" {
		return Response{}, fmt.Errorf("worker: %s is not set", envToken)
	}
	root, err := openMailbox(dir)
	if err != nil {
		return Response{}, fmt.Errorf("open worker endpoint: %w", err)
	}
	defer root.Close()
	ID := uuid.NewString()
	request, claim, reply := fileNames(ID)
	data, err := json.Marshal(requestEnvelope{Context: token, Request: req})
	if err != nil {
		return Response{}, err
	}
	if len(data) > requestFileMax {
		return Response{}, errors.New("worker request exceeds 32 MiB")
	}
	if err := writeAtomic(root, request, data); err != nil {
		return Response{}, err
	}
	defer func() {
		_ = root.Remove(request)
		_ = root.Remove(claim)
		_ = root.Remove(reply)
	}()

	ticker := time.NewTicker(mailboxPoll)
	defer ticker.Stop()
	health := time.NewTicker(time.Second)
	defer health.Stop()
	lastChange := time.Now()
	var lastBeat time.Time
	for {
		data, err := readRegular(root, reply, maxResponseBytes)
		if err == nil {
			var response Response
			err = json.Unmarshal(data, &response)
			return response, err
		}
		if !errors.Is(err, os.ErrNotExist) {
			return Response{}, err
		}
		select {
		case <-ctx.Done():
			return Response{}, ctx.Err()
		case <-ticker.C:
		case <-health.C:
			if _, err := os.Lstat(dir); err != nil {
				return Response{}, errors.New("worker endpoint closed by Lead or daemon")
			}
			if info, err := root.Lstat(heartbeatName); err == nil && !info.ModTime().Equal(lastBeat) {
				lastChange, lastBeat = time.Now(), info.ModTime()
			}
			if time.Since(lastChange) >= mailboxStale {
				return Response{}, errors.New("worker endpoint stopped responding")
			}
		}
	}
}

func fileNames(id string) (request, claim, reply string) {
	return "req-" + id + ".json", "claimed-" + id + ".json", "res-" + id + ".json"
}

func requestID(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, "req-")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, ".json")
	if !ok {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	return id, err == nil && parsed.String() == id
}

// A single lease scanner owns claims. Completed IDs stay seen until the Lead
// exits, so recreating a request file cannot run that command a second time.
func serveMailbox(ctx context.Context, dir, token string, dispatch func(context.Context, string, Request) (Response, error)) error {
	root, err := openMailbox(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	ctx, shutdown := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { shutdown(); wg.Wait() }()
	if err := writeAtomic(root, heartbeatName, nil); err != nil {
		return err
	}
	ticker := time.NewTicker(mailboxPoll)
	defer ticker.Stop()
	heartbeat := time.NewTicker(mailboxHeartbeat)
	defer heartbeat.Stop()
	seen := make(map[string]struct{})
	active := make(map[string]context.CancelFunc)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeat.C:
			if err := writeAtomic(root, heartbeatName, nil); err != nil {
				return err
			}
		case <-ticker.C:
			for claim, cancel := range active {
				// Removing the claim cancels a wait without cancelling any
				// worker that the Lead already dispatched.
				if _, err := root.Lstat(claim); errors.Is(err, os.ErrNotExist) {
					cancel()
					delete(active, claim)
				}
			}
			entries, err := fs.ReadDir(root.FS(), ".")
			if err != nil {
				return err
			}
			for _, entry := range entries {
				id, ok := requestID(entry.Name())
				if !ok || ctx.Err() != nil {
					continue
				}
				request, claim, reply := fileNames(id)
				if _, ok := seen[id]; ok {
					_ = root.Remove(request)
					continue
				}
				if err := root.Rename(request, claim); err != nil {
					continue
				}
				seen[id] = struct{}{}
				requestCtx, cancel := context.WithCancel(ctx)
				active[claim] = cancel
				wg.Go(func() {
					defer cancel()
					defer root.Remove(claim)
					handleClaim(requestCtx, root, claim, reply, token, dispatch)
				})
			}
		}
	}
}

func handleClaim(ctx context.Context, root *os.Root, claim, reply, token string, dispatch func(context.Context, string, Request) (Response, error)) {
	data, err := readRegular(root, claim, requestFileMax)
	var env requestEnvelope
	if err == nil {
		err = json.Unmarshal(data, &env)
	}
	if err == nil && subtle.ConstantTimeCompare([]byte(env.Context), []byte(token)) != 1 {
		err = errUnauthorized
	}
	var response Response
	if err == nil && ctx.Err() == nil {
		response, err = dispatch(ctx, token, env.Request)
	}
	if err != nil {
		response = Response{Error: err.Error()}
	}
	if _, err := root.Lstat(claim); err != nil || ctx.Err() != nil {
		return
	}
	data, err = json.Marshal(response)
	if err != nil || len(data) > maxResponseBytes {
		data = []byte(`{"error":"worker response exceeds the transport limit; request fewer log entries"}`)
	}
	_ = writeAtomic(root, reply, data)
}

func writeAtomic(root *os.Root, name string, data []byte) error {
	tmp := ".tmp-" + uuid.NewString()
	file, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	n, writeErr := file.Write(data)
	if n != len(data) && writeErr == nil {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

func readRegular(root *os.Root, name string, limit int64) ([]byte, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, errors.New("worker mailbox entry is not a private regular file")
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	stat, _ := info.Sys().(*syscall.Stat_t)
	if !os.SameFile(before, info) || !info.Mode().IsRegular() || stat == nil || stat.Nlink != 1 {
		return nil, errors.New("worker mailbox entry is not a private regular file")
	}
	if info.Size() > limit {
		return nil, errors.New("worker mailbox entry exceeds the byte limit")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("worker mailbox entry exceeds the byte limit")
	}
	return data, err
}
