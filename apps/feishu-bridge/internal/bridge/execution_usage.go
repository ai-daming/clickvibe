package bridge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	executionModelStarted = iota + 1
	executionModelResolved
	executionModelFinished

	executionUsageModelBudget = 40
	executionUsageModelLimit  = 3
)

type executionUsageDelta struct {
	runID int64
	store.RunUsage
}

func executionProgressUsage(progress daemonclient.ProgressFrame) executionUsageDelta {
	in, out := usageCounters(progress.TokensIn, progress.TokensOut)
	return executionUsageDelta{progress.RunID, store.RunUsage{
		Role: executionUsageRole(progress.Role), ActorID: progress.ActorID,
		TokensIn: in, TokensOut: out,
	}}
}

func executionLifecycleUsage(event string, run daemonclient.RunLifecycle) executionUsageDelta {
	source := uint8(executionModelStarted)
	in, out := usageCounters(run.TokensIn, run.TokensOut)
	switch event {
	case "run.finished":
		source = executionModelFinished
	case "run.model_resolved":
		source = executionModelResolved
		in, out = nil, nil
	}
	model, modelKey := executionUsageModel(run.Model)
	finished := event == "run.finished"
	return executionUsageDelta{run.RunID, store.RunUsage{
		Role: executionUsageRole(run.Role), ActorID: run.ActorID,
		Model: model, ModelKey: modelKey, ModelSource: source, TokensIn: in, TokensOut: out,
		TerminalIn: finished && in != nil, TerminalOut: finished && out != nil, Finished: finished,
	}}
}

// Terminal history is used only when a lifecycle-bound task detail is
// already available. The run id in that response is "id".
func applyTerminalExecutionUsage(card *store.IntakeCard, runs []daemonclient.TaskRun) {
	for _, run := range runs {
		switch run.Status {
		case "done", "completed", "succeeded", "failed", "aborted", "interrupted", "stopped", "cancelled", "unknown":
			in, out := run.UsageCounters()
			upsertExecutionUsage(card, executionLifecycleUsage("run.finished", daemonclient.RunLifecycle{
				RunID: run.ID, Role: run.Role, ActorID: run.ActorID, Model: run.Model, TokensIn: in, TokensOut: out,
			}))
		}
	}
}

func executionUsageRole(role string) string {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "review" {
		return "reviewer"
	}
	return role
}

var executionModelLiterals = strings.NewReplacer("·", "•", "：", ":", "<", "＜")

func executionUsageModel(raw string) (label, key string) {
	raw = strings.TrimSpace(raw)
	label = SanitizeSummary(RedactExecutionPaths(stripExecutionControls(raw)), executionUsageModelBudget)
	if label == "" || strings.EqualFold(label, "default") {
		return "", ""
	}
	// Keep sections literal in the fallback redactor and match Feishu's
	// plain-text escaping of potential mention markup.
	label = executionModelLiterals.Replace(label)
	if label != raw {
		// Distinct long or redacted model names can share a visible label.
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	}
	return label, key
}

func validUsageCounter(value *int64) *int64 {
	if value != nil && *value >= 0 {
		return value
	}
	return nil
}

// usageCounters normalizes one producer counter pair. Nil or negative
// counters are absent, and a pair without any positive value is discarded
// whole, so zero-initialized dispatch counters never render as observed
// usage. An observed zero stays as the counterpart of a positive value.
func usageCounters(in, out *int64) (*int64, *int64) {
	in, out = validUsageCounter(in), validUsageCounter(out)
	if (in == nil || *in == 0) && (out == nil || *out == 0) {
		return nil, nil
	}
	return in, out
}

// normalizeRunUsage re-normalizes already stored counters, cleaning the
// zero-only pairs and terminal flags older snapshots persisted as
// observed usage before the pair rule existed.
func normalizeRunUsage(run store.RunUsage) store.RunUsage {
	run.TokensIn, run.TokensOut = usageCounters(run.TokensIn, run.TokensOut)
	run.TerminalIn = run.TerminalIn && run.TokensIn != nil
	run.TerminalOut = run.TerminalOut && run.TokensOut != nil
	return run
}

func conflictingRunIdentity(current, update store.RunUsage) bool {
	return (current.Role != "" && update.Role != "" && current.Role != update.Role) ||
		(current.ActorID != "" && update.ActorID != "" && current.ActorID != update.ActorID)
}

func (delta executionUsageDelta) valid() bool {
	switch delta.Role {
	case "lead", "worker", "reviewer", "":
		return delta.runID > 0
	}
	return false
}

func hasUsageEvidence(run store.RunUsage) bool {
	return run.Model != "" || run.TokensIn != nil || run.TokensOut != nil
}

// upsertExecutionUsage records identity even when a visual event has no
// usage. Its result reports changes that warrant a usage-only checkpoint.
func upsertExecutionUsage(card *store.IntakeCard, delta executionUsageDelta) bool {
	if !delta.valid() {
		return false
	}
	current := card.RunUsage[delta.runID]
	updated := mergeRunUsage(current, delta.RunUsage)
	if current == updated {
		return false
	}
	if card.RunUsage == nil {
		card.RunUsage = make(map[int64]store.RunUsage)
	}
	card.RunUsage[delta.runID] = updated
	return hasUsageEvidence(updated)
}

