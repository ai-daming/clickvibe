package team

import (
	"bytes"
	"strconv"
	"strings"
	"time"
)

// minCPUProgressDelta filters tiny idle runtime timer jitter while recognizing
// genuine work (builds, tests, grep, file analysis) inside silent subprocesses.
const minCPUProgressDelta = 50 * time.Millisecond

type procSample struct {
	pid  int
	ppid int
	pgrp int
	cpu  time.Duration
}

// processTreeActivity tracks per-PID CPU time and child spawns across watchdog
// ticks for one member session. A genuinely hung process (e.g. sleep, deadlock,
// stalled socket) has zero CPU growth and spawns no new children, whereas an
// active non-streaming CLI or long built-in command advances CPU time or spawns
// child tools.
type processTreeActivity struct {
	probe func(int) (map[int]time.Duration, error)
	pgid  int
	prev  map[int]time.Duration
	// lastGrowth is when the probe last observed nonzero CPU growth in the
	// tree (zero when it never has). Sub-threshold growth still proves the
	// tree is doing real work — under CPU contention an active process can
	// advance slower than minCPUProgressDelta per tick — so the watchdog
	// holds its kill while such an observation is inside the no-progress
	// window instead of terminating genuine work at the idle boundary.
	lastGrowth time.Time
	cpuCredit  time.Duration
}

func (a *processTreeActivity) check(pgid int) bool {
	if pgid <= 0 {
		return false
	}
	if a.pgid != pgid {
		a.pgid = pgid
		a.prev = nil
		a.cpuCredit = 0
		a.lastGrowth = time.Time{}
	}
	probe := a.probe
	if probe == nil {
		probe = sampleProcessTree
	}
	procs, err := probe(pgid)
	if err != nil || len(procs) == 0 {
		return false
	}
	if a.prev == nil {
		a.prev = procs
		return false
	}
	var delta time.Duration
	newChild := false
	for pid, cpu := range procs {
		if old, ok := a.prev[pid]; ok {
			if cpu > old {
				delta += cpu - old
			}
		} else {
			newChild = true
			delta += cpu
		}
	}
	a.prev = procs
	if delta > 0 {
		a.lastGrowth = time.Now()
	}
	a.cpuCredit += delta
	if newChild || a.cpuCredit >= minCPUProgressDelta {
		a.cpuCredit = 0
		return true
	}
	return false
}

// lastTreeGrowth reports when the probe last observed nonzero CPU growth in
// the process tree, or the zero time when it never has.
func (a *processTreeActivity) lastTreeGrowth() time.Time {
	return a.lastGrowth
}

// selectProcessTree returns CPU times for rootPID, every process in rootPID's
// process group, and every descendant of those processes (including children
// inside Linux PID namespaces or children that started their own process group).
func selectProcessTree(samples []procSample, rootPID int) map[int]time.Duration {
	if rootPID <= 0 || len(samples) == 0 {
		return nil
	}
	byPID := make(map[int]procSample, len(samples))
	children := make(map[int][]int, len(samples))
	var queue []int
	seen := map[int]bool{}
	for _, s := range samples {
		if s.pid <= 0 {
			continue
		}
		byPID[s.pid] = s
		children[s.ppid] = append(children[s.ppid], s.pid)
		if (s.pid == rootPID || s.pgrp == rootPID) && !seen[s.pid] {
			seen[s.pid] = true
			queue = append(queue, s.pid)
		}
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, child := range children[pid] {
			if !seen[child] {
				seen[child] = true
				queue = append(queue, child)
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make(map[int]time.Duration, len(seen))
	for pid := range seen {
		out[pid] = byPID[pid].cpu
	}
	return out
}

// parseProcStat parses a Linux /proc/<pid>/stat line, handling process names
// that contain spaces or parentheses. CPU time includes utime + stime + cutime
// + cstime at standard Linux USER_HZ (100 ticks/sec = 10ms/tick).
func parseProcStat(data []byte) (procSample, bool) {
	line := strings.TrimSpace(string(data))
	lparen := strings.IndexByte(line, '(')
	rparen := strings.LastIndexByte(line, ')')
	if lparen <= 0 || rparen <= lparen || rparen+2 >= len(line) {
		return procSample{}, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line[:lparen]))
	if err != nil || pid <= 0 {
		return procSample{}, false
	}
	fields := strings.Fields(line[rparen+2:])
	// fields[0]=state, [1]=ppid, [2]=pgrp, ..., [11]=utime, [12]=stime, [13]=cutime, [14]=cstime
	if len(fields) < 15 {
		return procSample{}, false
	}
	ppid, err1 := strconv.Atoi(fields[1])
	pgrp, err2 := strconv.Atoi(fields[2])
	utime, err3 := strconv.ParseInt(fields[11], 10, 64)
	stime, err4 := strconv.ParseInt(fields[12], 10, 64)
	cutime, err5 := strconv.ParseInt(fields[13], 10, 64)
	cstime, err6 := strconv.ParseInt(fields[14], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil || err6 != nil {
		return procSample{}, false
	}
	ticks := utime + stime + cutime + cstime
	if ticks < 0 {
		ticks = 0
	}
	return procSample{
		pid:  pid,
		ppid: ppid,
		pgrp: pgrp,
		cpu:  time.Duration(ticks) * 10 * time.Millisecond,
	}, true
}

// parsePSOutput parses `ps -ax -o pid=,ppid=,pgid=,time=` output.
func parsePSOutput(data []byte) []procSample {
	var out []procSample
	for _, raw := range bytes.Split(data, []byte{'\n'}) {
		fields := strings.Fields(string(raw))
		if len(fields) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgrp, err3 := strconv.Atoi(fields[2])
		cpu, ok := parsePSCPU(fields[3])
		if err1 != nil || err2 != nil || err3 != nil || !ok || pid <= 0 {
			continue
		}
		out = append(out, procSample{pid: pid, ppid: ppid, pgrp: pgrp, cpu: cpu})
	}
	return out
}

// parsePSCPU parses ps TIME formats: MM:SS.cc, MM:SS, HH:MM:SS(.cc), DD-HH:MM:SS(.cc).
func parsePSCPU(s string) (time.Duration, bool) {
	if s == "" {
		return 0, false
	}
	var days int64
	if d, rest, ok := strings.Cut(s, "-"); ok {
		v, err := strconv.ParseInt(d, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		days = v
		s = rest
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, false
	}
	var hours, mins int64
	var secStr string
	if len(parts) == 2 {
		v, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		mins = v
		secStr = parts[1]
	} else {
		h, err1 := strconv.ParseInt(parts[0], 10, 64)
		m, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil || h < 0 || m < 0 {
			return 0, false
		}
		hours, mins = h, m
		secStr = parts[2]
	}
	var secs, fracMs int64
	if whole, frac, ok := strings.Cut(secStr, "."); ok {
		v, err := strconv.ParseInt(whole, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		secs = v
		if len(frac) > 3 {
			frac = frac[:3]
		}
		if len(frac) > 0 {
			f, err := strconv.ParseInt(frac, 10, 64)
			if err != nil || f < 0 {
				return 0, false
			}
			for i := len(frac); i < 3; i++ {
				f *= 10
			}
			fracMs = f
		}
	} else {
		v, err := strconv.ParseInt(secStr, 10, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		secs = v
	}
	total := time.Duration(days)*24*time.Hour +
		time.Duration(hours)*time.Hour +
		time.Duration(mins)*time.Minute +
		time.Duration(secs)*time.Second +
		time.Duration(fracMs)*time.Millisecond
	return total, true
}
