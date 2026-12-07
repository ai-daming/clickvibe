package discovery

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestScanPersistsBaseBranchMetadata(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name           string
		body           string
		wantBranch     string
		wantDiagnostic bool
	}{
		{name: "valid declaration", body: "## Goal\n- ship\n\nBase Branch: release/2.x", wantBranch: "release/2.x"},
		{name: "Git-invalid candidate deferred to execution", body: "Base Branch: release..next", wantBranch: "release..next"},
		{name: "omitted declaration", body: "## Goal\n- ship", wantBranch: ""},
		{name: "malformed declaration", body: "Base Branch release/2.x", wantBranch: "", wantDiagnostic: true},
		{name: "blank declaration", body: "Base Branch:", wantBranch: "", wantDiagnostic: true},
		{name: "duplicate declaration", body: "Base Branch: main\nBase Branch: main", wantBranch: "", wantDiagnostic: true},
		{name: "declaration in code fence ignored", body: "```\nBase Branch: main\n```", wantBranch: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := &fakeSource{listed: []Issue{{
				Repo: "ai-daming/clickvibe", Number: 338, Title: "task", State: "open",
				Body: tt.body, CreatedAt: now.Add(time.Second),
			}}}
			db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 10)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			scanner := Scanner{Source: src, Store: db, Now: func() time.Time { return now }}
			if err := scanner.Scan(t.Context(), testRepo()); err != nil {
				t.Fatalf("scan: %v", err)
			}
			tasks, _, err := db.Tasks(t.Context(), store.Filter{State: store.Queued})
			if err != nil || len(tasks) != 1 {
				t.Fatalf("queued tasks = %+v, %v", tasks, err)
			}
			got := tasks[0]
			if got.BaseBranch != tt.wantBranch {
				t.Fatalf("BaseBranch = %q, want %q", got.BaseBranch, tt.wantBranch)
			}
			if (got.BaseBranchError != "") != tt.wantDiagnostic {
				t.Fatalf("BaseBranchError = %q, want diagnostic: %v", got.BaseBranchError, tt.wantDiagnostic)
			}
			if len(src.baseCalls) != 0 || len(src.depsCalls) != 0 {
				t.Fatalf("unexpected additional source reads: %v, %v", src.baseCalls, src.depsCalls)
			}
		})
	}
}
