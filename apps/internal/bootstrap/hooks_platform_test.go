package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func withOverride[T any](t *testing.T, ptr *T, value T) {
	t.Helper()
	old := *ptr
	*ptr = value
	t.Cleanup(func() { *ptr = old })
}

func serverOnlyContext(root string) *Context {
	return NewContext(root, Choices{Mode: ModeNew, Services: ServiceSet{Server: true}, Hosting: HostingLocal})
}

func TestSpaceBudgetFollowsSelectedMode(t *testing.T) {
	budget, reason := spaceBudget(Choices{Mode: ModeJoin})
	if budget != JoinMinFreeSpaceBytes || budget >= MinFreeSpaceBytes {
		t.Fatalf("join budget = %d (%q), want the smaller join budget %d", budget, reason, JoinMinFreeSpaceBytes)
	}
	if reason == "" {
		t.Fatal("join budget must name what it covers")
	}
	budget, reason = spaceBudget(Choices{Mode: ModeNew, Services: ServiceSet{Runner: true}})
	if budget != MinFreeSpaceBytes || reason == "" {
		t.Fatalf("new-install budget = %d (%q), want the full budget %d with its stated scope", budget, reason, MinFreeSpaceBytes)
	}
	if !strings.Contains(reason, "reused") {
		t.Fatalf("new-install budget must state that PATH-reused tools are not counted: %q", reason)
	}
}

func TestSpaceReadyDetailStatesBudgetScope(t *testing.T) {
	root := t.TempDir()
	withOverride(t, &freeSpaceProbe, func(string) (int64, error) { return JoinMinFreeSpaceBytes + 1, nil })
	ctx := NewContext(root, Choices{Mode: ModeJoin})
	res := checkSpace(context.Background(), Request{Component: CompSpace, Context: ctx})
	if res.Status != StatusReady {
		t.Fatalf("join mode with join-budget free space = %+v, want ready", res)
	}
	if !strings.Contains(res.Detail, "Runner") {
		t.Fatalf("join ready detail must state the join budget covers only the Runner programs: %q", res.Detail)
	}
}

func TestPlatformHooksRegistration(t *testing.T) {
	hooks := PlatformHooks()
	if len(hooks) != 4 {
		t.Fatalf("PlatformHooks registered %d components, want 4", len(hooks))
	}
	for _, comp := range []Component{CompPlatform, CompRoot, CompSpace, CompIsolation} {
		hook, ok := hooks[comp]
		if !ok || hook.Check == nil {
			t.Fatalf("component %s has no Check hook", comp)
		}
	}
	if hooks[CompRoot].Prepare == nil {
		t.Fatal("root hook must provide Prepare to create a missing root")
	}
	for _, comp := range []Component{CompPlatform, CompSpace, CompIsolation} {
		if hooks[comp].Prepare != nil {
			t.Fatalf("component %s must not offer a prepare step (no privilege escalation or downgrade)", comp)
		}
	}
}

func TestCheckPlatformReportsHostOSArch(t *testing.T) {
	res := PlatformHooks()[CompPlatform].Check(context.Background(), Request{Component: CompPlatform})
	if res.Status != StatusReady || res.RecoveryHint != "" {
		t.Fatalf("platform check = %+v, want ready without recovery hint", res)
	}
	if want := runtime.GOOS + "/" + runtime.GOARCH; HostOSArch() != want {
		t.Fatalf("HostOSArch() = %q, want %q", HostOSArch(), want)
	}
	if !strings.Contains(res.Detail, HostOSArch()) {
		t.Fatalf("platform detail must name the host OS/arch %q: %q", HostOSArch(), res.Detail)
	}
}

func TestRootExistingReadyAndProbeLeavesNothing(t *testing.T) {
	root := t.TempDir()
	res := checkRoot(context.Background(), Request{Component: CompRoot, Context: serverOnlyContext(root)})
	if res.Status != StatusReady || res.RecoveryHint != "" {
		t.Fatalf("existing writable root = %+v, want ready", res)
	}
	if !strings.Contains(res.Detail, root) {
		t.Fatalf("root detail must name the root %q: %q", root, res.Detail)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("root check left files behind: %v", entries)
	}
}

