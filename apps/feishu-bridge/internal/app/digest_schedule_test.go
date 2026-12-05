package app

// Offline schedule tests for the attention digest: working-day/window
// gating on the ACTUAL local wall minute, trigger-window tiling, spring-gap
// and fall-back overlap semantics (Australia/Sydney and America/New_York,
// embedded tzdata), and the enabled guard.
//
// DST contract under test: a trigger wall clock inside a spring-forward gap
// never dispatches early (the verified Go time.Date behavior — New York
// 2026-03-08 02:30 normalizing to 01:30 — must stay impossible); it
// activates at the first real minute after the gap when that minute is
// still inside the trigger's interval, and repeated (fall-back) wall-clock
// windows carry the same civil identity so they dedupe.

import (
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
)

func loadZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s (embedded tzdata expected): %v", name, err)
	}
	return loc
}

func sydney(t *testing.T) *time.Location { return loadZone(t, "Australia/Sydney") }

func mustSchedule(t *testing.T, reminder config.AttentionReminder) *digestSchedule {
	t.Helper()
	s, err := newDigestSchedule(reminder)
	if err != nil {
		t.Fatalf("newDigestSchedule: %v", err)
	}
	return s
}

func at(loc *time.Location, y int, mo time.Month, d, h, mi int) time.Time {
	return time.Date(y, mo, d, h, mi, 0, 0, loc)
}

// TestDigestScheduleQuietWindows pins every quiet condition: non-working
// days, wall minutes before the window, before the first trigger, at/after
// the window end, and the min-age default from config.
func TestDigestScheduleQuietWindows(t *testing.T) {
	s := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "Asia/Shanghai",
		Workdays:    []int{1, 2, 3, 4, 5}, // Mon–Fri
		WindowStart: "09:00", WindowEnd: "19:00",
		TriggerTimes:  []string{"10:00", "16:00"},
		MinAgeMinutes: 45,
	})
	loc := s.loc
	for _, tc := range []struct {
		name string
		now  time.Time
	}{
		{"Saturday", at(loc, 2025, 6, 7, 10, 30)}, // 2025-06-07 is a Saturday
		{"Sunday", at(loc, 2025, 6, 8, 10, 30)},
		{"before window", at(loc, 2025, 6, 9, 8, 59)},
		{"between window start and first trigger", at(loc, 2025, 6, 9, 9, 30)},
		{"at window end (exclusive)", at(loc, 2025, 6, 9, 19, 0)},
		{"after window end", at(loc, 2025, 6, 9, 21, 0)},
		{"Friday after end", at(loc, 2025, 6, 6, 19, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := s.activeWindow(tc.now); ok {
				t.Fatalf("%s (%v) must be quiet", tc.name, tc.now)
			}
		})
	}
	if s.minAge != 45*time.Minute {
		t.Fatalf("minAge=%v", s.minAge)
	}
}

// TestDigestScheduleTriggerWindows pins the window tiling: each trigger
// opens a wall-minute window that ends at the next trigger or at the
// workday window end, and the civil identity is stable across the window.
func TestDigestScheduleTriggerWindows(t *testing.T) {
	s := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "Asia/Shanghai",
		Workdays:    []int{1, 2, 3, 4, 5, 6, 7},
		WindowStart: "09:00", WindowEnd: "19:00",
		TriggerTimes: []string{"10:00", "16:00"},
	})
	loc := s.loc
	w, ok := s.activeWindow(at(loc, 2025, 6, 9, 10, 30)) // wall 10:30
	if !ok || w.triggerMin != 600 || w.endMin != 960 {
		t.Fatalf("10:30 window=%+v ok=%v", w, ok)
	}
	if got := w.identity(); got != time.Date(2025, 6, 9, 10, 0, 0, 0, time.UTC) {
		t.Fatalf("identity=%v want civil 2025-06-09 10:00 encoded as UTC", got)
	}
	if w, ok := s.activeWindow(at(loc, 2025, 6, 9, 16, 0)); !ok || w.triggerMin != 960 || w.endMin != 1140 {
		t.Fatalf("16:00 sharp window=%+v ok=%v", w, ok)
	}
	if w, ok := s.activeWindow(at(loc, 2025, 6, 9, 18, 59)); !ok || w.endMin != 1140 {
		t.Fatalf("18:59 window=%+v ok=%v", w, ok)
	}
	// The identity is the same for every moment inside the window: it is the
	// deterministic claim key.
	early, _ := s.activeWindow(at(loc, 2025, 6, 9, 10, 0))
	late, _ := s.activeWindow(at(loc, 2025, 6, 9, 15, 59))
	if !early.identity().Equal(late.identity()) {
		t.Fatalf("identity drifted across the window: %v vs %v", early.identity(), late.identity())
	}
	// The recheck helper accepts the active window's own identity and
	// rejects a stale one.
	if !s.sameActive(at(loc, 2025, 6, 9, 12, 0), early.identity()) {
		t.Fatal("sameActive must accept the still-active window")
	}
	if s.sameActive(at(loc, 2025, 6, 9, 16, 30), early.identity()) {
		t.Fatal("sameActive must reject a superseded window")
	}
}