func mergeRunUsage(current, update store.RunUsage) store.RunUsage {
	if conflictingRunIdentity(current, update) {
		return current
	}
	current, update = normalizeRunUsage(current), normalizeRunUsage(update)
	if current.Role == "" {
		current.Role = update.Role
	}
	if current.ActorID == "" {
		current.ActorID = update.ActorID
	}
	if update.Model != "" && (current.Model == "" || update.ModelSource > current.ModelSource) {
		current.Model, current.ModelKey, current.ModelSource = update.Model, update.ModelKey, update.ModelSource
	}
	current.TokensIn, current.TerminalIn = mergeUsageCounter(current.TokensIn, current.TerminalIn, update.TokensIn, update.TerminalIn)
	current.TokensOut, current.TerminalOut = mergeUsageCounter(current.TokensOut, current.TerminalOut, update.TokensOut, update.TerminalOut)
	current.Finished = current.Finished || update.Finished
	return current
}

func mergeUsageCounter(current *int64, terminal bool, update *int64, updateTerminal bool) (*int64, bool) {
	if terminal || update == nil {
		return current, terminal
	}
	if *update == 0 && current != nil && *current > 0 {
		// A previously positive observation survives any zero, even a
		// confirmed terminal one.
		return current, terminal
	}
	if updateTerminal || current == nil || *update > *current {
		return update, updateTerminal
	}
	return current, false
}

// FillExecutionUsage restores missing or less authoritative observations
// from a snapshot of the same task.
func FillExecutionUsage(card, previous *store.IntakeCard) {
	if len(card.RunUsage) == 0 {
		card.RunUsage = maps.Clone(previous.RunUsage)
		return
	}
	for id, run := range previous.RunUsage {
		current := card.RunUsage[id]
		if conflictingRunIdentity(current, run) {
			continue
		}
		// Hydration reads in reverse event order. Preserve known earlier
		// usage when a legacy final stored zero for that same counter.
		if current.TokensIn != nil && *current.TokensIn == 0 && run.TokensIn != nil && *run.TokensIn > 0 {
			current.TokensIn, current.TerminalIn = nil, false
		}
		if current.TokensOut != nil && *current.TokensOut == 0 && run.TokensOut != nil && *run.TokensOut > 0 {
			current.TokensOut, current.TerminalOut = nil, false
		}
		card.RunUsage[id] = mergeRunUsage(current, run)
	}
}

type executionUsageTotals struct {
	in, out *int64
}

type executionModelLabel struct {
	label, key string
}

// ExecutionUsageSuffix projects task-wide usage for Lead and Review,
// per-actor usage for Workers, and exact-run usage for a legacy Worker row.
// Models that stay absent or unresolved reserve one bare counters bucket
// beside the bounded named ranking.
func ExecutionUsageSuffix(card *store.IntakeCard, role, actorID string, runID int64) string {
	if len(card.RunUsage) == 0 {
		return ""
	}
	role = executionUsageRole(role)
	if role != "worker" && role != "lead" && role != "reviewer" {
		return ""
	}
	var workerActors map[int64]string
	if role == "worker" {
		workerActors = executionWorkerActors(card)
	}
	if role == "worker" && actorID == "" {
		// A legacy view can outlive identity enrichment. Resolve it only
		// through this exact run, and show the actor's usage on its newer
		// row if both legacy and actor views still exist.
		viewActor := workerActors[runID]
		knownActor := card.RunUsage[runID].ActorID
		if knownActor == "" {
			knownActor = viewActor
		}
		if knownActor != "" {
			if viewActor == knownActor {
				actorID = knownActor
			}
			for _, worker := range card.Workers {
				if worker.ActorID != knownActor {
					continue
				}
				if worker.RunID != runID {
					return ""
				}
				actorID = knownActor
				break
			}
		}
	}
	models := make(map[executionModelLabel]executionUsageTotals)
	var bare executionUsageTotals
	for id, run := range card.RunUsage {
		if run.Role != role && !(run.Role == "" && role == "worker" && (id == runID || workerActors[id] != "")) {
			continue
		}
		if role == "worker" {
			runActor := run.ActorID
			if runActor == "" {
				runActor = workerActors[id]
			}
			if (actorID == "" || runActor != actorID) &&
				(id != runID || (actorID != "" && runActor != "")) {
				continue
			}
		}
		in, out := usageCounters(run.TokensIn, run.TokensOut)
		label, key := executionUsageModel(run.Model)
		if label == "" {
			// Absent or unresolved models stay out of the named ranking,
			// but their observed counters still reach the one bounded bare
			// bucket instead of being silently dropped.
			bare.in = addUsageCounter(bare.in, in)
			bare.out = addUsageCounter(bare.out, out)
			continue
		}
		if run.ModelKey != "" {
			key = run.ModelKey
		}
		model := executionModelLabel{label, key}
		total := models[model]
		total.in = addUsageCounter(total.in, in)
		total.out = addUsageCounter(total.out, out)
		models[model] = total
	}
	if len(models) == 0 && bare.in == nil && bare.out == nil {
		return ""
	}
	keys := slices.SortedFunc(maps.Keys(models), func(a, b executionModelLabel) int {
		if order := cmp.Compare(a.label, b.label); order != 0 {
			return order
		}
		return cmp.Compare(a.key, b.key)
	})
	n := min(len(keys), executionUsageModelLimit)
	parts := make([]string, 0, n+2)
	for _, key := range keys[:n] {
		text := key.label
		if counters := formatUsageTotals(models[key]); counters != "" {
			text += "，" + counters
		}
		parts = append(parts, text)
	}
	// The reserved bare bucket stays one bounded part beyond the named
	// limit, so the omitted indication keeps counting named models only.
	if counters := formatUsageTotals(bare); counters != "" {
		parts = append(parts, counters)
	}
	if omitted := len(keys) - n; omitted > 0 {
		parts = append(parts, fmt.Sprintf("+%d", omitted))
	}
	return "（" + strings.Join(parts, "；") + "）"
}

