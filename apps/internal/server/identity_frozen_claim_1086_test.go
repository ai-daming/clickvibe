package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// TestIdentityFrozenClaimDriftRealServerClaim (#1086) closes the loop the
// issue names: the real Server freezes the project's effective identities —
// including a custom identity whose layer-2 prompt and mounted canonical
// snippet are already expanded — into the Job snapshot at claim time, the
// real Team consumes that snapshot over an ordinary HTTP claim, the Lead
// sees the custom identity under "# Specialists", and a custom assignment
// staffed after the Server-side prompt edit, snippet edit and custom
// identity deletion still renders exactly the frozen text and version.
//
// Everything travels through the ordinary entry points: the catalog and
// snippet writes go through the real HTTP admin APIs, the Worker claims
// through node.Client, and the Team runs through node.Execute with minimal
// fake-model scripts that capture the prompts the models actually receive
// under each member's private CV_ARTIFACT_DIR.
func TestIdentityFrozenClaimDriftRealServerClaim(t *testing.T) {
	s, _, _, _ := setup(t, false)
	bin := progressTeamModelBin(t)
	h := acc639Handler(t, s)
	httpd := httptest.NewServer(h)
	defer httpd.Close()
	ctx := t.Context()

	const (
		customID    = "frozen-check"
		customName  = "冻结验收员"
		customDesc  = "冻结验收专用身份"
		snippetID   = "frozen-acceptance-note"
		promptV1    = "FROZEN_PROMPT_V1 只依据快照原文判断。"
		snippetV1   = "FROZEN_SNIPPET_V1 原始片段全文。"
		promptV2    = "FROZEN_PROMPT_V2 后台改写后的提示词。"
		snippetV2   = "FROZEN_SNIPPET_V2 后台改写后的片段全文。"
		workerTask1 = "first frozen check"
		workerTask2 = "second frozen check after background edits"
	)

	idCall := func(method, target, body string) (int, string) {
		t.Helper()
		rec := acc639Do(t, h, method, target, body, true)
		return rec.Code, rec.Body.String()
	}

	// ---- seed the catalog over the real admin APIs ----
	if code, body := idCall("POST", "/api/snippets",
		`{"id":"`+snippetID+`","name":"冻结验收片段","body":`+jsonString(snippetV1)+`}`); code != 200 {
		t.Fatalf("snippet create: status %d body %s", code, body)
	}
	identityBody := `{"id":"` + customID + `","name":"` + customName + `","description":"` + customDesc +
		`","role":"worker","prompt":` + jsonString(promptV1) +
		`,"snippet_ids":["` + snippetID + `"],"tools":["cv_team","cv_talk","cv_inbox","cv_done"]}`
	if code, body := idCall("POST", "/api/identities", identityBody); code != 200 {
		t.Fatalf("identity create: status %d body %s", code, body)
	}

	// ---- ordinary HTTP claim freezes the snapshot ----
	client := node.NewClient(httpd.URL, "exec-secret", "", filepath.Join(t.TempDir(), "claimer"))
	job, err := client.Claim(ctx, p.ClaimWork, true)
	if err != nil || job.Claim == "" {
		t.Fatalf("ordinary claim: %+v %v", job, err)
	}
	snap := job.IdentitySnapshot
	if snap == nil {
		t.Fatal("claim carried no IdentitySnapshot; the Server did not freeze the resolved identities at claim time")
	}
	if snap.Version == "" || snap.Version != p.SnapshotDigest(*snap) {
		t.Fatalf("snapshot version = %q, want the exact content digest %q", snap.Version, p.SnapshotDigest(*snap))
	}
	var custom *p.FrozenIdentity
	for i := range snap.Identities {
		if snap.Identities[i].ID == customID {
			custom = &snap.Identities[i]
		}
	}
	if custom == nil {
		t.Fatalf("snapshot identities %v miss the custom identity %q", snap.Identities, customID)
	}
	if custom.Role != p.IdentityRoleWorker || custom.Name != customName || custom.Description != customDesc {
		t.Fatalf("frozen custom identity = %+v", custom)
	}
	for _, want := range []string{promptV1, snippetV1} {
		if !strings.Contains(custom.Prompt, want) {
			t.Fatalf("frozen layer-2 prompt misses %q:\n%s", want, custom.Prompt)
		}
	}
	if !equalStrings(custom.Tools, []string{"cv_team", "cv_talk", "cv_inbox", "cv_done"}) {
		t.Fatalf("frozen narrowed tools = %v", custom.Tools)
	}
	for _, base := range p.BaseIdentityIDs {
		found := false
		for _, id := range snap.Identities {
			if id.ID == base {
				found = true
			}
		}
		if !found {
			t.Fatalf("snapshot misses base identity %q", base)
		}
	}

	// ---- run the real Team with fake models that capture their prompts ----
	marker := filepath.Join(bin, "background-edits.done")
	call := func(name string, args map[string]any) string {
		t.Helper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	assign := func(id, task string) string {
		return call("cv_assign", map[string]any{
			"assignments": []map[string]any{{"id": id, "task": task, "specialist": customID}},
		})
	}
	lead := writeProgressTeamModel(t, bin, "lead-frozen", fmt.Sprintf(`
capture() { cat > "$CV_ARTIFACT_DIR/lead-$n.md" || exit 21; }
capture
if [ "$n" = 1 ]; then
  call %s
elif [ "$n" = 2 ]; then
  call %s
elif [ "$n" = 3 ]; then
  # The second assignment itself must follow the background edits and the
  # custom identity deletion: wait for the marker the test writes only
  # after both landed, never on parallel timing.
  i=0
  while [ ! -f %s ]; do
    i=$((i+1))
    [ "$i" -gt 300 ] && exit 31
    sleep 0.2
  done
  call %s
else
  call %s
fi
`, shellSingleQuote(call("cv_team", map[string]any{})),
		shellSingleQuote(assign("w1", workerTask1)),
		shellSingleQuote(marker),
		shellSingleQuote(assign("w2", workerTask2)),
		shellSingleQuote(call("cv_no_changes", map[string]any{"summary": "frozen checks finished"}))))
	// Each custom worker captures the prompt it actually receives, then
	// finishes immediately; no member waits on the test.
	worker := writeProgressTeamModel(t, bin, "worker-frozen", fmt.Sprintf(`
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
call %s
`, shellSingleQuote(call("cv_done", map[string]any{"summary": "frozen snapshot verified"}))))
	models := p.Models{
		Lead: []string{lead}, Worker: []string{worker}, Reviewer: []string{"/bin/true"},
		MaxWorkers: 2, TimeoutSeconds: 90,
	}
	runtime := filepath.Join(t.TempDir(), "runner")
	if err := os.MkdirAll(runtime, 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- node.Execute(ctx, node.Config{Server: httpd.URL, Runtime: runtime, Models: models}, "exec-secret", job, team.Dispatch)
	}()

	// ---- after the first worker captured its prompt, rewrite the catalog ----
	w1Prompt := waitCapturedPrompt(t, runtime, "w1", 90*time.Second)
	if !strings.Contains(w1Prompt, "## Specialist Guidance") || !strings.Contains(w1Prompt, promptV1) {
		t.Fatalf("first custom worker prompt misses the frozen guidance:\n%s", w1Prompt)
	}
	w1Version := specialistVersion(t, w1Prompt)
	if w1Version == "" {
		t.Fatalf("first custom worker prompt has no specialist version line:\n%s", w1Prompt)
	}
	if code, body := idCall("PUT", "/api/identities/"+customID,
		`{"id":"`+customID+`","name":"`+customName+`","role":"worker","prompt":`+jsonString(promptV2)+
			`,"snippet_ids":["`+snippetID+`"],"tools":["cv_team","cv_talk","cv_inbox","cv_done"]}`); code != 200 {
		t.Fatalf("identity prompt edit: status %d body %s", code, body)
	}
	if code, body := idCall("PUT", "/api/snippets/"+snippetID,
		`{"name":"冻结验收片段","body":`+jsonString(snippetV2)+`}`); code != 200 {
		t.Fatalf("snippet body edit: status %d body %s", code, body)
	}
	if code, body := idCall("DELETE", "/api/identities/"+customID, ""); code != 200 {
		t.Fatalf("custom identity delete: status %d body %s", code, body)
	}
	if code, body := idCall("DELETE", "/api/snippets/"+snippetID, ""); code != 200 {
		t.Fatalf("snippet delete: status %d body %s", code, body)
	}
	closeMarker(t, marker)

	// ---- the run must finish cleanly and the second instance stays frozen ----
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Team run failed: %v", err)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("Team run did not finish within 120s")
	}

	w2Prompt := waitCapturedPrompt(t, runtime, "w2", 5*time.Second)
	if strings.Contains(w2Prompt, promptV2) || strings.Contains(w2Prompt, snippetV2) {
		t.Fatalf("second custom worker prompt drifted to edited text:\n%s", w2Prompt)
	}
	for _, want := range []string{promptV1, snippetV1} {
		if !strings.Contains(w2Prompt, want) {
			t.Fatalf("second custom worker prompt misses the frozen text %q:\n%s", want, w2Prompt)
		}
	}
	if got := specialistVersion(t, w2Prompt); got != w1Version {
		t.Fatalf("specialist version drifted across the background edits: %q then %q", w1Version, got)
	}

	// The Lead's staffing prompt lists the custom identity under # Specialists.
	leadPrompt := waitCapturedLeadPrompt(t, runtime, 5*time.Second)
	for _, want := range []string{"# Specialists", customID, customName, customDesc} {
		if !strings.Contains(leadPrompt, want) {
			t.Fatalf("lead prompt misses %q:\n%s", want, leadPrompt)
		}
	}
}