func TestRootMissingPreparedThenRecognizedOnReentry(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "install-root")
	ctx := serverOnlyContext(root)
	check := checkRoot(context.Background(), Request{Component: CompRoot, Stage: StageCheck, Context: ctx})
	if check.Status != StatusMissing || check.RecoveryHint == "" {
		t.Fatalf("missing root = %+v, want missing with hint", check)
	}
	prepared := prepareRoot(context.Background(), Request{Component: CompRoot, Stage: StagePrepare, Context: ctx})
	if prepared.Status != StatusReady || prepared.RecoveryHint != "" {
		t.Fatalf("prepared root = %+v, want ready", prepared)
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		t.Fatalf("root was not created as a directory: info=%v err=%v", info, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("root prepare left residue: entries=%v err=%v", entries, err)
	}
	// Re-entry recognizes the prepared root from disk without creating more.
	again := checkRoot(context.Background(), Request{Component: CompRoot, Stage: StageCheck, Context: ctx})
	if again.Status != StatusReady {
		t.Fatalf("re-check after prepare = %+v, want ready", again)
	}
	preparedAgain := prepareRoot(context.Background(), Request{Component: CompRoot, Stage: StagePrepare, Context: ctx})
	if preparedAgain.Status != StatusReady {
		t.Fatalf("idempotent prepare = %+v, want ready", preparedAgain)
	}
}

func TestRootPrepareDoesNotCreateMissingParentChain(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "missing-parent")
	root := filepath.Join(parent, "install-root")
	res := prepareRoot(context.Background(), Request{Component: CompRoot, Stage: StagePrepare, Context: serverOnlyContext(root)})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("prepare with missing parent = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, parent) || !strings.Contains(res.RecoveryHint, parent) {
		t.Fatalf("failure must name the missing parent %q: detail=%q hint=%q", parent, res.Detail, res.RecoveryHint)
	}
	if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prepare created the unchosen parent chain: %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prepare created the root below a missing parent: %v", err)
	}
}

func TestRootExistingFileFailsWithRecovery(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(file, []byte("customer file"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := checkRoot(context.Background(), Request{Component: CompRoot, Context: serverOnlyContext(file)})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("file root = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "not a directory") || !strings.Contains(res.RecoveryHint, file) {
		t.Fatalf("file-root failure must name the condition and path: %+v", res)
	}
	prepared := prepareRoot(context.Background(), Request{Component: CompRoot, Stage: StagePrepare, Context: serverOnlyContext(file)})
	if prepared.Status != StatusFailed || prepared.RecoveryHint == "" {
		t.Fatalf("prepare over file root = %+v, want failed with hint", prepared)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "customer file" {
		t.Fatalf("prepare modified the file at the root path: %q %v", data, err)
	}
}

func TestRootUnwritableNamesPermissionRecovery(t *testing.T) {
	root := t.TempDir()
	withOverride(t, &rootWriteProbe, func(string) error { return errors.New("permission denied") })
	res := checkRoot(context.Background(), Request{Component: CompRoot, Context: serverOnlyContext(root)})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("unwritable root = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "permission denied") || !strings.Contains(res.RecoveryHint, "write permission") || !strings.Contains(res.RecoveryHint, root) {
		t.Fatalf("unwritable root must name the cause, permission and path: %+v", res)
	}
}

func TestProbeWritePreservesExistingUserFile(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, ".clickvibe-write-probe")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := probeWrite(root); err != nil {
		t.Fatalf("probeWrite: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".clickvibe-write-probe" {
		t.Fatalf("probeWrite left residue or removed the user file: %v", entries)
	}
	if data, err := os.ReadFile(existing); err != nil || string(data) != "keep" {
		t.Fatalf("probeWrite changed the user file: %q %v", data, err)
	}
}

func TestSpaceSufficientReportsActualFree(t *testing.T) {
	root := filepath.Join(t.TempDir(), "install-root")
	const free = int64(5) << 30
	withOverride(t, &freeSpaceProbe, func(string) (int64, error) { return free, nil })
	res := checkSpace(context.Background(), Request{Component: CompSpace, Context: serverOnlyContext(root)})
	if res.Status != StatusReady || res.RecoveryHint != "" {
		t.Fatalf("sufficient space = %+v, want ready", res)
	}
	for _, want := range []string{"5.0 GiB", root, "2.0 GiB"} {
		if !strings.Contains(res.Detail, want) {
			t.Fatalf("space detail missing %q: %q", want, res.Detail)
		}
	}
}

func TestSpaceBelowRequirementNamesVolumeAndAction(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "install-root")
	const free = int64(1) << 29 // 0.5 GiB
	withOverride(t, &freeSpaceProbe, func(string) (int64, error) { return free, nil })
	res := checkSpace(context.Background(), Request{Component: CompSpace, Context: serverOnlyContext(root)})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("low space = %+v, want failed with hint", res)
	}
	for _, want := range []string{"0.5 GiB", "2.0 GiB", base, root} {
		if !strings.Contains(res.Detail, want) {
			t.Fatalf("low-space detail missing %q: %q", want, res.Detail)
		}
	}
	if !strings.Contains(res.RecoveryHint, base) || !strings.Contains(res.RecoveryHint, "free") || !strings.Contains(res.RecoveryHint, "another") {
		t.Fatalf("low-space hint must name the volume and the two actions: %q", res.RecoveryHint)
	}
}

func TestSpaceReadFailureNamesCauseAndRecovery(t *testing.T) {
	root := t.TempDir()
	withOverride(t, &freeSpaceProbe, func(string) (int64, error) { return 0, errors.New("statfs denied") })
	res := checkSpace(context.Background(), Request{Component: CompSpace, Context: serverOnlyContext(root)})
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("space read failure = %+v, want failed with hint", res)
	}
	if !strings.Contains(res.Detail, "statfs denied") || !strings.Contains(res.RecoveryHint, root) {
		t.Fatalf("space read failure must keep the cause and path: %+v", res)
	}
}

