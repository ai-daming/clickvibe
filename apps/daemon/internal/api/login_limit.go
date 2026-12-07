package api

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	loginFailureLimit = 10
	loginCooldown     = time.Minute
	loginLimiterSize  = 4096
	loginIdleTTL      = 30 * time.Minute
)

type loginResult uint8

const (
	loginNeutral loginResult = iota
	loginSucceeded
	loginFailed
)

type loginLimitEntry struct {
	failures int
	inFlight int
	until    time.Time
	lastUsed time.Time
}

type loginLimiter struct {
	mu        sync.Mutex
	entries   map[netip.Addr]*loginLimitEntry
	nextPrune time.Time
}

type loginAttempt struct {
	limiter *loginLimiter
	entry   *loginLimitEntry
}

func loginIP(remoteAddr string) netip.Addr {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil {
		remoteAddr = host
	}
	addr, _ := netip.ParseAddr(remoteAddr)
	return addr.WithZone("").Unmap()
}

// begin reserves one of the remaining attempts before password verification.
// Requests competing for reserved slots can retry without extending cooldown.
func (l *loginLimiter) begin(key netip.Addr, now time.Time) (*loginAttempt, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !now.Before(l.nextPrune) {
		for ip, entry := range l.entries {
			if entry.inFlight == 0 && now.Sub(entry.lastUsed) >= loginIdleTTL && !now.Before(entry.until) {
				delete(l.entries, ip)
			}
		}
		l.nextPrune = now.Add(time.Minute)
	}

	entry := l.entries[key]
	if entry == nil {
		if len(l.entries) >= loginLimiterSize && !l.evict(now) {
			return nil, time.Second
		}
		if l.entries == nil {
			l.entries = make(map[netip.Addr]*loginLimitEntry)
		}
		entry = &loginLimitEntry{}
		l.entries[key] = entry
	}
	if now.Before(entry.until) {
		return nil, entry.until.Sub(now)
	}
	if !entry.until.IsZero() {
		entry.failures = 0
		entry.until = time.Time{}
	}
	if entry.failures+entry.inFlight >= loginFailureLimit {
		return nil, time.Second
	}

	entry.inFlight++
	entry.lastUsed = now
	return &loginAttempt{limiter: l, entry: entry}, 0
}

// evict makes room without removing active attempts or cooldowns.
func (l *loginLimiter) evict(now time.Time) bool {
	var oldestIP netip.Addr
	var oldest *loginLimitEntry
	for ip, entry := range l.entries {
		if entry.inFlight == 0 && !now.Before(entry.until) &&
			(oldest == nil || entry.lastUsed.Before(oldest.lastUsed)) {
			oldestIP, oldest = ip, entry
		}
	}
	if oldest == nil {
		return false
	}
	delete(l.entries, oldestIP)
	return true
}

func (a *loginAttempt) finish(now time.Time, result loginResult) {
	a.limiter.mu.Lock()
	defer a.limiter.mu.Unlock()

	e := a.entry
	e.inFlight--
	e.lastUsed = now
	switch result {
	case loginSucceeded:
		e.failures = 0
		e.until = time.Time{}
	case loginFailed:
		e.failures++
		if e.failures == loginFailureLimit {
			e.until = now.Add(loginCooldown)
		}
	}
}
