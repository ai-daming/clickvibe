package server

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
// sees the custom identity under "# Specialists", a custom assignment
// staffed after the Server-side prompt edit, snippet edit and custom
// identity deletion still renders exactly the frozen text and version, and
// the two different member instances of the same frozen custom identity
// (w1 before, w2 after the catalog deletion) attribute their real
// cv_board_post/cv_board_read mine traffic through one unified server-side
// profile: both archived board rows and both archived board reads carry the
// frozen identity's ID, so each alias's mine read serves both aliases'
// posts.
//
// Everything travels through the ordinary entry points: the catalog and
// snippet writes go through the real HTTP admin APIs, the Worker claims
// through node.Client, and the Team runs through node.Execute with minimal
// fake-model scripts that capture the prompts the models actually receive
// under each member's private CV_ARTIFACT_DIR.
func TestIdentityFrozenClaimDriftRealServerClaim(t *testing.T) {
	s, _, _, _ := setup(t, true)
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
		`,"snippet_ids":["` + snippetID + `"],"tools":["cv_team","cv_talk","cv_inbox","cv_board_read","cv_board_post","cv_done"]}`
	if code, body := idCall("POST", "/api/identities", identityBody); code != 200 {
		t.Fatalf("identity create: status %d body %s", code, body)
	}

	// ---- ordinary HTTP claim freezes the snapshot ----
	client := node.NewClient(httpd.URL, "exec-secret", "", filepath.Join(t.TempDir(), "claimer"))
	job, err := client.Claim(ctx, p.ClaimWork, true)
	if err != nil || job.Claim == "" {
		t.Fatalf("ordinary claim: %+v %v", job, err)
	}
	if !job.Board {
		t.Fatal("claim did not enable the board; the server was built with the board disabled")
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
	if !equalStrings(custom.Tools, []string{"cv_team", "cv_talk", "cv_inbox", "cv_board_read", "cv_board_post", "cv_done"}) {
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
	// exercises its real board tools — one cv_board_post and one
	// cv_board_read with the mine filter, whose raw MCP output it keeps in
	// its private artifacts — and only then finishes; no member waits on
	// the test. Identity never rides on the tool arguments: the session
	// binds Agent and Role itself.
	worker := writeProgressTeamModel(t, bin, "worker-frozen", fmt.Sprintf(`
save() {
  cids=$((cids+1))
  out=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data "{\"jsonrpc\":\"2.0\",\"id\":$cids,\"method\":\"tools/call\",\"params\":$1}" "$CLICKVIBE_MCP") || exit 23
  printf '%%s' "$out" > "$2" || exit 25
  case "$out" in *'"isError":true'*) echo "$out" >&2; exit 29 ;; esac
}
cat > "$CV_ARTIFACT_DIR/in.md" || exit 21
save %s "$CV_ARTIFACT_DIR/post.json" || exit 26
save %s "$CV_ARTIFACT_DIR/mine.json" || exit 27
call %s
`, shellSingleQuote(call("cv_board_post", map[string]any{"message": "unified attribution check from the frozen custom identity"})),
		shellSingleQuote(call("cv_board_read", map[string]any{"mine": true})),
		shellSingleQuote(call("cv_done", map[string]any{"summary": "frozen snapshot verified"}))))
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
			`,"snippet_ids":["`+snippetID+`"],"tools":["cv_team","cv_talk","cv_inbox","cv_board_read","cv_board_post","cv_done"]}`); code != 200 {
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
	// The second assignment must follow the background edits, the custom
	// identity deletion and the first alias's real board post: the marker
	// closes only after all three are server-side facts, never on
	// parallel timing.
	waitArchivedBoardPost(t, s.root, "w1", 30*time.Second)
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

	// ---- unified attribution across the two alias IDs ----
	// Both archived board rows attribute to the same frozen custom identity
	// — the Profile comes from the Server's unified binding over the real
	// Team profile events, never from anything the model supplied.
	w1Post := waitArchivedBoardPost(t, s.root, "w1", 30*time.Second)
	w2Post := waitArchivedBoardPost(t, s.root, "w2", 30*time.Second)
	for _, row := range []p.Post{w1Post, w2Post} {
		if row.Profile == nil || row.Profile.ID != customID || row.Profile.Name != customName {
			t.Fatalf("board row of %s attributes %+v, want the frozen identity %q/%q", row.Agent, row.Profile, customID, customName)
		}
		if row.Role != "worker" || row.Project != "demo" {
			t.Fatalf("board row of %s carries role/project %+v", row.Agent, row)
		}
	}

	// Each alias's real cv_board_read mine output is unified too: w1's read
	// (taken before w2 posted) serves only its own post, while w2's read —
	// after the custom identity is deleted from the catalog — serves both
	// aliases' posts because the Server resolves one profile ID.
	w1Mine := readArtifact(t, runtime, "w1", "mine.json")
	if !strings.Contains(w1Mine, `agent\":\"w1\"`) || strings.Contains(w1Mine, `agent\":\"w2\"`) {
		t.Fatalf("first alias's mine read must serve only its own post:\n%s", w1Mine)
	}
	w2Mine := readArtifact(t, runtime, "w2", "mine.json")
	for _, want := range []string{`agent\":\"w1\"`, `agent\":\"w2\"`} {
		if !strings.Contains(w2Mine, want) {
			t.Fatalf("second alias's mine read misses %s after the catalog deletion:\n%s", want, w2Mine)
		}
	}

	// The archived read facts agree: both mine reads attribute through the
	// unified profile, and w2's read served both posts.
	w2Read := waitArchivedBoardRead(t, s.root, "w2", 5*time.Second)
	if w2Read.Profile == nil || w2Read.Profile.ID != customID {
		t.Fatalf("archived mine read of w2 attributes %+v, want %q", w2Read.Profile, customID)
	}
	if !slices.Contains(w2Read.PostIDs, w1Post.ID) || !slices.Contains(w2Read.PostIDs, w2Post.ID) {
		t.Fatalf("w2's archived mine read served %v, want both %q and %q", w2Read.PostIDs, w1Post.ID, w2Post.ID)
	}
	w1Read := waitArchivedBoardRead(t, s.root, "w1", 5*time.Second)
	if w1Read.Profile == nil || w1Read.Profile.ID != customID {
		t.Fatalf("archived mine read of w1 attributes %+v, want %q", w1Read.Profile, customID)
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

// waitArchivedBoardPost polls the Server's board archive for one post by a
// member alias, returning the archived row once it exists.
func waitArchivedBoardPost(t *testing.T, root, agent string, limit time.Duration) p.Post {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		rows, err := entries[boardRecord](filepath.Join(root, "board"))
		if err != nil {
			t.Fatalf("board archive: %v", err)
		}
		for i := range rows {
			if rows[i].Agent == agent {
				return rows[i].Post
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no archived board post by %q within %s", agent, limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitArchivedBoardRead polls the Server's board-read archive for the mine
// read fact of one member alias.
func waitArchivedBoardRead(t *testing.T, root, agent string, limit time.Duration) p.BoardRead {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		rows, err := entries[p.BoardRead](filepath.Join(root, "board_reads"))
		if err != nil {
			t.Fatalf("board read archive: %v", err)
		}
		for i := range rows {
			if rows[i].Agent == agent && rows[i].Filter != nil && rows[i].Filter.Mine {
				return rows[i]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no archived mine read by %q within %s", agent, limit)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readArtifact returns the content of one file a fake model kept in its
// private per-member artifacts directory.
func readArtifact(t *testing.T, runtime, member, name string) string {
	t.Helper()
	return waitCapturedFile(t, runtime, filepath.Join("artifacts", member, name), 5*time.Second)
}
