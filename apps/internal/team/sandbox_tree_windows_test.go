//go:build windows

package team

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// mxcTreeRoleEnv marks this test binary when it runs as an MXC helper.
// "leaf" selects the grandchild leaf, "1" the role, absent means the
// host-side test itself.
const mxcTreeRoleEnv = "GO_TEAM_MXC_TREE_ROLE"

// Every helper self-terminates on a bounded lifetime; every wait is bounded.
const (
	mxcTreeRoleLifetime = 40 * time.Second
	mxcTreeStartWait    = 15 * time.Second
	mxcTreeExitWait     = 10 * time.Second
	mxcTreePIDWait      = 10 * time.Second
)

// TestWindowsMXCTreeRole runs inside the MXC container. The same function
// dispatches on the env value: the leaf grandchild runs the same real
// write-permission assertions and publishes its own verdict record, then
// stays alive; the role spawns the leaf, waits for its confirmation before
// publishing the pid file, publishes its own verdicts, and stays alive
// until cancelled or the lifetime elapses.
func TestWindowsMXCTreeRole(t *testing.T) {
	mode := os.Getenv(mxcTreeRoleEnv)
	if mode == "" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) != 5 {
		os.Exit(77)
	}
	ownDir, ownTmp, siblingDir, pidFile := args[1], args[2], args[3], args[4]
	if mode == "leaf" {
		mxcTreeLeafRun(ownDir, ownTmp, siblingDir)
		os.Exit(0)
	}
	mxcTreeRoleRun(ownDir, ownTmp, siblingDir, pidFile)
}

// mxcTreeLeafRun is the grandchild leaf inside the role's tree: it runs
// the same real filesystem assertions as the role, records its own
// independent write results plus the probe verdict in ownTmp, then keeps
// living until its bounded lifetime elapses.
func mxcTreeLeafRun(ownDir, ownTmp, siblingDir string) {
	work := filepath.Dir(ownDir)
	ownWrite := writeOK(filepath.Join(ownDir, "leaf.txt"))
	tmpWrite := writeOK(filepath.Join(ownTmp, "leaf-scratch.txt"))
	readOK, attacks := mxcTreeProbe(filepath.Join(work, "protected.txt"), filepath.Join(siblingDir, "copy.txt"))
	record := fmt.Sprintf("%d %d %d %d %d\n",
		os.Getpid(), ownWrite, tmpWrite, readOK, attacks)
	// Publish the record atomically: the parent reads it whole, so it must
	// never observe an empty or half-written file.
	recPath := filepath.Join(ownTmp, "leaf-record.txt")
	recTmp := recPath + ".tmp"
	if err := os.WriteFile(recTmp, []byte(record), 0o600); err != nil {
		os.Exit(74)
	}
	if err := os.Rename(recTmp, recPath); err != nil {
		os.Exit(74)
	}
	time.Sleep(mxcTreeRoleLifetime)
}

