package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func TestRunnerAvailabilitySeparatesCompletedDeadAndUnverified(t *testing.T) {
	now := time.Now().UTC()
	identity, err := sysproc.ProcessMarker(t.Context(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name          string
		childMarker   string
		started       time.Time
		exit          *shim.Exit
		wantAvailable bool
		wantError     bool
	}{
		{name: "valid offline exit", childMarker: "previous", started: now, exit: &shim.Exit{ExitCode: 0, FinishedAt: now}, wantAvailable: true},
		{name: "both identities gone", childMarker: "previous", started: now},
		{name: "orphan live child", childMarker: identity, started: now, wantError: true},
		{name: "missing marker", started: now, wantError: true},
		{name: "incomplete startup", wantError: true},
		{name: "incomplete exit record", childMarker: "previous", started: now, exit: &shim.Exit{}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.exit != nil {
				data, err := json.Marshal(test.exit)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "exit.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			meta := shim.Meta{Dir: dir, StartedAt: test.started, ProtocolVersion: shim.ProtocolVersion,
				ShimPID: os.Getpid(), ShimStartTime: "previous",
				ChildPID: os.Getpid(), ChildStartTime: test.childMarker}
			if have, err := runnerAvailable(t.Context(), meta); have != test.wantAvailable || (err != nil) != test.wantError {
				t.Fatalf("availability = %v, err = %v", have, err)
			}
		})
	}
}

func TestUnattachedActorsReserveOneSlotUntilTheyExit(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	identity, err := sysproc.ProcessMarker(ctx, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	meta := shim.Meta{Dir: root, ChildPID: os.Getpid(), ChildStartTime: identity}
	runners := unattachedRunners{"task": {meta, meta}}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 1 {
		t.Fatalf("held slots = %d, err = %v", used, err)
	}
	runners["task"] = []shim.Meta{{Dir: root, ShimPID: os.Getpid(), ShimStartTime: identity,
		ChildPID: os.Getpid(), ChildStartTime: "previous"}}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 1 {
		t.Fatalf("held slots while the Shim is still live = %d, err = %v", used, err)
	}
	exit, err := json.Marshal(shim.Exit{FinishedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "exit.json"), exit, 0600); err != nil {
		t.Fatal(err)
	}
	runners.refresh(ctx, db)
	if used, err := db.ActiveCount(ctx); err != nil || used != 0 {
		t.Fatalf("held slots after exit = %d, err = %v", used, err)
	}
}
