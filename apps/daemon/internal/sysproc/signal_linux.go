//go:build linux

package sysproc

// ZombieOnlyGroupError reports whether err from SignalGroup means that
// every member of the group had already exited. Linux delivers a
// signal to zombie members as a successful no-op and reports ESRCH
// only once the group is gone, so a kill(-pgid) failure is always a
// real refusal and never the all-exited case; keeping this false
// leaves the Linux killpg behaviour exactly as before.
func ZombieOnlyGroupError(err error) bool { return false }
