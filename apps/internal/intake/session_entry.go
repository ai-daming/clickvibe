package intake

// Lifecycle round entry (#998 checkpoint: same-scope serialization covers
// session lookup/provision/switch). The saved production wiring called
// Conversation(scope, cli) and then c.Lock(): between the two calls the
// cached identity could be mutated or switched to another CLI, and a
// switch could even run while a different round of the same scope owned
// the round lock, because Conversation only serializes on the manager
// mutex and c.mu protects fields independently of lockMu.
//
// Round closes that window: the same-scope lock is acquired FIRST, then
// the conversation is resolved (lookup, provisioning, CLI switch) inside
// the same critical section, and the returned release func must be held
// through the caller's whole round (roundArgv, one invoke,
// recordOutput/classifyRunError). Unrelated scopes use independent mutexes,
// so one active round never blocks another conversation.

// scopeLock serializes the rounds of exactly one conversation scope.

import "sync"

type scopeLock struct {
	mu sync.Mutex
}

// Round resolves this round's conversation under same-scope serialization
// and returns it with a release func. The release func must be held until
// the round's output has been recorded (recordOutput/classifyRunError);
// holding it also excludes any legacy c.Lock() caller for the same
// conversation. A failed resolution (unsupported CLI, provisioning or
// metadata failure) releases the scope lock before returning, so a broken
// conversation never wedges its scope.
func (m *nativeSessionManager) Round(scope, cli string) (*nativeConversation, func(), error) {
	releaseScope := m.lockScope(scope)
	c, err := m.Conversation(scope, cli)
	if err != nil {
		releaseScope()
		return nil, nil, err
	}
	releaseConv := c.Lock()
	return c, func() {
		releaseConv()
		releaseScope()
	}, nil
}

// lockScope acquires the mutex of one conversation scope, creating it on
// first use. The manager mutex is only held for the map lookup, never
// while a round runs.
func (m *nativeSessionManager) lockScope(scope string) func() {
	key := sessionKey(scope)
	m.mu.Lock()
	l := m.scopes[key]
	if l == nil {
		l = &scopeLock{}
		m.scopes[key] = l
	}
	m.mu.Unlock()
	l.mu.Lock()
	return l.mu.Unlock
}
