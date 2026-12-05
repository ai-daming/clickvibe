package app

// Schedule math for the optional top-level attention_reminder digest
// (issue #242). All wall-clock fields are interpreted in the configured IANA
// timezone. Activation is computed from the ACTUAL local wall minute of the
// current instant — never from time.Date normalization, which can move a
// nonexistent (spring-gap) wall time backward or forward and would dispatch
// early or late. Each trigger wall clock on a configured working day opens
// one dispatch window — the wall-minute interval [trigger, next trigger or
// window_end) — and the window's deterministic identity is the civil local
// date plus the trigger minute, encoded as a UTC wall-clock time (identity
// only; no physical instant is constructed and no duration is derived from
// it).

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
)

// digestSchedule is the validated, resolved reminder schedule.
type digestSchedule struct {
	loc *time.Location
	// workdays is indexed by time.Weekday.
	workdays [7]bool
	// startMin/endMin are minutes since local midnight.
	startMin, endMin int
	// triggers holds the trigger minutes sorted ascending, deduplicated.
	triggers []int
	// minAge is the minimum open-attention age for a digest item.
	minAge time.Duration
}

// digestWindow is the dispatch window active at an instant. startID is the
// deterministic identity (civil date + trigger encoded as UTC wall clock);
// triggerMin/endMin are wall minutes used for the same-window containment
// checks at every dispatch.
type digestWindow struct {
	startID    time.Time
	triggerMin int
	endMin     int
}

func (w digestWindow) identity() time.Time {
	return w.startID
}

// newDigestSchedule resolves and re-validates a reminder policy that config
// already validated. Timezone resolution is repeated here so the scheduler
// owns its location.
func newDigestSchedule(cfg config.AttentionReminder) (*digestSchedule, error) {
	if err := config.ValidateReminder(cfg); err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(strings.TrimSpace(cfg.Timezone))
	if err != nil {
		return nil, fmt.Errorf("attention digest: %v", err)
	}
	s := &digestSchedule{loc: loc, minAge: time.Duration(cfg.MinAgeMinutes) * time.Minute}
	for _, day := range cfg.Workdays {
		if day < 1 || day > 7 {
			return nil, fmt.Errorf("attention digest: workday %d out of range", day)
		}
		// ISO 1 (Monday) … 7 (Sunday) → time.Weekday.
		s.workdays[isoWeekday(day)] = true
	}
	if s.startMin, err = reminderMinutes(cfg.WindowStart, "window_start"); err != nil {
		return nil, err
	}
	if s.endMin, err = reminderMinutes(cfg.WindowEnd, "window_end"); err != nil {
		return nil, err
	}
	seen := make(map[int]bool, len(cfg.TriggerTimes))
	for _, raw := range cfg.TriggerTimes {
		minutes, err := reminderMinutes(raw, "trigger_times")
		if err != nil {
			return nil, err
		}
		if seen[minutes] {
			continue // exact duplicates collapse; the window set is unchanged
		}
		seen[minutes] = true
		s.triggers = append(s.triggers, minutes)
	}
	sort.Ints(s.triggers)
	return s, nil
}

func isoWeekday(iso int) time.Weekday {
	// ISO 1..7 with 1=Monday maps onto time.Weekday Sunday=0…Saturday=6.
	return time.Weekday(iso % 7)
}

func reminderMinutes(raw, field string) (int, error) {
	minutes, ok := config.ReminderClock(raw)
	if !ok {
		return 0, fmt.Errorf("attention digest: %s %q must be a strict HH:MM time", field, raw)
	}
	return minutes, nil
}

// activeWindow reports the dispatch window containing now. Containment is
// decided purely on the actual local wall minute (and civil date), so:
//
//   - a trigger whose wall minute falls inside a spring-forward gap becomes
//     active at the first real minute at or after the gap end, and only if
//     that minute is still inside the trigger's interval — never early
//     (the gap never rewinds the trigger before its own wall clock);
//   - an interval that contains no real wall minute at all never activates;
//   - during a fall-back overlap the same wall minute occurs twice; both
//     activations carry the same civil identity, so the claim dedupes them
//     into a single dispatch.
func (s *digestSchedule) activeWindow(now time.Time) (digestWindow, bool) {
	l := now.In(s.loc)
	if !s.workdays[l.Weekday()] {
		return digestWindow{}, false
	}
	wallMin := l.Hour()*60 + l.Minute()
	if wallMin < s.startMin || wallMin >= s.endMin {
		return digestWindow{}, false
	}
	idx := -1
	for i, trigger := range s.triggers {
		if trigger > wallMin {
			break
		}
		idx = i
	}
	if idx < 0 {
		// Quiet period between window start and the first trigger.
		return digestWindow{}, false
	}
	endMin := s.endMin
	if idx+1 < len(s.triggers) {
		endMin = s.triggers[idx+1]
	}
	if wallMin >= endMin {
		return digestWindow{}, false
	}
	y, m, d := l.Date()
	return digestWindow{
		startID:    time.Date(y, m, d, s.triggers[idx]/60, s.triggers[idx]%60, 0, 0, time.UTC),
		triggerMin: s.triggers[idx],
		endMin:     endMin,
	}, true
}

// sameActive reports whether now still sits inside exactly the window that
// identity belongs to — the recheck every dispatch performs after claiming
// and immediately before each physical POST.
func (s *digestSchedule) sameActive(now time.Time, identity time.Time) bool {
	w, ok := s.activeWindow(now)
	return ok && w.identity().Equal(identity)
}

// triggerLabel renders the local trigger wall clock of a window, e.g.
// "14:00（Asia/Shanghai）".
func (s *digestSchedule) triggerLabel(triggerMin int) string {
	return fmt.Sprintf("%02d:%02d（%s）", triggerMin/60, triggerMin%60, s.loc.String())
}
