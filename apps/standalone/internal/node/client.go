// Package node handles the execution protocol and process lifetime.
// No package in this dependency tree needs the project store or SQLite.
package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

var ErrRevoked = errors.New("server revoked execution claim")

type Client struct {
	server, token, key, dir string
	http                    *http.Client
	logs                    sync.Mutex
}

func NewClient(url, token, claim, dir string) *Client {
	return &Client{server: strings.TrimSuffix(url, "/"), token: token, key: claim, dir: dir, http: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}
func (c *Client) post(ctx context.Context, op string, in, out any) error {
	data, e := json.Marshal(in)
	if e != nil {
		return e
	}
	timeout := 30 * time.Second
	if op == "result" {
		timeout = 31 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/api/v1/exec/"+op, bytes.NewReader(data))
	if e != nil {
		return e
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-ClickVibe-Claim", c.key)
	resp, e := c.http.Do(req)
	if e != nil {
		return fmt.Errorf("%s: %w", op, e)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 409 {
		return ErrRevoked
	}
	if resp.StatusCode == 204 && op == "claim" {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		msg := cleanFailure(string(b), c.token)
		return fmt.Errorf("%s HTTP %d: %s", op, resp.StatusCode, msg)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
	}
	_, e = io.Copy(io.Discard, resp.Body)
	return e
}
func (c *Client) claim(ctx context.Context) (job p.Job, err error) {
	err = c.post(ctx, "claim", nil, &job)
	return
}
func (c *Client) tick(ctx context.Context) error { return c.post(ctx, "tick", nil, nil) }
func (c *Client) Base(ctx context.Context) (string, error) {
	var tip string
	err := c.post(ctx, "base", nil, &tip)
	return tip, err
}
func (c *Client) Feedback(ctx context.Context) (string, error) {
	var fb string
	err := c.post(ctx, "feedback", nil, &fb)
	return fb, err
}
func (c *Client) Comments(ctx context.Context) (out []p.Comment, err error) {
	err = c.post(ctx, "comments", nil, &out)
	return
}
func (c *Client) Comment(ctx context.Context, cm p.Comment) error {
	return c.post(ctx, "comment", cm, nil)
}
func (c *Client) Board(ctx context.Context, r p.BoardRequest) (out []p.Post, e error) {
	e = c.post(ctx, "board", r, &out)
	return
}
func store(path string, v any) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".new-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	e = json.NewEncoder(f).Encode(v)
	if e == nil {
		e = f.Sync()
	}
	if err := f.Close(); e == nil {
		e = err
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}
func load(path string, v any) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}
func (c *Client) Log(ctx context.Context, event p.Event) error {
	c.logs.Lock()
	defer c.logs.Unlock()
	if event.Time == "" {
		event.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if event.ID == "" {
		return errors.New("missing log event ID")
	}
	path := filepath.Join(c.dir, fmt.Sprintf("pending-%020d.json", time.Now().UnixNano()))
	if err := store(path, event); err != nil {
		return err
	}
	if err := c.sendLogs(ctx); err != nil {
		if errors.Is(err, ErrRevoked) {
			return err
		}
		log.Printf("log archive pending: %v", err)
	}
	return nil
}
func (c *Client) flush(ctx context.Context) error {
	c.logs.Lock()
	defer c.logs.Unlock()
	return c.sendLogs(ctx)
}
func (c *Client) sendLogs(ctx context.Context) error {
	files, e := os.ReadDir(c.dir)
	if e != nil {
		return e
	}
	for _, f := range files {
		if !strings.HasPrefix(f.Name(), "pending-") {
			continue
		}
		path := filepath.Join(c.dir, f.Name())
		var event p.Event
		if err := load(path, &event); err != nil {
			return err
		}
		if err := c.post(ctx, "event", event, nil); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}
