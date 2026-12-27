package connector

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// newFSRefHub builds a hub over a fresh engine without starting the drain
// loop (socket chat), so the store stays under the test's control.
func newFSRefHub(t *testing.T, dataDir string) (*feishuHub, *Engine) {
	t.Helper()
	ft := newFeishuTest(t, "", nil)
	ft.eng.mu.Lock()
	cfg := ft.eng.cfg
	ft.eng.mu.Unlock()
	cfg.DataDir = dataDir
	cfg.Feishu.socketChat = "oc-ref"
	if dataDir != "" {
		// A fresh engine over the real data directory: the store persists
		// connector-state.json there.
		eng, err := newEngine(ft.desk, cfg)
		if err != nil {
			t.Fatalf("newEngine: %v", err)
		}
		ft.eng = eng
	}
	return newFeishuHub(ft.eng, cfg.Feishu), ft.eng
}

func fsRefGroupJob(appID, project, chat, root, sender, msgID string) fsJob {
	return fsJob{AppID: appID, Project: project, Chat: chat, Root: root,
		Who:  "feishu:group:" + chat + ":" + root + ":" + sender,
		Kind: fsChatGrp, MsgID: msgID, User: sender,
		Text: "引用这条"}
}

// Group refs resolve for every sender inside the same topic (public), and
// never across bot, project, chat or topic; an empty topic root never
// widens the match.
func TestFSRefRecordResolveGroup(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	orig := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_in")
	if err := hub.recordFSRef(orig.ref()); err != nil {
		t.Fatalf("recordFSRef: %v", err)
	}
	if got, ok := hub.resolveFSRef(orig, "om_in"); !ok || got.MsgID != "om_in" || got.Text != orig.Text {
		t.Fatalf("same-scope resolve failed: %+v ok=%v", got, ok)
	}
	// A different sender in the same topic resolves the public reference.
	otherSender := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_b", "om_q")
	if _, ok := hub.resolveFSRef(otherSender, "om_in"); !ok {
		t.Fatal("same-topic different sender must resolve a public group ref")
	}
	for name, job := range map[string]fsJob{
		"other bot":     fsRefGroupJob("cli_b", "demo", "oc_g", "om_root", "ou_a", "om_q"),
		"other project": fsRefGroupJob("cli_a", "other", "oc_g", "om_root", "ou_a", "om_q"),
		"other chat":    fsRefGroupJob("cli_a", "demo", "oc_h", "om_root", "ou_a", "om_q"),
		"other topic":   fsRefGroupJob("cli_a", "demo", "oc_g", "om_root2", "ou_a", "om_q"),
		"empty root":    fsRefGroupJob("cli_a", "demo", "oc_g", "", "ou_a", "om_q"),
	} {
		if _, ok := hub.resolveFSRef(job, "om_in"); ok {
			t.Fatalf("%s must not resolve the ref", name)
		}
	}
	if _, ok := hub.resolveFSRef(orig, "om_unknown"); ok {
		t.Fatal("unknown message id must resolve as absent")
	}
}

// A p2p ref resolves only for the same real sender identity, but under any
// later message root of the same chat — the private discussion continues.
func TestFSRefRecordResolveP2P(t *testing.T) {
	hub, _ := newFSRefHub(t, "")
	job := fsJob{AppID: "cli_a", Project: "demo", Chat: "oc_p",
		Who: "feishu:p2p:oc_p:ou_a", Kind: fsChatP2P,
		MsgID: "om_p1", User: "ou_a", Text: "换方案"}
	if err := hub.recordFSRef(job.ref()); err != nil {
		t.Fatalf("recordFSRef: %v", err)
	}
	// Same sender, later turn under a different message root: resolves.
	next := job
	next.MsgID = "om_p2"
	next.Root = "om_later"
	if _, ok := hub.resolveFSRef(next, "om_p1"); !ok {
		t.Fatal("p2p same sender must resolve across message roots")
	}
	// A different sender identity must not resolve the private ref.
	stranger := job
	stranger.User = "ou_b"
	stranger.Who = "feishu:p2p:oc_p:ou_b"
	if _, ok := hub.resolveFSRef(stranger, "om_p1"); ok {
		t.Fatal("p2p ref must stay isolated per real sender")
	}
	// An empty identity is unprovable: never relaxed.
	anonymous := job
	anonymous.Who = ""
	if _, ok := hub.resolveFSRef(anonymous, "om_p1"); ok {
		t.Fatal("empty p2p identity must not resolve")
	}
}

