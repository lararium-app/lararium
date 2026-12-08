package custos

import (
	"sync"
	"time"
)

// preAuthTTL bounds how long a turn-level approval's pre-authorization
// stays valid before the matching worker-lane MCP-CALL must arrive.
// Short on purpose: this only bridges the gap between a turn card
// resolving and the loop engine immediately invoking the tool.
const preAuthTTL = 15 * time.Second

type preAuthEntry struct {
	via       string
	expiresAt time.Time
}

// PreAuthStore lets a turn-level approval (hearthd's surface.ApprovalHub,
// entirely separate from this process) pre-authorize the matching
// worker-lane MCP-CALL this daemon will independently gate moments later
// (issue #357): one human tap approves a tool call once; without this,
// the worker-lane gate re-asks for the identical call, which issue #347
// already showed operators can miss or have expire unseen.
//
// Deliberately narrow: keyed only by connector+tool, single-use, and
// short-lived. A call with NO matching entry — including every headless
// or proactive job that never had a turn card at all — still goes
// through the normal ask-and-wait gate unchanged; this store only ever
// removes a SECOND ask for a call a human already approved seconds ago.
//
// Known accepted narrowing (documented, not silently swept under the
// rug): keying by connector+tool rather than a shared per-call id means
// two concurrent turns calling the identical connector+tool within the
// TTL window could consume each other's entry. Given this is a single
// paired-device dogfood flow today, that's an acceptable v1 trade;
// threading a shared call id through requires touching the MCP-CALL wire
// frame itself and is flagged as a follow-up.
type PreAuthStore struct {
	mu      sync.Mutex
	entries map[string]preAuthEntry
}

// NewPreAuthStore returns an empty store.
func NewPreAuthStore() *PreAuthStore {
	return &PreAuthStore{entries: make(map[string]preAuthEntry)}
}

func preAuthKey(connector, tool string) string {
	return connector + "\x00" + tool
}

// Put records a pre-authorization for the next MCP-CALL matching
// connector+tool, valid for preAuthTTL. Overwrites any existing entry
// for the same key (the newer resolution wins).
func (s *PreAuthStore) Put(connector, tool, via string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[preAuthKey(connector, tool)] = preAuthEntry{
		via:       via,
		expiresAt: time.Now().Add(preAuthTTL),
	}
}

// Consume removes and returns a matching, unexpired pre-authorization.
// ok is false (via is "") on no entry, an expired entry, or a nil store —
// every one of those cases means the caller must fall through to the
// normal ask gate, never auto-allow silently.
func (s *PreAuthStore) Consume(connector, tool string) (via string, ok bool) {
	if s == nil {
		return "", false
	}
	key := preAuthKey(connector, tool)
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, found := s.entries[key]
	if !found {
		return "", false
	}
	delete(s.entries, key) // single-use regardless of outcome
	if time.Now().After(entry.expiresAt) {
		return "", false
	}
	return entry.via, true
}
