//go:build windows

package team

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestCPUFromTicksWindows: CPU time is a duration of raw 100ns ticks.
// Filetime.Nanoseconds() subtracts the 1601→1970 epoch offset on its own and
// must never be used for CPU durations: 500000 raw ticks are 50ms of CPU,
// whereas Nanoseconds() would turn the same raw value into a negative
// epoch-adjusted instant.
func TestCPUFromTicksWindows(t *testing.T) {
	if got := cpuFromTicks(0, 0); got != 0 {
		t.Fatalf("cpuFromTicks(0,0) = %v, want 0", got)
	}
	if got := cpuFromTicks(0, 500000); got != 50*time.Millisecond {
		t.Fatalf("cpuFromTicks(0,500000) = %v, want 50ms", got)
	}
	// A non-zero HighDateTime must contribute its full 2^32 ticks.
	got := cpuFromTicks(1, 0)
	want := time.Duration(uint64(1)<<32) * 100 * time.Nanosecond
	if got != want {
		t.Fatalf("cpuFromTicks(1,0) = %v, want %v", got, want)
	}
	got = cpuFromTicks(3, 500000)
	want = time.Duration(uint64(3)<<32|uint64(500000)) * 100 * time.Nanosecond
	if got != want {
		t.Fatalf("cpuFromTicks(3,500000) = %v, want %v", got, want)
	}
	// Demonstrate the hazard the helper avoids: Nanoseconds() on the same raw
	// low part is NOT 50ms — it applies the epoch adjustment.
	ft := windows.Filetime{LowDateTime: 500000}
	if time.Duration(ft.Nanoseconds()) == 50*time.Millisecond {
		t.Fatal("Filetime.Nanoseconds unexpectedly equals the raw tick duration; the hazard claim no longer holds")
	}
}

// TestSampleProcessTreeChildHoldsOnStdin doubles as the parent-side test and,
// when re-invoked with PGID_TEST_CHILD=1, as the child harness. The child does
// a bounded amount of real (non busy-wait) work — hashing 64 MiB of a fixed
// buffer in 1 MiB chunks — signals readiness with a single byte on stdout, and
// then blocks on stdin, exiting within its own 10s deadline once stdin closes.
// No grandchildren are produced.
func TestSampleProcessTreeChildHoldsOnStdin(t *testing.T) {
	if os.Getenv("PGID_TEST_CHILD") == "1" {
		h := sha256.New()
		chunk := make([]byte, 1<<20)
		for i := range chunk {
			chunk[i] = byte(i)
		}
		for i := 0; i < 64; i++ {
			h.Write(chunk)
		}
		if len(h.Sum(nil)) != sha256.Size {
			os.Exit(2)
		}
		if _, err := os.Stdout.Write([]byte("r")); err != nil {
			os.Exit(2)
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			close(done)
		}()
		// The child never outlives its stdin by more than 10s.
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	outr, outw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSampleProcessTreeChildHoldsOnStdin$")
	cmd.Env = append(os.Environ(), "PGID_TEST_CHILD=1")
	cmd.Stdin = pr
	cmd.Stdout = outw
	cmd.Stderr = io.Discard

	// Baseline the watchdog exactly once, before cmd.Start: the only way to
	// see the child as genuinely new is for the baseline tree to lack it.
	root := os.Getpid()
	act := processTreeActivity{probe: sampleProcessTree}
	if act.check(root) {
		t.Fatal("watchdog must not report activity before any child exists")
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	_ = pr.Close()   // the child owns the stdin read end now; drop the parent's copy
	_ = outw.Close() // the child owns the stdout write end now; drop the parent's copy

	finish := func() {
		_ = pw.Close() // EOF on stdin releases the child
		_ = outr.Close()
	}

	// Hard limit on how long the parent waits for the ready signal.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	buf := make([]byte, 1)
	ready := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(outr, buf)
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			finish()
			t.Fatalf("read ready byte from child: %v", err)
		}
	case <-ctx.Done():
		finish()
		t.Fatalf("child never signalled ready: %v", ctx.Err())
	}

	procs, err := sampleProcessTree(root)
	if err != nil {
		finish()
		t.Fatalf("sampleProcessTree: %v", err)
	}
	if _, ok := procs[root]; !ok {
		finish()
		t.Fatalf("sampled tree must contain the root pid %d; got %v", root, procs)
	}
	child := cmd.Process.Pid
	cpu, ok := procs[child]
	if !ok {
		finish()
		t.Fatalf("sampled tree must contain the child pid %d; got %v", child, procs)
	}
	// Positive CPU assertion: the child hashed 64 MiB of deterministic real
	// work before signalling ready, so its kernel+user time is measurable.
	if cpu <= 0 {
		finish()
		t.Fatalf("child pid %d must have positive CPU time; got %v", child, cpu)
	}
	// The baseline was taken before the child existed, so the single check
	// after the ready signal must credit the new child. Re-sampling instead
	// of trusting the baseline would defeat the watchdog's own logic.
	if !act.check(root) {
		finish()
		t.Fatalf("processTreeActivity.check did not credit the new child %d", child)
	}

	finish()
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case <-waitCh:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-waitCh
	}
}

func TestFilterAdoptedTreeRejectsReusedParentPID(t *testing.T) {
	base := time.Unix(1700000000, 0)
	entries := map[int]procTimes{
		100: {creation: base, cpu: time.Second},
		200: {ppid: 100, creation: base.Add(time.Second), cpu: 2 * time.Second},
		201: {ppid: 200, creation: base.Add(2 * time.Second), cpu: time.Second},
		300: {ppid: 100, creation: base.Add(-time.Second), cpu: 3 * time.Second},
		400: {ppid: 300, creation: base.Add(-2 * time.Second), cpu: time.Second},
	}
	got := filterAdoptedTree(entries, 100)
	if cpu, ok := got[200]; !ok || cpu != 2*time.Second {
		t.Fatalf("real child 200 missing or wrong cpu: got %v", got)
	}
	if cpu, ok := got[201]; !ok || cpu != time.Second {
		t.Fatalf("descendant 201 of real child missing or wrong cpu: got %v", got)
	}
	if _, ok := got[300]; ok {
		t.Fatalf("pid 300 created before its parent must not be attributed (reused parent pid); got %v", got)
	}
	if _, ok := got[400]; ok {
		t.Fatalf("descendant 400 of a process with reused parent pid must not be attributed; got %v", got)
	}
	if got[100] != time.Second {
		t.Fatalf("root cpu: got %v, want %v", got[100], time.Second)
	}
}

func TestFilterAdoptedTreeDropsUnverifiableParents(t *testing.T) {
	base := time.Unix(1700000000, 0)
	entries := map[int]procTimes{
		100: {creation: base, cpu: time.Second},
		200: {ppid: 999, creation: base.Add(time.Second), cpu: 2 * time.Second},
	}
	got := filterAdoptedTree(entries, 100)
	if len(got) != 1 || got[100] != time.Second {
		t.Fatalf("child with unverifiable parent must be dropped: got %v", got)
	}
}