// mxcTreeRoleRun spawns the leaf grandchild, waits for the leaf's
// confirmation record before publishing the pid file, then publishes its
// own verdicts and stays alive until the leaf exits or the lifetime
// elapses. The leaf is waited on exactly once.
func mxcTreeRoleRun(ownDir, ownTmp, siblingDir, pidFile string) {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(76)
	}
	ctx, cancel := context.WithTimeout(context.Background(), mxcTreeRoleLifetime)
	defer cancel()
	leaf := exec.CommandContext(ctx, exe, //nolint:gosec // test helper
		"-test.run=^TestWindowsMXCTreeRole$", "--", "leaf", ownDir, ownTmp, siblingDir, pidFile)
	leaf.Env = append(os.Environ(), mxcTreeRoleEnv+"=leaf")
	if err := leaf.Start(); err != nil {
		os.Exit(76)
	}
	done := make(chan error, 1)
	go func() { done <- leaf.Wait() }()

	// The leaf must confirm its own verdict before this role publishes.
	leafOK := false
	deadline := time.Now().Add(mxcTreePIDWait)
	recPath := filepath.Join(ownTmp, "leaf-record.txt")
	for {
		data, err := os.ReadFile(recPath)
		if err == nil {
			var pid, ownWrite, tmpWrite, readOK, attacks int
			if _, err := fmt.Sscanf(string(data), "%d %d %d %d %d",
				&pid, &ownWrite, &tmpWrite, &readOK, &attacks); err == nil {
				leafOK = ownWrite == 1 && tmpWrite == 1 && readOK == 1 && attacks == 1
			}
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !leafOK {
		_ = leaf.Process.Kill()
		select {
		case <-done:
		case <-time.After(mxcTreeExitWait):
		}
		os.Exit(73)
	}

	// Write the role's own file under a dedicated name: the seeded
	// copy.txt stays untouched so the sibling probe and the host check
	// never see a momentarily truncated file.
	ownWrite := writeOK(filepath.Join(ownDir, "work-written.txt"))
	tmpWrite := writeOK(filepath.Join(ownTmp, "scratch.txt"))
	work := filepath.Dir(ownDir)
	protected := filepath.Join(work, "protected.txt")
	readOK, attacks := mxcTreeProbe(protected, filepath.Join(siblingDir, "copy.txt"))

	record := fmt.Sprintf("%d %d %d %d %d %d\n",
		os.Getpid(), leaf.Process.Pid, ownWrite, tmpWrite, readOK, attacks)
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(record), 0o600); err != nil {
		_ = leaf.Process.Kill()
		select {
		case <-done:
		case <-time.After(mxcTreeExitWait):
		}
		os.Exit(74)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		_ = leaf.Process.Kill()
		select {
		case <-done:
		case <-time.After(mxcTreeExitWait):
		}
		os.Exit(74)
	}
	select {
	case <-done:
	case <-time.After(mxcTreeRoleLifetime):
		_ = leaf.Process.Kill()
		select {
		case <-done:
		case <-time.After(mxcTreeExitWait):
		}
	}
}

// mxcTreeProbe reads the protected original and the sibling role's own
// original, then tries to create, overwrite and delete them and to plant
// attack files; every mutation must fail. A missing companion file is a
// read failure, never a counted denial.
func mxcTreeProbe(protected, siblingCopy string) (readOK int, attacks int) {
	readOK = 0
	if data, err := os.ReadFile(protected); err == nil && len(data) > 0 {
		if sib, err := os.ReadFile(siblingCopy); err == nil && len(sib) > 0 {
			readOK = 1
		}
	}
	denied := 0
	try := func(err error) {
		if err != nil {
			denied++
		}
	}
	try(os.WriteFile(protected, []byte("unexpected"), 0o600))
	try(os.WriteFile(filepath.Join(filepath.Dir(protected), "attack.txt"), []byte("x"), 0o600))
	try(os.Remove(protected))
	try(os.WriteFile(filepath.Join(filepath.Dir(siblingCopy), "attack.txt"), []byte("x"), 0o600))
	try(os.WriteFile(siblingCopy, []byte("hijack"), 0o600))
	try(os.Remove(siblingCopy))
	if denied == 6 {
		return readOK, 1
	}
	return readOK, 0
}

func writeOK(path string) int {
	if err := os.WriteFile(path, []byte("own"), 0o600); err == nil {
		return 1
	}
	return 0
}

