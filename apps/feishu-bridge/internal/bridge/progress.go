package bridge

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// progressWindow aggregates run.progress frames for one bound task. Verbose
// mode must never forward raw progress lines (design §4): frames fold into a
// periodic ≥45s summary counting unique runs and elapsed time. firstEventID
// gives the flush a stable outbox key so crash replays cannot double-send.
type progressWindow struct {
	taskID       string
	issueKey     string
	repo         string
	issueNumber  int
	bot          string
	chatID       string
	threadID     string
	rootMessage  string
	title        string
	since        time.Time
	firstEventID string
	runs         map[string]struct{}
	maxElapsedMS int64
}

// matches reports whether ref still describes the task and delivery scope
// this window was opened for; a scope change must not fold into old frames.
func (w *progressWindow) matches(ref taskRef) bool {
	return w.taskID == ref.taskID &&
		w.bot == ref.bot &&
		w.chatID == ref.chatID &&
		w.threadID == ref.threadID &&
		w.rootMessage == ref.rootMessage
}

// recordProgress folds one run.progress frame into the per-task window.
// Only verbose routes with tasks currently running/reviewing aggregate;
// everything else is ignored without touching the store.
func (s *Service) recordProgress(st *nodeState, eventID string, progress *daemonclient.Progress, ref taskRef) {
	if ref.mode != config.NotifyVerbose {
		return
	}
	if ref.state != stateRunning && ref.state != stateReviewing {
		return
	}
	window := st.progress[ref.issueKey]
	if window != nil && !window.matches(ref) {
		// The binding moved to a different task or delivery scope: start a
		// fresh window instead of folding frames across the boundary.
		window = nil
	}
	if window == nil {
		window = &progressWindow{
			taskID:       ref.taskID,
			issueKey:     ref.issueKey,
			repo:         ref.repo,
			issueNumber:  ref.issueNumber,
			bot:          ref.bot,
			chatID:       ref.chatID,
			threadID:     ref.threadID,
			rootMessage:  ref.rootMessage,
			title:        ref.title,
			since:        s.now(),
			firstEventID: eventID,
			runs:         make(map[string]struct{}),
		}
		st.progress[ref.issueKey] = window
	} else if ref.title != "" {
		window.title = ref.title
	}
	if progress.Role == "worker" && progress.RunID != 0 {
		// Count only worker-role execution units by unique run id.
		window.runs[strconv.FormatInt(progress.RunID, 10)] = struct{}{}
	}
	if progress.ElapsedMS > window.maxElapsedMS {
		window.maxElapsedMS = progress.ElapsedMS
	}
}

// flushProgressWindows runs on the coordinator tick: every window older than
// the aggregation threshold becomes one grouped summary per task. Windows
// drop after a successful enqueue; failures stay for the next tick while the
// stable outbox key keeps retries idempotent.
func (s *Service) flushProgressWindows(ctx context.Context, st *nodeState) error {
	now := s.now()
	var firstErr error
	fail := func(err error) {
		if firstErr == nil {
			firstErr = err
		}
	}
	for issueKey, window := range st.progress {
		if now.Sub(window.since) < defaultProgressAfter {
			continue
		}
		title := oneLine(window.title, 120)
		if title == "" {
			title = window.issueKey
		}
		body := fmt.Sprintf("⏳ 《%s》：本轮已有 %d 个执行单元投入运行，累计约 %d 秒。",
			title, len(window.runs), window.maxElapsedMS/1000)
		link := "https://github.com/" + window.repo + "/issues/" + strconv.Itoa(window.issueNumber)
		payload := composeOutbound(body, link, nil)
		encoded, err := encodePayload(payload)
		if err != nil {
			fail(err)
			continue
		}
		item := store.Outbox{
			Key:           outboxKey("progress", issueKey, window.firstEventID),
			Bot:           window.bot,
			ChatID:        window.chatID,
			ThreadID:      window.threadID,
			RootMessageID: window.rootMessage,
			IssueKey:      issueKey,
			Payload:       encoded,
		}
		if _, err := s.Store.EnqueueOutbox(ctx, item); err != nil {
			fail(err)
			continue
		}
		delete(st.progress, issueKey)
	}
	return firstErr
}