func TestNearestExistingDirSkipsFileAndMissingTail(t *testing.T) {
	base := t.TempDir()
	if got := nearestExistingDir(filepath.Join(base, "missing", "deeper")); got != filepath.Clean(base) {
		t.Fatalf("nearestExistingDir(missing tail) = %q, want %q", got, base)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := nearestExistingDir(file); got != filepath.Clean(base) {
		t.Fatalf("nearestExistingDir(file) = %q, want its parent %q", got, base)
	}
	if got := nearestExistingDir(base); got != filepath.Clean(base) {
		t.Fatalf("nearestExistingDir(existing dir) = %q, want %q", got, base)
	}
}

func TestSpaceRealVolumeMatchesDirectFreeSpace(t *testing.T) {
	root := t.TempDir()
	free, err := freeSpace(root)
	if err != nil {
		t.Fatalf("freeSpace on existing temp dir %s: %v", root, err)
	}
	res := checkSpace(context.Background(), Request{Component: CompSpace, Context: serverOnlyContext(root)})
	if !strings.Contains(res.Detail, root) {
		t.Fatalf("space check detail must name the root %q: %q", root, res.Detail)
	}
	if !strings.Contains(res.Detail, "GiB free on the volume of") {
		t.Fatalf("space check detail must report the concrete free space: %q", res.Detail)
	}
	if free >= MinFreeSpaceBytes {
		if res.Status != StatusReady || res.RecoveryHint != "" {
			t.Fatalf("free space %d >= %d but check = %+v, want ready", free, MinFreeSpaceBytes, res)
		}
		if !strings.Contains(res.Detail, "at least the required") {
			t.Fatalf("ready space detail must name the requirement: %q", res.Detail)
		}
		return
	}
	if res.Status != StatusFailed || res.RecoveryHint == "" {
		t.Fatalf("free space %d < %d but check = %+v, want failed with hint", free, MinFreeSpaceBytes, res)
	}
	if !strings.Contains(res.Detail, "below the required") || !strings.Contains(res.RecoveryHint, "free") {
		t.Fatalf("low-space result must name actual, required and recovery: %+v", res)
	}
}

func TestPlatformHooksRunWithInjectedSpaceForServerOnly(t *testing.T) {
	root := t.TempDir()
	withOverride(t, &freeSpaceProbe, func(string) (int64, error) { return MinFreeSpaceBytes + 1, nil })
	ctx := serverOnlyContext(root)
	results := PlatformHooks().Run(context.Background(), RunRequest{Context: ctx, Stage: StageCheck})
	byComp := map[Component]CheckResult{}
	for _, r := range results {
		byComp[r.Component] = r
	}
	for _, comp := range []Component{CompPlatform, CompRoot, CompSpace} {
		if byComp[comp].Status != StatusReady {
			t.Fatalf("server-only %s = %+v, want ready", comp, byComp[comp])
		}
	}
	if byComp[CompIsolation].Status != StatusNotApplicable {
		t.Fatalf("server-only isolation = %+v, want n/a", byComp[CompIsolation])
	}
	if byComp[CompGit].Status != StatusNotImplemented {
		t.Fatalf("git not supplied by PlatformHooks = %+v, want unimplemented", byComp[CompGit])
	}
}