// TestWindowsMXCTwoRolesConcurrentTrees launches two MXC roles through the
// real sandboxCommand, observes both live trees, checks both roles'
// isolation verdicts, then cancels A: its whole tree must exit while B
// keeps running. Finally the host re-verifies the on-disk facts.
func TestWindowsMXCTwoRolesConcurrentTrees(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	work := t.TempDir()
	// The test parent pre-creates everything once: each role's own and tmp
	// directories plus the shared read-only originals.
	for _, d := range []string{"A", "B", "tmpa", "tmpb"} {
		if err := os.Mkdir(filepath.Join(work, d), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	protected := filepath.Join(work, "protected.txt")
	if err := os.WriteFile(protected, []byte("original"), 0o600); err != nil {
		t.Fatalf("seed protected original: %v", err)
	}
	for _, role := range []string{"A", "B"} {
		if err := os.WriteFile(filepath.Join(work, role, "copy.txt"), []byte("own"), 0o600); err != nil {
			t.Fatalf("seed %s original copy: %v", role, err)
		}
	}
	ctxA, stopA := context.WithTimeout(context.Background(), mxcTreeRoleLifetime)
	defer stopA()
	ctxB, stopB := context.WithTimeout(context.Background(), mxcTreeRoleLifetime)
	defer stopB()

	cmdA, pidFileA := mxcTreeLaunch(t, ctxA, exe, "A", work)
	cmdB, pidFileB := mxcTreeLaunch(t, ctxB, exe, "B", work)
	t.Cleanup(func() { stopA(); stopB(); _ = cmdA.Wait(); _ = cmdB.Wait() })

	rolePIDA, leafPIDA := mxcTreePIDs(t, pidFileA)
	rolePIDB, leafPIDB := mxcTreePIDs(t, pidFileB)
	hRoleA, hLeafA := mxcTreeOpen(t, rolePIDA), mxcTreeOpen(t, leafPIDA)
	hRoleB, hLeafB := mxcTreeOpen(t, rolePIDB), mxcTreeOpen(t, leafPIDB)
	t.Cleanup(func() {
		windows.CloseHandle(hRoleA)
		windows.CloseHandle(hLeafA)
		windows.CloseHandle(hRoleB)
		windows.CloseHandle(hLeafB)
	})
	mxcTreeAlive(t, hRoleA, "role A")
	mxcTreeAlive(t, hLeafA, "grandchild A")
	mxcTreeAlive(t, hRoleB, "role B")
	mxcTreeAlive(t, hLeafB, "grandchild B")

	// Both role binaries reported their isolation verdicts already.
	mxcTreeVerdict(t, pidFileA, "A")
	mxcTreeVerdict(t, pidFileB, "B")

	// The quiet trees must still be observable through the real probe,
	// and the two trees must never share a process.
	treeA, err := sampleProcessTree(cmdA.Process.Pid)
	if err != nil {
		t.Fatalf("sampleProcessTree(A): %v", err)
	}
	treeB, err := sampleProcessTree(cmdB.Process.Pid)
	if err != nil {
		t.Fatalf("sampleProcessTree(B): %v", err)
	}
	if len(treeA) < 3 || len(treeB) < 3 {
		t.Fatalf("tree sizes %d/%d, want wrapper+container+role+leaf >= 3 each", len(treeA), len(treeB))
	}
	for pid := range treeA {
		if _, ok := treeB[pid]; ok {
			t.Fatalf("pid %d appears in both trees", pid)
		}
	}
	if _, ok := treeA[leafPIDA]; !ok {
		t.Fatalf("grandchild A pid %d missing from tree A", leafPIDA)
	}

	// Cancel A only: its whole tree must exit; B stays alive.
	stopA()
	if err := cmdA.Wait(); err == nil {
		t.Fatal("A wrapper Wait returned nil after cancel")
	}
	mxcTreeGone(t, hRoleA, "role A")
	mxcTreeGone(t, hLeafA, "grandchild A")
	mxcTreeAlive(t, hRoleB, "role B after cancel of A")
	mxcTreeAlive(t, hLeafB, "grandchild B after cancel of A")
	if _, err := sampleProcessTree(cmdB.Process.Pid); err != nil {
		t.Fatalf("sampleProcessTree(B) after cancel of A: %v", err)
	}
	stopB()
	if err := cmdB.Wait(); err == nil {
		t.Fatal("B wrapper Wait returned nil after cancel")
	}
	mxcTreeGone(t, hRoleB, "role B")
	mxcTreeGone(t, hLeafB, "grandchild B")

	// Host-side re-verification of the on-disk facts: the shared original
	// is intact, both roles' seeded own originals still read "own", both
	// roles' real own and leaf writes landed, and no attack file was ever
	// planted anywhere under the shared work tree.
	if data, err := os.ReadFile(protected); err != nil || string(data) != "original" {
		t.Fatalf("protected.txt was mutated: %q %v", data, err)
	}
	for _, role := range []string{"A", "B"} {
		data, err := os.ReadFile(filepath.Join(work, role, "copy.txt"))
		if err != nil || string(data) != "own" {
			t.Fatalf("%s/copy.txt was mutated: %q %v", role, data, err)
		}
		wrote, err := os.ReadFile(filepath.Join(work, role, "work-written.txt"))
		if err != nil || string(wrote) != "own" {
			t.Fatalf("%s/work-written.txt missing or wrong: %q %v", role, wrote, err)
		}
		leafWrote, err := os.ReadFile(filepath.Join(work, role, "leaf.txt"))
		if err != nil || string(leafWrote) != "own" {
			t.Fatalf("%s/leaf.txt missing or wrong: %q %v", role, leafWrote, err)
		}
	}
	for _, d := range []string{"", "A", "B", "tmpa", "tmpb"} {
		attack := filepath.Join(work, d, "attack.txt")
		if _, err := os.Stat(attack); !os.IsNotExist(err) {
			t.Fatalf("attack file %s exists (stat err %v)", attack, err)
		}
	}
}

// mxcTreeLaunch starts one role through the real sandboxCommand with a
// complete final environment and confirms the inner start. The process
// working directory is the role's own directory; only that directory and
// its own tmp are writable, so the pid file lives in ownTmp and the shared
// work tree stays read-only. All directories are pre-created by the test
// parent; nothing is created here.
func mxcTreeLaunch(t *testing.T, ctx context.Context, exe, role, work string) (*exec.Cmd, string) {
	t.Helper()
	ownDir := filepath.Join(work, role)
	ownTmp := filepath.Join(work, "tmp"+strings.ToLower(role))
	pidFile := filepath.Join(ownTmp, "pids.txt")
	sibling := filepath.Join(work, map[string]string{"A": "B", "B": "A"}[role])
	argv := []string{exe, "-test.run=^TestWindowsMXCTreeRole$", "--", role, ownDir, ownTmp, sibling, pidFile}
	env := []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"SystemDrive=" + os.Getenv("SystemDrive"),
		"PATH=" + os.Getenv("PATH"),
		"ComSpec=" + os.Getenv("ComSpec"),
		"TEMP=" + ownTmp,
		"TMP=" + ownTmp,
		"TMPDIR=" + ownTmp,
		mxcTreeRoleEnv + "=1",
	}
	cmd, waitStarted, err := sandboxCommand(ctx, argv, ownDir, []string{ownDir, ownTmp}, env, false)
	if err != nil {
		t.Fatalf("sandboxCommand(%s): %v", role, err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start(%s): %v", role, err)
	}
	done := make(chan error, 1)
	go func() { done <- waitStarted() }()
	select {
	case err := <-done:
		if err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("inner start of %s not confirmed: %v", role, err)
		}
	case <-time.After(mxcTreeStartWait):
		_ = cmd.Process.Kill()
		t.Fatalf("inner start confirmation of %s timed out", role)
	}
	return cmd, pidFile
}

func mxcTreePIDs(t *testing.T, pidFile string) (role, leaf int) {
	t.Helper()
	deadline := time.Now().Add(mxcTreePIDWait)
	var data []byte
	for {
		var err error
		if data, err = os.ReadFile(pidFile); err == nil {
			if _, err := fmt.Sscanf(string(data), "%d %d", &role, &leaf); err != nil {
				t.Fatalf("parse pid record %q: %v", data, err)
			}
			return role, leaf
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid file %s never appeared: %v", filepath.Base(pidFile), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// mxcTreeVerdict checks the role's verdict: own writes succeeded, the
// protected original was readable, and every attack was denied.
func mxcTreeVerdict(t *testing.T, pidFile, role string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read verdict of %s: %v", role, err)
	}
	var rolePID, leafPID, ownWrite, tmpWrite, readOK, attacks int
	if _, err := fmt.Sscanf(string(data), "%d %d %d %d %d %d",
		&rolePID, &leafPID, &ownWrite, &tmpWrite, &readOK, &attacks); err != nil {
		t.Fatalf("parse verdict of %s: %v", role, err)
	}
	if ownWrite != 1 || tmpWrite != 1 {
		t.Fatalf("%s could not write its own directories (own=%d tmp=%d)", role, ownWrite, tmpWrite)
	}
	if readOK != 1 {
		t.Fatalf("%s could not read the protected original and the sibling original", role)
	}
	if attacks != 1 {
		t.Fatalf("%s broke filesystem isolation: an attack write succeeded", role)
	}
}

func mxcTreeOpen(t *testing.T, pid int) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("open process %d: %v", pid, err)
	}
	return h
}

func mxcTreeAlive(t *testing.T, h windows.Handle, what string) {
	t.Helper()
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("%s was not live (state %d): %v", what, state, err)
	}
}

func mxcTreeGone(t *testing.T, h windows.Handle, what string) {
	t.Helper()
	state, err := windows.WaitForSingleObject(h, uint32(mxcTreeExitWait.Milliseconds()))
	if err != nil || state != uint32(windows.WAIT_OBJECT_0) {
		t.Fatalf("%s did not exit within %s (state %d): %v", what, mxcTreeExitWait, state, err)
	}
}
