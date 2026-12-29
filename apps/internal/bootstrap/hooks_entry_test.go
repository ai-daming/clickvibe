package bootstrap

import (
	"reflect"
	"testing"
)

// The production entry's hook map is exactly the composition of the
// platform build's hooks and the tool hooks: every component either hook
// ships is registered with the same Check and Prepare functions, so the
// no-arg entry always runs the real probes and never a stub or an empty
// map (readiness unknown forever).
func TestEntryHooksComposePlatformAndTools(t *testing.T) {
	entry := EntryHooks()
	platform := PlatformHooks()
	tools := ToolHooks()
	sameFunc := func(a, b any) bool {
		return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
	}
	for comp, h := range platform {
		got, ok := entry[comp]
		if !ok {
			t.Fatalf("component %s missing from EntryHooks", comp)
		}
		if !sameFunc(got.Check, h.Check) || !sameFunc(got.Prepare, h.Prepare) {
			t.Fatalf("component %s: EntryHooks Check/Prepare differ from PlatformHooks", comp)
		}
	}
	for comp, h := range tools {
		got, ok := entry[comp]
		if !ok {
			t.Fatalf("component %s missing from EntryHooks", comp)
		}
		if !sameFunc(got.Check, h.Check) || !sameFunc(got.Prepare, h.Prepare) {
			t.Fatalf("component %s: EntryHooks Check/Prepare differ from ToolHooks", comp)
		}
	}
	if len(entry) != len(platform)+len(tools) {
		t.Fatalf("EntryHooks has %d components, want exactly platform (%d) plus tools (%d)", len(entry), len(platform), len(tools))
	}
	for comp, h := range entry {
		if h.Check == nil {
			t.Fatalf("component %s registered without a Check: readiness could never be verified", comp)
		}
	}
}