func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// waitCapturedPrompt polls the Runner runtime tree for the captured prompt
// file of one member: each fake model writes its stdin under its private
// per-member artifacts directory.
func waitCapturedPrompt(t *testing.T, runtime, member string, limit time.Duration) string {
	t.Helper()
	return waitCapturedFile(t, runtime, filepath.Join("artifacts", member, "in.md"), limit)
}

func waitCapturedLeadPrompt(t *testing.T, runtime string, limit time.Duration) string {
	t.Helper()
	return waitCapturedFile(t, runtime, filepath.Join("artifacts", "lead", "lead-1.md"), limit)
}

func waitCapturedFile(t *testing.T, runtime, rel string, limit time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		var found string
		_ = filepath.WalkDir(runtime, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, rel) {
				found = path
			}
			return nil
		})
		if found != "" {
			b, readErr := os.ReadFile(found)
			if readErr == nil && len(strings.TrimSpace(string(b))) > 0 {
				return string(b)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no captured prompt at *%s under %s within %s", rel, runtime, limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// specialistVersion extracts the specialist definition's content hash from
// the actual prompt text the Team renders (team/specialist.go section):
// "(ID <id>, version <hash>)" — not the archived profile event's wording.
func specialistVersion(t *testing.T, prompt string) string {
	t.Helper()
	m := regexp.MustCompile(`\(ID ` + regexp.QuoteMeta("frozen-check") + `, version ([0-9a-f]{16})\)`)
	got := m.FindStringSubmatch(prompt)
	if len(got) < 2 {
		return ""
	}
	return got[1]
}

func closeMarker(t *testing.T, marker string) {
	t.Helper()
	if err := os.WriteFile(marker, []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
}
