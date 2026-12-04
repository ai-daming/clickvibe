//go:build darwin

package sysproc

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Zombie p_stat in kinfo_proc: the Xcode SDK sys/proc.h defines
// SSTOP=4 (a stopped process is alive); our verified real probe yields
// 5 for exited-but-unreaped processes, so only 5 is a zombie.
const pstatZombie = 5

// subsecondMarker matches the M1 Darwin marker format
// "darwin/<seconds>.<microseconds>".
var subsecondMarker = regexp.MustCompile(`^darwin/\d+\.\d{6}$`)

// legacyLayout reproduces the `ps -o lstart=` timestamp layout used by
// pre-M1 markers (C locale, local time, second resolution).
const legacyLayout = "Mon Jan _2 15:04:05 2006"

// inspectProcess uses sysctl(KERN_PROC_PID) via the x/sys/unix
// KinfoProc API. Startup time with subsecond precision gives new
// identities that are stable across pid reuse.
func inspectProcess(pid int) (procState, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// x/sys reports a missing kern.proc.pid entry as EIO; confirm
		// definite absence with signal 0 before treating it as such so a
		// reused pid (sysctl succeeds for the new owner) can never hide
		// behind this path.
		if errors.Is(err, unix.EIO) && errors.Is(unix.Kill(pid, 0), unix.ESRCH) {
			return procState{}, ErrProcessAbsent
		}
		return procState{}, fmt.Errorf("sysproc: sysctl kern.proc.pid %d: %w", pid, err)
	}
	proc := &kp.Proc
	start := time.Unix(int64(proc.P_starttime.Sec), int64(proc.P_starttime.Usec)*int64(time.Microsecond))
	return procState{
		zombie: proc.P_stat == pstatZombie,
		marker: fmt.Sprintf("darwin/%d.%06d", proc.P_starttime.Sec, proc.P_starttime.Usec),
		start:  start,
	}, nil
}

// legacyMarkerMatch reports whether a stored pre-M1 "darwin/<lstart>"
// marker matches the observed startup time. The stored timestamp only
// has second resolution, so this comparison cannot exclude a pid that
// was reused within the same second; ProcessMatches therefore keeps
// legacy lookups and cleanup working without widening the trust any
// further than the pre-M1 behaviour.
func legacyMarkerMatch(start time.Time, marker string) bool {
	if !strings.HasPrefix(marker, "darwin/") || subsecondMarker.MatchString(marker) {
		return false
	}
	return "darwin/"+start.Format(legacyLayout) == marker
}
