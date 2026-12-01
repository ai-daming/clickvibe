package store_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func openCursorStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "cursor.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestCursorMissingIsEmpty(t *testing.T) {
	db := openCursorStore(t)
	cur, err := db.Cursor(context.Background(), "node1")
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if cur != "" {
		t.Fatalf("missing cursor = %q, want empty", cur)
	}
}

func TestSetCursorCanonicalAndRewind(t *testing.T) {
	db := openCursorStore(t)
	ctx := context.Background()
	if err := db.SetCursor(ctx, "node1", " 42 "); err != nil {
		t.Fatalf("set cursor: %v", err)
	}
	cur, err := db.Cursor(ctx, "node1")
	if err != nil {
		t.Fatalf("cursor: %v", err)
	}
	if cur != "42" {
		t.Fatalf("cursor = %q, want canonical %q", cur, "42")
	}
	// Rewinds (any smaller or different stored value) stay permitted.
	if err := db.SetCursor(ctx, "node1", "7"); err != nil {
		t.Fatalf("rewind set: %v", err)
	}
	if cur, _ = db.Cursor(ctx, "node1"); cur != "7" {
		t.Fatalf("cursor after rewind = %q, want 7", cur)
	}
}

func TestSetCursorRejectsInvalid(t *testing.T) {
	db := openCursorStore(t)
	ctx := context.Background()
	if err := db.SetCursor(ctx, "node1", "7"); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}
	for _, bad := range []string{"", "-1", "abc", "1e3", "0x10", "  "} {
		if err := db.SetCursor(ctx, "node1", bad); err == nil {
			t.Fatalf("SetCursor(%q) accepted; want error", bad)
		}
	}
	// A rejected write leaves the previous cursor intact.
	if cur, _ := db.Cursor(ctx, "node1"); cur != "7" {
		t.Fatalf("cursor after rejected writes = %q, want 7", cur)
	}
}