// A ref without a provable bot/chat/message scope is rejected, never
// recorded on trust.
func TestFSRefRecordRejectsEmptyScope(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	for _, ref := range []fsRef{
		{},
		{MsgID: "om_x", Kind: fsRefUser}, // no bot/chat
		{AppID: "cli_a", MsgID: "om_x", Kind: fsRefUser}, // no chat
		{AppID: "cli_a", Chat: "oc_g", Kind: fsRefUser},  // no msg id
		{AppID: "cli_a", Chat: "oc_g", MsgID: "om_x"},    // no kind
	} {
		if err := hub.recordFSRef(ref); err == nil {
			t.Fatalf("empty-scope ref must be rejected: %+v", ref)
		}
	}
	eng.mu.Lock()
	n := len(eng.st.st.Refs)
	eng.mu.Unlock()
	if n != 0 {
		t.Fatalf("rejected refs must not be stored, got %d", n)
	}
}

// Re-recording the same message upserts; the ledger stays bounded by
// dropping its oldest entries.
func TestFSRefRecordUpsertAndCap(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	job := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_in")
	if err := hub.recordFSRef(job.ref()); err != nil {
		t.Fatalf("recordFSRef: %v", err)
	}
	updated := job.ref()
	updated.Text = "修正后的文本"
	if err := hub.recordFSRef(updated); err != nil {
		t.Fatalf("re-record: %v", err)
	}
	eng.mu.Lock()
	n := len(eng.st.st.Refs)
	eng.mu.Unlock()
	if n != 1 {
		t.Fatalf("same message must upsert in place, got %d entries", n)
	}
	if got, _ := hub.resolveFSRef(job, "om_in"); got.Text != updated.Text {
		t.Fatalf("upsert must replace the stored ref: %+v", got)
	}
	for i := 0; i < maxFSRefs+50; i++ {
		j := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", fmt.Sprintf("om_%d", i))
		if err := hub.recordFSRef(j.ref()); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	eng.mu.Lock()
	n = len(eng.st.st.Refs)
	eng.mu.Unlock()
	if n != maxFSRefs {
		t.Fatalf("ledger must stay bounded at %d, got %d", maxFSRefs, n)
	}
	if _, ok := hub.resolveFSRef(job, "om_in"); ok {
		t.Fatal("evicted oldest entry must resolve as absent")
	}
	kept := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a",
		fmt.Sprintf("om_%d", maxFSRefs+49))
	if _, ok := hub.resolveFSRef(kept, kept.MsgID); !ok {
		t.Fatal("newest entry must survive the cap")
	}
}

// Concurrent record and resolve are serialized by eng.mu: no lost entry,
// no torn read (run with -race).
func TestFSRefConcurrentRecordResolve(t *testing.T) {
	hub, eng := newFSRefHub(t, "")
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			j := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a",
				fmt.Sprintf("om_c%d", i))
			if err := hub.recordFSRef(j.ref()); err != nil {
				errs <- err
			}
		}(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			hub.resolveFSRef(fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_b", "om_probe"), "om_probe")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent record: %v", err)
	}
	eng.mu.Lock()
	n := len(eng.st.st.Refs)
	eng.mu.Unlock()
	if n != 32 {
		t.Fatalf("all concurrent records must land, got %d", n)
	}
}