// TestDigestScheduleSpringGap pins the spring-forward semantics with the
// verified New York case: wall minute 02:30 does not exist on 2026-03-08
// (02:00 EST jumps to 03:00 EDT), Go's time.Date would normalize it
// backward to 01:30 — which would dispatch early. Activation must instead
// happen at the first real wall minute at or after the gap and only while
// that minute is still inside the trigger's interval.
func TestDigestScheduleSpringGap(t *testing.T) {
	ny := loadZone(t, "America/New_York")
	// Pin the verified normalization hazard this design removes.
	hazard := time.Date(2026, 3, 8, 2, 30, 0, 0, ny)
	if hazard.Hour() != 1 || hazard.Minute() != 30 {
		t.Fatalf("expected the documented Go normalization (02:30→01:30), got %s", hazard)
	}
	s := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "America/New_York",
		Workdays:    []int{1, 2, 3, 4, 5, 6, 7},
		WindowStart: "00:00", WindowEnd: "23:59",
		TriggerTimes: []string{"02:30"},
	})
	// The last real minute before the gap (02:59 does not exist; 01:59 does)
	// and every minute of the gap stay quiet — never early.
	for _, quiet := range []time.Time{
		at(ny, 2026, 3, 8, 1, 30), // the hazardous wall clock
		at(ny, 2026, 3, 8, 1, 59),
	} {
		if _, ok := s.activeWindow(quiet); ok {
			t.Fatalf("%s must be quiet (trigger 02:30 not reached on the wall clock)", quiet)
		}
	}
	// The first real minute after the gap (03:00 EDT) is still inside the
	// trigger interval [02:30, window end): activate now, never earlier.
	w, ok := s.activeWindow(at(ny, 2026, 3, 8, 3, 0))
	if !ok || w.triggerMin != 150 {
		t.Fatalf("03:00 must activate trigger 02:30: window=%+v ok=%v", w, ok)
	}
	if got := w.identity(); got != time.Date(2026, 3, 8, 2, 30, 0, 0, time.UTC) {
		t.Fatalf("identity=%v want civil 2026-03-08 02:30 encoded as UTC", got)
	}
	// An interval entirely inside the gap never activates: triggers
	// 02:10–02:20 contain no real wall minute.
	gapOnly := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "America/New_York",
		Workdays:    []int{1, 2, 3, 4, 5, 6, 7},
		WindowStart: "00:00", WindowEnd: "02:30",
		TriggerTimes: []string{"02:10"},
	})
	if _, ok := gapOnly.activeWindow(at(ny, 2026, 3, 8, 1, 59)); ok {
		t.Fatal("01:59 is before the gap-only trigger")
	}
	if _, ok := gapOnly.activeWindow(at(ny, 2026, 3, 8, 2, 29)); ok {
		t.Fatal("no real wall minute falls inside a gap-only interval")
	}
	// Sydney's spring gap behaves identically.
	syd := sydney(t)
	sydS := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "Australia/Sydney",
		Workdays:    []int{1, 2, 3, 4, 5, 6, 7},
		WindowStart: "00:00", WindowEnd: "23:59",
		TriggerTimes: []string{"02:30"},
	})
	if _, ok := sydS.activeWindow(at(syd, 2025, 10, 5, 1, 59)); ok {
		t.Fatal("Sydney 01:59 must stay quiet before the gap trigger")
	}
	if w, ok := sydS.activeWindow(at(syd, 2025, 10, 5, 3, 0)); !ok || w.triggerMin != 150 {
		t.Fatal("Sydney 03:00 is the first real minute inside the 02:30 interval")
	}
}

