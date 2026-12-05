package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/bridge"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	inboxConcurrency      = 8
	inboxSlashConcurrency = 1
)

type inboxID struct {
	bot   string
	event string
}

type inboxItem struct {
	id        inboxID
	msg       feishu.Message
	decodeErr error
	keys      [4]string
	slash     bool
	reserved  bool
}

// inboxTopics groups aliases before selecting any work. A later row carrying
// both keys can connect two earlier rows that each carry just one.
type inboxTopics map[string]string

func (t inboxTopics) find(key string) string {
	for t[key] != "" {
		parent := t[key]
		if grandparent := t[parent]; grandparent != "" {
			t[key] = grandparent
		}
		key = parent
	}
	return key
}

func (t inboxTopics) add(row inboxItem) {
	for _, key := range row.keys[1:] {
		if key != "" {
			root, alias := t.find(row.keys[0]), t.find(key)
			if root != alias {
				t[alias] = root
			}
		}
	}
}

// forgetIdle keeps equivalences learned from an acknowledged bridge row for
// as long as that topic still has pending or active work.
func (t inboxTopics) forgetIdle(live map[string]bool) {
	for key := range t {
		t[key] = t.find(key)
	}
	for key, root := range t {
		if !live[root] {
			delete(t, key)
		}
	}
}

func (a *App) readInbox(ctx context.Context, limit int) ([]inboxItem, error) {
	pending, err := a.Store.PendingInbound(ctx, limit)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("pending inbound: %w", err)
	}
	rows := make([]inboxItem, 0, len(pending))
	for _, item := range pending {
		if ctx.Err() != nil {
			return nil, nil
		}
		row := inboxItem{id: inboxID{bot: item.Bot, event: item.EventID}}
		row.decodeErr = json.Unmarshal(item.Payload, &row.msg)
		if row.decodeErr == nil {
			root, thread := inboxTopicKeys(item.Bot, row.msg)
			if root == "" {
				root, thread = thread, ""
			}
			row.keys[0], row.keys[1] = root, thread
			knownRoot, knownThread, taskBound, err := a.storedInboxAliases(ctx, item.Bot, row.msg)
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil
				}
				return nil, err
			}
			row.keys[2], row.keys[3] = knownRoot, knownThread
			row.slash = taskBound && !row.msg.Unsupported && bridge.IsDeterministicSlash(row.msg.Text)
		}
		if row.keys[0] == "" {
			row.keys[0] = "\x00" + item.Bot + "\x00" + item.EventID
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// A binding or active intake can already relate the two aliases even when
// no pending payload carries both. These are local scheduling reads only;
// routing is rechecked when the item is handled.
func (a *App) storedInboxAliases(ctx context.Context, bot string, msg feishu.Message) (string, string, bool, error) {
	root, thread := msg.RootID, msg.ThreadID
	if root == "" && thread == "" {
		root = msg.MessageID
	}
	binding, err := a.Store.BindingByThread(ctx, bot, msg.ChatID, root, thread)
	taskBound := false
	switch {
	case err == nil:
		root, thread = binding.RootMessageID, binding.ThreadID
		taskBound = binding.TaskID != ""
	case errors.Is(err, store.ErrNotFound):
		in, err := a.Store.IntakeByThread(ctx, bot, msg.ChatID, root, thread)
		switch {
		case err == nil:
			root, thread = in.RootMessageID, in.ThreadID
		case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrConflict):
			return "", "", false, nil
		default:
			return "", "", false, fmt.Errorf("inbox intake aliases: %w", err)
		}
	case errors.Is(err, store.ErrConflict):
		// Handling retains the conflicting row and blocks its payload aliases.
		return "", "", false, nil
	default:
		return "", "", false, fmt.Errorf("inbox binding aliases: %w", err)
	}
	keys := feishu.Message{ChatID: msg.ChatID, RootID: root, ThreadID: thread}
	rootKey, threadKey := inboxTopicKeys(bot, keys)
	return rootKey, threadKey, taskBound, nil
}

type inboxResult struct {
	id      inboxID
	handled bool
	acked   bool
}

func (a *App) runInboxCtx(drain, op context.Context, fail func(error)) error {
	ticker := time.NewTicker(inboxPollInterval)
	defer ticker.Stop()

	topics := make(inboxTopics)
	active := make(map[inboxID]inboxItem)
	failed := make(map[inboxID]bool)
	ackOnly := make(map[inboxID]bool)
	results := make(chan inboxResult, inboxConcurrency+inboxSlashConcurrency)
	defer func() {
		// Admission has stopped. Leave handlers and acks on op, which the
		// app cancels only after the shared grace deadline.
		for range len(active) {
			<-results
		}
	}()
	finish := func(result inboxResult) {
		delete(active, result.id)
		if result.acked {
			delete(ackOnly, result.id)
			return
		}
		failed[result.id] = true
		if result.handled {
			ackOnly[result.id] = true
		}
	}

	for drain.Err() == nil {
		// Reap before reading, never during selection from a snapshot. A
		// handler may ack after the read began, so its entry remains active
		// for the entire scan even if its result is already waiting.
		for len(results) > 0 {
			finish(<-results)
		}
		if len(active) < cap(results) {
			// The store only exposes a prefix read. Include the whole pending
			// queue so a busy prefix cannot hide an independent topic or an
			// alias that connects two rows in the prefix.
			rows, err := a.readInbox(drain, math.MaxInt)
			if err != nil {
				// Start the shared drain deadline before waiting for
				// admitted work, even if it is stuck in the model.
				fail(err)
				return err
			}
			a.admitInbox(drain, op, rows, topics, active, failed, ackOnly, results)
		}
		select {
		case <-drain.Done():
			return nil
		case <-ticker.C:
			clear(failed)
		case result := <-results:
			finish(result)
		}
	}
	return nil
}

func (a *App) admitInbox(drain, op context.Context, rows []inboxItem, topics inboxTopics, active map[inboxID]inboxItem, failed, ackOnly map[inboxID]bool, results chan<- inboxResult) {
	for _, row := range rows {
		topics.add(row)
	}
	for _, row := range active {
		topics.add(row)
	}
	occupied := make(map[string]bool)
	live := make(map[string]bool)
	general, reserved := 0, 0
	for _, row := range active {
		topic := topics.find(row.keys[0])
		occupied[topic], live[topic] = true, true
		if row.reserved {
			reserved++
		} else {
			general++
		}
	}
	for _, row := range rows {
		topic := topics.find(row.keys[0])
		live[topic] = true
		if occupied[topic] || drain.Err() != nil {
			continue
		}
		// An earlier pending row owns its topic even if it cannot start
		// on this scan. A reserved command cannot overtake it.
		occupied[topic] = true
		if failed[row.id] {
			continue
		}
		if general < inboxConcurrency {
			general++
		} else if row.slash && reserved < inboxSlashConcurrency {
			reserved++
			row.reserved = true
		} else {
			continue
		}
		active[row.id] = row
		handled := ackOnly[row.id]
		go func() {
			results <- a.processInboxItem(op, row, handled)
		}()
	}
	topics.forgetIdle(live)
}