// A recorded ref survives a real restart: a new engine over the same data
// directory resolves it, and concurrent callers never see uncommitted state.
func TestFSRefPersistRestart(t *testing.T) {
	dir := t.TempDir()
	hub, _ := newFSRefHub(t, dir)
	orig := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_in")
	if err := hub.recordFSRef(orig.ref()); err != nil {
		t.Fatalf("recordFSRef: %v", err)
	}
	// The state file already carries the ref before any restart.
	raw, err := os.ReadFile(filepath.Join(dir, "connector-state.json"))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if !containsJSON(string(raw), `"msg_id":"om_in"`) {
		t.Fatalf("ref not persisted: %s", raw)
	}
	hub2, _ := newFSRefHub(t, dir)
	if got, ok := hub2.resolveFSRef(orig, "om_in"); !ok || got.MsgID != "om_in" {
		t.Fatalf("ref must survive restart, got %+v ok=%v", got, ok)
	}
}

// Old state files carry no refs field: they load unchanged and resolve no
// references, without failing startup.
func TestFSRefLegacyStateCompat(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"convs":{},"feishu":{},"creates":{},"events":{}}`
	if err := os.WriteFile(filepath.Join(dir, "connector-state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	hub, _ := newFSRefHub(t, dir)
	job := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_any")
	if _, ok := hub.resolveFSRef(job, "om_any"); ok {
		t.Fatal("legacy state must resolve no refs")
	}
	// Recording into a legacy state still works.
	if err := hub.recordFSRef(job.ref()); err != nil {
		t.Fatalf("record into legacy state: %v", err)
	}
	if _, ok := hub.resolveFSRef(job, "om_any"); !ok {
		t.Fatal("recorded ref must resolve after legacy load")
	}
}

func containsJSON(s, sub string) bool {
	return strings.Contains(s, sub)
}

// A failed save must roll the whole mutation back: the in-memory ledger,
// the cap trim and the upsert all return to the pre-call state, and the
// ref then resolves as absent — no ref survives only in memory.
func TestFSRefSaveFailureRollsBackMemory(t *testing.T) {
	dir := t.TempDir()
	hub, eng := newFSRefHub(t, dir)
	kept := fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_kept")
	if err := hub.recordFSRef(kept.ref()); err != nil {
		t.Fatalf("seed record: %v", err)
	}
	// Break persistence: point the store at a directory path, so the
	// atomic save cannot write its target.
	eng.mu.Lock()
	broken := t.TempDir()
	eng.st.path = filepath.Join(broken, "blocker")
	if err := os.Mkdir(eng.st.path, 0o700); err != nil {
		t.Fatalf("mkdir blocker: %v", err)
	}
	snapshot := append([]fsRef(nil), eng.st.st.Refs...)
	eng.mu.Unlock()

	// New append fails: error returned, memory exactly as before.
	if err := hub.recordFSRef(fsRefGroupJob("cli_a", "demo", "oc_g", "om_root", "ou_a", "om_new").ref()); err == nil {
		t.Fatal("broken save must report failure")
	}
	// Upsert fails: old stored ref stays intact.
	if err := hub.recordFSRef(func() fsRef {
		r := kept.ref()
		r.Text = "落盘失败仍写入的文本"
		return r
	}()); err == nil {
		t.Fatal("broken upsert save must report failure")
	}
	eng.mu.Lock()
	now := append([]fsRef(nil), eng.st.st.Refs...)
	eng.mu.Unlock()
	if len(now) != len(snapshot) {
		t.Fatalf("failed save must not change ledger size: %d -> %d", len(snapshot), len(now))
	}
	for i := range snapshot {
		if now[i] != snapshot[i] {
			t.Fatalf("failed save mutated entry %d: %+v -> %+v", i, snapshot[i], now[i])
		}
	}
	if got, _ := hub.resolveFSRef(kept, "om_kept"); got.Text != kept.Text {
		t.Fatalf("old ref must survive a failed upsert: %+v", got)
	}
	if _, ok := hub.resolveFSRef(kept, "om_new"); ok {
		t.Fatal("failed append must resolve as absent")
	}
	if _, ok := hub.resolveFSRef(kept, "om_kept"); !ok {
		t.Fatal("previously persisted ref must still resolve")
	}
}