// TestDigestScheduleFallBackOverlap pins the fall-back semantics: the
// repeated wall-clock window activates twice but carries the same civil
// identity, so a claim dedupes it into one dispatch.
func TestDigestScheduleFallBackOverlap(t *testing.T) {
	ny := loadZone(t, "America/New_York")
	// 2026-11-01 New York: 02:00 EDT falls back to 01:00 EST; wall 01:xx
	// occurs twice.
	s := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "America/New_York",
		Workdays:    []int{1, 2, 3, 4, 5, 6, 7},
		WindowStart: "00:00", WindowEnd: "23:59",
		TriggerTimes: []string{"01:30"},
	})
	first, ok1 := s.activeWindow(at(ny, 2026, 11, 1, 1, 35))                     // first (EDT) occurrence
	second, ok2 := s.activeWindow(time.Date(2026, 11, 1, 6, 35, 0, 0, time.UTC)) // second (EST) 01:35
	if !ok1 || !ok2 {
		t.Fatalf("both repeated windows must activate: %v %v", ok1, ok2)
	}
	if !first.identity().Equal(second.identity()) {
		t.Fatalf("repeated wall windows must share the civil identity: %v vs %v",
			first.identity(), second.identity())
	}
	if got := first.identity(); got != time.Date(2026, 11, 1, 1, 30, 0, 0, time.UTC) {
		t.Fatalf("identity=%v want civil 2026-11-01 01:30 encoded as UTC", got)
	}
	// Sydney's overlap behaves identically.
	syd := sydney(t)
	sydS := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "Australia/Sydney",
		Workdays:    []int{1, 2, 3, 4, 5, 6, 7},
		WindowStart: "00:00", WindowEnd: "05:00",
		TriggerTimes: []string{"02:30"},
	})
	a, oka := sydS.activeWindow(at(syd, 2025, 4, 6, 2, 35)) // first (AEDT) 02:35
	// Second (AEST) 02:35 = 2025-04-05T16:35Z.
	b, okb := sydS.activeWindow(time.Date(2025, 4, 5, 16, 35, 0, 0, time.UTC))
	if !oka || !okb || !a.identity().Equal(b.identity()) {
		t.Fatalf("Sydney overlap dedupe: %+v %v / %+v %v", a, oka, b, okb)
	}
}

// TestDigestScheduleDuplicateTriggersCollapse pins that repeated trigger
// entries do not change the window set.
func TestDigestScheduleDuplicateTriggersCollapse(t *testing.T) {
	s := mustSchedule(t, config.AttentionReminder{
		Enabled: true, Timezone: "UTC",
		WindowStart: "09:00", WindowEnd: "19:00",
		TriggerTimes: []string{"10:00", "10:00", "16:00", "16:00"},
	})
	if len(s.triggers) != 2 || s.triggers[0] != 600 || s.triggers[1] != 960 {
		t.Fatalf("triggers=%v", s.triggers)
	}
}

// TestDigestEnabledGuard pins the stage wiring condition.
func TestDigestEnabledGuard(t *testing.T) {
	if digestEnabled(nil) {
		t.Fatal("nil config must disable the digest")
	}
	if digestEnabled(&config.Config{}) {
		t.Fatal("absent reminder must disable the digest")
	}
	if digestEnabled(&config.Config{AttentionReminder: &config.AttentionReminder{}}) {
		t.Fatal("disabled reminder must disable the digest")
	}
	if !digestEnabled(&config.Config{AttentionReminder: &config.AttentionReminder{Enabled: true}}) {
		t.Fatal("enabled reminder must enable the digest")
	}
}