// formatUsageTotals renders one normalized counter pair: a known zero
// stays as the counterpart of a positive value, while an absent or
// zero-only pair contributes nothing.
func formatUsageTotals(total executionUsageTotals) string {
	var counters []string
	if total.in != nil {
		counters = append(counters, "入 "+mergedFormatTokens(*total.in))
	}
	if total.out != nil {
		counters = append(counters, "出 "+mergedFormatTokens(*total.out))
	}
	return strings.Join(counters, " / ")
}

func addUsageCounter(total, value *int64) *int64 {
	if value == nil {
		return total
	}
	if total == nil {
		return new(*value)
	}
	*total = addMergedCount(*total, *value)
	return total
}

// executionWorkerActors records identities proven by visible exact-run
// evidence. Conflicting legacy views leave the run's actor unresolved.
func executionWorkerActors(card *store.IntakeCard) map[int64]string {
	actors := make(map[int64]string)
	remember := func(runID int64, actor string) {
		if runID <= 0 || actor == "" {
			return
		}
		previous, found := actors[runID]
		if !found {
			actors[runID] = actor
		} else if previous != actor {
			actors[runID] = ""
		}
	}
	for _, worker := range card.Workers {
		remember(worker.RunID, worker.ActorID)
	}
	for _, group := range card.Groups {
		if group.Role == "worker" {
			remember(group.RunID, group.ActorID)
		}
	}
	return actors
}

func hasNewerExecutionWorkerRun(card store.IntakeCard, worker store.ExecutionWorker) bool {
	if worker.ActorID != "" {
		for id, run := range card.RunUsage {
			if id > worker.RunID && run.Role == "worker" && run.ActorID == worker.ActorID {
				return true
			}
		}
	}
	return false
}

// Metadata can arrive where the lifecycle does not permit a card write.
// Store those observations under their task in the outbox, outside the
// delivery queue and the visible card's anchor namespace.
func executionUsageKey(ref taskRef) string {
	if ref.taskID == "" {
		return ""
	}
	return "execution-usage:" + strings.ToLower(ref.issueKey) + "/" + url.PathEscape(ref.taskID)
}

func (s *Service) restoreExecutionUsage(ctx context.Context, key, taskID string, snapshotID int, card *store.IntakeCard) error {
	if key == "" {
		return nil
	}
	checkpoint, err := s.Store.LatestExecutionUsageCheckpoint(ctx, key)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if checkpoint.ID <= snapshotID {
		return nil
	}
	var saved store.OutboundPayload
	if err := json.Unmarshal(checkpoint.Payload, &saved); err != nil {
		return err
	}
	if saved.ExecutionTaskID == taskID && saved.IntakeCard != nil {
		FillExecutionUsage(saved.IntakeCard, card)
		card.RunUsage = saved.IntakeCard.RunUsage
		card.LastUsageEvent = max(card.LastUsageEvent, saved.IntakeCard.LastUsageEvent, saved.IntakeCard.LastExecutionEvent)
	}
	return nil
}

func (s *Service) checkpointExecutionUsage(ctx context.Context, key string, ref taskRef, eventID string, card store.IntakeCard) error {
	if key == "" {
		return nil
	}
	payload, err := json.Marshal(store.OutboundPayload{
		ExecutionTaskID: ref.taskID,
		IntakeCard:      &store.IntakeCard{RunUsage: card.RunUsage, LastUsageEvent: card.LastUsageEvent},
	})
	if err != nil {
		return fmt.Errorf("bridge: encode execution usage checkpoint: %w", err)
	}
	_, err = s.Store.EnqueueExecutionUsageCheckpoint(ctx, store.Outbox{
		Key: key + "/" + url.PathEscape(eventID), IssueKey: ref.issueKey, Payload: payload,
	})
	return err
}
