// Package surface is the HTTP/SSE surface of hearthd (docs/SURFACE-SPEC.md):
// loopback API on serve.listen, bearer-token auth, session CRUD, streamed
// turns through the frozen loop engine, and the tool-approval round-trip.
// It never forks storage or loop semantics — Penatus and loop stay frozen.
package surface

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	stdlog "log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lararium-app/lararium/internal/loop"
)

const (
	approvalIDPrefix       = "a_"
	approvalIDEntropyBytes = 12
)

// ChannelSet is the live approver-channel set at approval creation
// (NUNTIUS-SPEC §7.3, A6/A9): the timeout is chosen at creation from this
// set and never re-attributed. Timeout rank is web > device > telegram.
type ChannelSet uint8

// Approver channels tracked at approval creation.
const (
	ChannelWeb      ChannelSet = 1 << iota // an SSE listener is attached
	ChannelTelegram                        // the nuntius bridge is polling
	ChannelDevice                          // a paired device holds a live custos.cards.subscribe connection (A9)
)

// ApprovalFanout receives hub transition events so the same approval
// reaches every approver surface (§7.1). Callbacks run OUTSIDE the
// hub mutex and may block only as long as the subscriber dares —
// terminal events fire once per approval, in transition order.
type ApprovalFanout interface {
	ApprovalPending(id, sessionID, name, argsSummary string)
	ApprovalTerminal(id, sessionID, state, reason, source string)
}

// ApprovalTerminalVia is an optional interface that ApprovalFanout implementations
// may implement to receive the settling door's via attribution per CUSTOS-SPEC §6.4b.
type ApprovalTerminalVia interface {
	ApprovalTerminalVia(id, sessionID, state, reason, source, via string)
}

type approval struct {
	id          string
	ch          chan bool
	followers   []chan bool // #348: joined waiters sharing this card's decision
	state       string
	sessionID   string
	name        string
	argsSummary string
	dest        string // custody destination (host[:port]); separate from review text
	timer       loop.Timer
	reason      string
	source      string
	via         string
	channels    ChannelSet // live at creation (A6 timer selection)
	webLive     bool       // SSE listener still attached (A1 presence)
	cardDead    bool       // Telegram card undeliverable (A7)
	cred        string     // CUSTOS CA-3: credential name
	cell        string     // CUSTOS CA-3: requesting cell id
	createdAt   time.Time  // issue #128: registry-card age/expiry display
	expiresAt   time.Time  // issue #128: registry-card age/expiry display
	settledAt   time.Time  // terminal timestamp stamped under h.mu
	minting     bool       // #320: mid-connector-mint claim (A8: invisible to Terminal, not prunable)
}

// StaleVerdictHook is invoked when an Allow verdict arrives for an already settled/dead approval.
type StaleVerdictHook func(id, sessionID, cred, cell, reason string)

// FastiVerdictHook is invoked when a pending approval settles via ResolveScopeVia
// or resolveTimeout. timedOut is true iff settled by the approval expiration timer.
type FastiVerdictHook func(id string, allow, timedOut bool, source, via string)

// ApprovalHub tracks pending tool approvals across sessions: one
// pending approval per (session, id), resolved by the HTTP approver,
// a paired device on the custody card stream, or the Telegram bridge,
// auto-denied on timeout, or denied when no live approver channel
// remains (spec §5 approval state machine plus NUNTIUS-SPEC §7
// amendments A1/A5/A6/A7/A9: first-wins, mutex-guarded).
type ApprovalHub struct {
	mu                       sync.Mutex
	closed                   bool
	closeNotify              chan struct{}
	bySession                map[string]map[string]*approval
	timeout                  time.Duration
	bridgeTimeout            time.Duration
	clock                    loop.Clock
	fanout                   ApprovalFanout
	bridgeLive               func() bool
	deviceLive               func() bool
	staleVerdictHook         StaleVerdictHook
	fastiVerdictHook         FastiVerdictHook
	obsMu                    sync.Mutex
	observers                map[int64]func(*CustosCard, *CustosGone)
	obsSeq                   int64
	connectorTrustHook       func(toolName string) error
	mcpPreAuthHook           func(connector, tool, via string)
	mcpPreAuthAttributedHook func(connector, tool, via string, attr CustosAttribution)
	registerCustosNamedCalls int
	repeatCalls              map[string]*approval // #348: (session,turn,tool,args) → card
}

// SetConnectorTrustHook registers the minter hook called when an approval card
// is resolved with scope "connector" (issue #142).
func (h *ApprovalHub) SetConnectorTrustHook(hook func(toolName string) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.connectorTrustHook = hook
}

// SetFastiVerdictHook registers a callback invoked after an approval card settles
// (allow, deny, or timeout) on the ResolveFromVia / resolveTimeout chain (PROACTIVITY-SPEC D5).
func (h *ApprovalHub) SetFastiVerdictHook(hook FastiVerdictHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fastiVerdictHook = hook
}

// SetMCPPreAuthHook registers a callback fired whenever a turn card for an
// MCP connector tool call (name "mcp__<connector>__<tool>") settles
// approved (issue #357): bridges the decision to custosd's independent
// worker-lane gate so the human is asked exactly once instead of twice
// for the same call. connector/tool are parsed from the approval name;
// via is the channel the human actually used ("web"/"telegram"/"device").
// Best-effort: the hook's own error is logged and otherwise ignored — a
// failed bridge degrades to the pre-#357 behavior (worker-lane asks
// again), never to a skipped approval.
func (h *ApprovalHub) SetMCPPreAuthHook(hook func(connector, tool, via string)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.mcpPreAuthHook = hook
}

// SetMCPPreAuthAttributedHook registers the attribution-aware variant of
// SetMCPPreAuthHook (CUSTOS-SPEC amendment v18): the hook additionally
// receives the server-derived device attribution of the resolve that
// settled the turn card (empty attr when the verdict carried none). When
// both hooks are registered the attributed hook wins; a hub wired only
// with the plain hook behaves exactly as pre-v18, so existing hooks and
// test doubles remain compatible (same optional-extension posture as
// CustosRegistryAttributed over CustosRegistryVia).
func (h *ApprovalHub) SetMCPPreAuthAttributedHook(hook func(connector, tool, via string, attr CustosAttribution)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.mcpPreAuthAttributedHook = hook
}

// mcpConnectorTool parses the "mcp__<connector>__<tool>" tool-name
// convention (cmd/hearthd/mcpwiring.go) used for every MCP connector rail
// tool. ok is false for any other shape (nothing to bridge).
func mcpConnectorTool(name string) (connector, tool string, ok bool) {
	const prefix = "mcp__"
	if !strings.HasPrefix(name, prefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(name, prefix)
	idx := strings.Index(rest, "__")
	if idx <= 0 || idx == len(rest)-2 {
		return "", "", false
	}
	return rest[:idx], rest[idx+2:], true
}

// SetClock installs a deterministic clock for approval timers (used by tests).
func (h *ApprovalHub) SetClock(c loop.Clock) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clock = c
}

func (h *ApprovalHub) nowLocked() time.Time {
	if h.clock != nil {
		return h.clock.Now()
	}
	return time.Now()
}

func (h *ApprovalHub) afterFuncLocked(d time.Duration, f func()) loop.Timer {
	if h.clock != nil {
		return h.clock.AfterFunc(d, f)
	}
	return time.AfterFunc(d, f)
}

// SubscribeCustos registers an observer for turn-approval card lifecycle
// (issue #128): f is called with (card, nil) when a turn approval becomes
// pending and (nil, gone) when it settles. Only TURN approvals are
// published — custos worker-lane cards (cred/cell set) already reach
// watchers through the door registry, avoiding double publication.
// Callbacks must not block; the surface delivers via its own buffered
// channel. Returns a cancel func (idempotent).
func (h *ApprovalHub) SubscribeCustos(f func(*CustosCard, *CustosGone)) (cancel func()) {
	h.obsMu.Lock()
	defer h.obsMu.Unlock()
	if h.observers == nil {
		h.observers = make(map[int64]func(*CustosCard, *CustosGone))
	}
	h.obsSeq++
	id := h.obsSeq
	h.observers[id] = f
	var once sync.Once
	return func() {
		once.Do(func() {
			h.obsMu.Lock()
			delete(h.observers, id)
			h.obsMu.Unlock()
		})
	}
}

func (h *ApprovalHub) observerSnapshot() []func(*CustosCard, *CustosGone) {
	h.obsMu.Lock()
	defer h.obsMu.Unlock()
	if len(h.observers) == 0 {
		return nil
	}
	out := make([]func(*CustosCard, *CustosGone), 0, len(h.observers))
	for _, f := range h.observers {
		out = append(out, f)
	}
	return out
}

// hubGoneState maps hub terminal states onto the CUSTOS-SPEC §6.4b gone
// vocabulary used by registry watchers (timed_out → expired).
func hubGoneState(state string) string {
	switch state {
	case "timed_out":
		return "expired"
	default:
		return state
	}
}

// PendingTurnCards snapshots pending TURN approvals in frozen CustosCard
// shape (issue #128): tool = request name, review = args summary,
// cell/cred/dest deliberately empty (turn-scoped, no custody lane).
// Worker-lane cards are excluded — the door registry serves them.
func (h *ApprovalHub) PendingTurnCards() []CustosCard {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.nowLocked()
	var out []CustosCard
	for _, session := range h.bySession {
		for _, ap := range session {
			if ap.state != "pending" || ap.cred != "" || ap.cell != "" {
				continue
			}
			out = append(out, ap.turnCard(now))
		}
	}
	return out
}

// turnCard renders the frozen registry shape; caller may hold h.mu.
func (ap *approval) turnCard(now time.Time) CustosCard {
	c := CustosCard{ID: ap.id, Tool: ap.name, Review: ap.argsSummary}
	if !ap.createdAt.IsZero() {
		c.AgeS = int(now.Sub(ap.createdAt).Seconds())
		if c.AgeS < 0 {
			c.AgeS = 0
		}
		if !ap.expiresAt.IsZero() {
			c.ExpiresInS = int(ap.expiresAt.Sub(now).Seconds())
			if c.ExpiresInS < 0 {
				c.ExpiresInS = 0
			}
		}
	}
	return c
}

// NewApprovalHub builds the hub; timeout is serve.approval_timeout —
// a pending approval auto-denies (reason timed_out) once it elapses.
// The bridge timeout defaults to the same value until
// SetBridgeTimeout overrides it (A6).
func NewApprovalHub(timeout time.Duration) *ApprovalHub {
	return &ApprovalHub{
		bySession:     make(map[string]map[string]*approval),
		timeout:       timeout,
		bridgeTimeout: timeout,
		closeNotify:   make(chan struct{}),
	}
}

// SetBridgeTimeout sets nuntius.approval_timeout, bound at creation
// for Telegram-only approvals (A6).
func (h *ApprovalHub) SetBridgeTimeout(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bridgeTimeout = d
}

// SetApprovalTimeout updates the interactive approval window used by
// cards minted from now on (CUSTOS-SPEC amendment v19, issue #371).
// In-flight cards are untouched: their timers are already armed with the
// window they were minted with, and this method never re-arms them —
// no silent extension, no early denial.
func (h *ApprovalHub) SetApprovalTimeout(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.timeout = d
}

// ApprovalTimeout reports the current interactive approval window — the
// value cards minted right now will carry (amendment v19).
func (h *ApprovalHub) ApprovalTimeout() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.timeout
}

// SetFanout installs the outbound subscriber (nil detaches).
func (h *ApprovalHub) SetFanout(f ApprovalFanout) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fanout = f
}

// Fanout returns the currently installed ApprovalFanout subscriber.
func (h *ApprovalHub) Fanout() ApprovalFanout {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fanout
}

// SetBridgeLive installs the bridge presence probe (A1): a bridge is
// live while the daemon polls. nil means no bridge — web-only behavior
// is then exactly the pre-nuntius spec.
func (h *ApprovalHub) SetBridgeLive(f func() bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bridgeLive = f
}

// SetDeviceLive installs the paired-device presence probe (NUNTIUS-SPEC
// §7.3, A9): true while at least one authenticated RPC connection holds a
// live custos.cards.subscribe subscription. nil means no device channel —
// behavior is then identical to pre-A9.
func (h *ApprovalHub) SetDeviceLive(f func() bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deviceLive = f
}

// SetStaleVerdictHook installs a callback invoked when an Allow arrives for a settled/dead approval.
func (h *ApprovalHub) SetStaleVerdictHook(hook StaleVerdictHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.staleVerdictHook = hook
}

// HasStaleVerdictHook reports whether a stale verdict callback is installed.
func (h *ApprovalHub) HasStaleVerdictHook() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.staleVerdictHook != nil
}

// RegisterCustos registers a pending approval card for a custos request per CUSTOS-SPEC §6.4.
func (h *ApprovalHub) RegisterCustos(cell, cred, dest, argsSummary string, timeout time.Duration, onEvent func(approvalID string)) (id string, decision <-chan bool) {
	return h.registerCustosNamed(cell, cred, cred, dest, argsSummary, timeout, onEvent)
}

// RegisterCustosNamed registers a custody-style approval card with an explicit
// title/tool label (PROACTIVITY-SPEC D5). Passing empty cell and cred routes
// the card onto the custody card stream and approval fanout using the hub's
// default timeout when timeout <= 0.
func (h *ApprovalHub) RegisterCustosNamed(cell, cred, name, dest, argsSummary string, timeout time.Duration, onEvent func(approvalID string)) (id string, decision <-chan bool) {
	return h.registerCustosNamed(cell, cred, name, dest, argsSummary, timeout, onEvent)
}

// mintRefusedLocked implements the issue #259 shutdown latch chokepoint.
// When the hub is closed by Shutdown, every mint method funnels through
// this chokepoint and returns an already-denied decision pair: a non-empty
// approval ID plus a buffered 1-element channel pre-loaded with false (deny).
// This shape ensures existing waiter code settles immediately and writes its
// normal denied audit path without needing new code paths in handlers, while
// strictly guaranteeing that no card is created in bySession, no timer is armed,
// and no live waiter remains in the hub. Callers must hold h.mu.
func (h *ApprovalHub) mintRefusedLocked() (id string, decision <-chan bool, refused bool) {
	if !h.closed {
		return "", nil, false
	}
	ch := make(chan bool, 1)
	ch <- false
	return generateApprovalID(), ch, true
}

// registerCustosNamed is the RegisterCustos body with the card's tool/name
// label split from cred. RegisterCustos passes name == cred (unchanged
// behaviour); the connector-lifecycle gate (connectors_crud.go) passes an
// empty cell/cred so the card rides the phone custody stream and a label.
func (h *ApprovalHub) registerCustosNamed(cell, cred, name, dest, argsSummary string, timeout time.Duration, onEvent func(approvalID string)) (id string, decision <-chan bool) {
	h.mu.Lock()
	if id, decision, refused := h.mintRefusedLocked(); refused {
		h.mu.Unlock()
		return id, decision
	}
	h.registerCustosNamedCalls++
	id = generateApprovalID()
	ch := make(chan bool, 1)
	ap := &approval{
		id:        id,
		ch:        ch,
		state:     "pending",
		sessionID: cell,
		name:      name,
		// H3.1: the review text the park path built (recipient,
		// subject, params) must reach every surface; dest stays
		// separately addressable (IP-literal checks).
		dest:        dest,
		argsSummary: reviewText(dest, argsSummary),
		cred:        cred,
		cell:        cell,
		source:      "custos",
		channels:    ChannelWeb,
		webLive:     true,
	}
	if h.bridgeLive != nil && h.bridgeLive() {
		ap.channels |= ChannelTelegram
	}
	ap.createdAt = h.nowLocked()
	if timeout <= 0 {
		timeout = h.timeout
	}
	ap.expiresAt = ap.createdAt.Add(timeout)
	if h.bySession[cell] == nil {
		h.bySession[cell] = make(map[string]*approval)
	}
	h.bySession[cell][id] = ap
	h.pruneTerminalLocked(cell)

	ap.timer = h.afterFuncLocked(timeout, func() { h.resolveTimeout(id) })
	h.mu.Unlock()

	if onEvent != nil {
		onEvent(id)
	}
	h.fanPending(id, cell, name, reviewText(dest, argsSummary))
	return id, ch
}

// RegisterCustosNamedCalls returns the number of times registerCustosNamed was invoked.
func (h *ApprovalHub) RegisterCustosNamedCalls() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.registerCustosNamedCalls
}

// reviewText composes the destination line and the caller-built review
// text into the single review string surfaces display (H3.1).
func reviewText(dest, argsSummary string) string {
	switch {
	case argsSummary == "":
		return dest
	case dest == "":
		return argsSummary
	default:
		return dest + " | " + argsSummary
	}
}

func generateApprovalID() string {
	b := make([]byte, approvalIDEntropyBytes)
	_, _ = rand.Read(b)
	encoded := base64.RawStdEncoding.EncodeToString(b)
	encoded = strings.ReplaceAll(encoded, "+", "0")
	encoded = strings.ReplaceAll(encoded, "/", "1")
	encoded = strings.ReplaceAll(encoded, "=", "2")
	if len(encoded) > 16 {
		encoded = encoded[:16]
	}
	return approvalIDPrefix + encoded
}

// Register creates a pending approval on the web channel and fires
// onEvent exactly once (the SSE approval_request frame). The decision
// channel receives true (allow) or false (deny/deny-reason) exactly
// once.
func (h *ApprovalHub) Register(sessionID, name, argsSummary string, onEvent func(approvalID string)) (id string, decision <-chan bool) {
	return h.RegisterOn(sessionID, name, argsSummary, true, onEvent)
}

// RegisterOn creates a pending approval with webLive stating whether
// an SSE listener is attached; the Telegram and paired-device bits are
// added from the presence probes (NUNTIUS-SPEC §7.3, A1/A9). Timeout
// rank is web > device > telegram (A6/A9): web or device live →
// serve.approval_timeout; Telegram-only → nuntius.approval_timeout.
// No channel live violates the presence rule: the approval resolves
// immediately denied:disconnected (S6/V6b), decision channel already fed.
func (h *ApprovalHub) RegisterOn(sessionID, name, argsSummary string, webLive bool, onEvent func(approvalID string)) (id string, decision <-chan bool) {
	var channels ChannelSet
	if webLive {
		channels |= ChannelWeb
	}
	h.mu.Lock()
	if id, decision, refused := h.mintRefusedLocked(); refused {
		h.mu.Unlock()
		return id, decision
	}
	if h.bridgeLive != nil && h.bridgeLive() {
		channels |= ChannelTelegram
	}
	// NUNTIUS-SPEC §7.3 / A9: a live paired-device custody subscription
	// counts as an interactive approver channel.
	if h.deviceLive != nil && h.deviceLive() {
		channels |= ChannelDevice
	}
	id = generateApprovalID()
	ch := make(chan bool, 1)
	ap := &approval{
		id:          id,
		ch:          ch,
		state:       "pending",
		sessionID:   sessionID,
		name:        name,
		argsSummary: argsSummary,
		webLive:     channels&ChannelWeb != 0,
	}
	ap.createdAt = h.nowLocked()
	if h.bySession[sessionID] == nil {
		h.bySession[sessionID] = make(map[string]*approval)
	}
	h.bySession[sessionID][id] = ap
	h.pruneTerminalLocked(sessionID)

	if channels == 0 {
		ap.settle("denied", "disconnected", "hub", ap.createdAt)
		h.mu.Unlock()
		h.fanTerminal(id, sessionID, "denied", "disconnected", "hub")
		return id, ch
	}
	ap.channels = channels

	// A6/A9 timeout rank (web > device > telegram): both web and device
	// are interactive class and use serve.approval_timeout; Telegram-only
	// keeps nuntius.approval_timeout.
	timeout := h.bridgeTimeout
	if channels&(ChannelWeb|ChannelDevice) != 0 {
		timeout = h.timeout
	}
	ap.expiresAt = ap.createdAt.Add(timeout)
	ap.timer = h.afterFuncLocked(timeout, func() { h.resolveTimeout(id) })
	h.mu.Unlock()

	onEvent(id)
	h.fanPending(id, sessionID, name, argsSummary)
	return id, ch
}

// Exact in-turn repeat verdicts (issue #348, CUSTOS-SPEC §6.4d).
const (
	RepeatAutoAllowed = "auto_allowed"
	RepeatDenied      = "repeat_denied"
	// repeatCacheCap bounds the per-hub repeat cache; past it, terminal
	// entries are dropped first (worst case: a repeat re-mints a card —
	// the pre-#348 behaviour, never a false allow).
	repeatCacheCap = 8192
)

// RegisterTurn is RegisterOn with exact-repeat suppression scoped to one
// engine turn (issue #348). A turn re-emitting the identical tool call
// (same name and argsSummary) never mints a second card:
//
//   - the turn already ALLOWED the call → the new call is allowed
//     immediately (audit reason auto_allowed);
//   - the turn already DENIED it (any terminal non-approval: denied,
//     timed_out, cancelled, shutdown) → the new call is denied
//     immediately (audit reason repeat_denied) — fail-closed, no card
//     storm after a timeout either;
//   - the call is still PENDING → the new call joins the existing card
//     and shares its single decision (the approver answers once).
//
// Repeat hits return a fresh correlation id (so per-call tool_start/
// tool_done keys stay unique) and fire no approval_request. Cache keys
// embed the turn id, so the next turn re-mints exactly as before — the
// #291 per-turn re-approval invariant is untouched. An empty turnID
// (callers with no turn scope) keeps plain RegisterOn semantics.
func (h *ApprovalHub) RegisterTurn(sessionID, turnID, name, argsSummary string, webLive bool, onEvent func(approvalID string)) (id string, decision <-chan bool) {
	if turnID == "" {
		return h.RegisterOn(sessionID, name, argsSummary, webLive, onEvent)
	}
	key := sessionID + "\x00" + turnID + "\x00" + name + "\x00" + argsSummary
	h.mu.Lock()
	if prev, seen := h.repeatCalls[key]; seen {
		switch prev.state {
		case "pending":
			ch := make(chan bool, 1)
			prev.followers = append(prev.followers, ch)
			h.mu.Unlock()
			return generateApprovalID(), ch
		case "approved":
			ch := make(chan bool, 1)
			ch <- true
			h.mu.Unlock()
			id = generateApprovalID()
			h.fanTerminal(id, sessionID, "approved", RepeatAutoAllowed, "hub")
			return id, ch
		default:
			ch := make(chan bool, 1)
			ch <- false
			h.mu.Unlock()
			id = generateApprovalID()
			h.fanTerminal(id, sessionID, "denied", RepeatDenied, "hub")
			return id, ch
		}
	}
	h.mu.Unlock()

	id, decision = h.RegisterOn(sessionID, name, argsSummary, webLive, onEvent)

	h.mu.Lock()
	if h.repeatCalls == nil {
		h.repeatCalls = make(map[string]*approval)
	}
	if len(h.repeatCalls) >= repeatCacheCap {
		h.pruneRepeatLocked()
	}
	if ap, ok := h.findLocked(id); ok {
		h.repeatCalls[key] = ap
	}
	h.mu.Unlock()
	return id, decision
}

// pruneRepeatLocked frees the repeat cache: terminal entries first, then
// everything, so a long-lived hub cannot grow the map without bound.
// Dropping entries only costs the next repeat its suppression — the
// fail-open direction is a re-minted card, never a silent allow.
func (h *ApprovalHub) pruneRepeatLocked() {
	for k, ap := range h.repeatCalls {
		if ap.state != "pending" {
			delete(h.repeatCalls, k)
		}
	}
	if len(h.repeatCalls) >= repeatCacheCap {
		h.repeatCalls = make(map[string]*approval)
	}
}

// fan* fire outside the mutex; the fanout field is snapshotted under it.
func (h *ApprovalHub) fanPending(id, sessionID, name, argsSummary string) {
	h.mu.Lock()
	f := h.fanout
	ap, ok := h.findLocked(id)
	var card *CustosCard
	if ok && ap.cred == "" && ap.cell == "" {
		c := ap.turnCard(h.nowLocked())
		card = &c
	}
	h.mu.Unlock()
	if f != nil {
		f.ApprovalPending(id, sessionID, name, argsSummary)
	}
	if card != nil {
		for _, o := range h.observerSnapshot() {
			o(card, nil)
		}
	}
}

func (h *ApprovalHub) fanTerminal(id, sessionID, state, reason, source string) {
	h.fanTerminalVia(id, sessionID, state, reason, source, "")
}

// userVerdictSources are the channels whose settles can carry a human
// approve/deny decision: "custos" (POST /v1/custos/cards/{id}/resolve and
// the matching RPC, plus the signin resolve rail), "web" (POST
// /v1/sessions/{id}/approvals/{aid} and the sessions.approval RPC),
// "telegram" (inline-button callbacks), "ctl" (custos CLI), and "surface"
// (door APPROVE/DENY). #370 replaced logResolution's old default-USER
// classifier with this list; everything not named here — "hub", "timer",
// "shutdown", "listener_closed", "device" — is machine-resolved.
var userVerdictSources = map[string]bool{
	"custos": true, "web": true, "telegram": true, "ctl": true, "surface": true,
}

// isUserVerdict reports whether a terminal record names a human verdict:
// a verdict reason (ok|denied) arriving on a channel that carries taps.
// The channel alone is not enough (#370): a turn-cancel stamp arrives on
// the web channel with reason "cancelled", and custody lock, credential
// revoke, and flow teardown stamps arrive on "custos" — none of those is
// a judgement on the card's merits, so only the verdict reasons print
// USER-*.
func isUserVerdict(source, reason string) bool {
	return userVerdictSources[source] && (reason == "ok" || reason == "denied")
}

// logResolution gives every approval terminal state one unambiguous log
// line, distinguishing a human's tap (isUserVerdict: a verdict reason on
// a human channel) from everything the hub resolves on its own (a stop
// press, disconnect, timeout, repeat policy, lock, revoke, or teardown).
// #370 inverted the classifier: the old one printed USER-* for every
// source outside {hub,timer,shutdown}, so a cancel stamp (source "web")
// and a listener disconnect (source "listener_closed") were journalled as
// human verdicts with via=unknown.
//
// When the resolve carried server-derived device attribution
// (CUSTOS-SPEC amendment v18) the human lines gain a
// ` device_id=%s display_name=%q` suffix. AUTO-* lines print
// ` via=%s` (and the same device suffix) only when the fan actually
// names an origin channel — a device-originated stop (#370); an unknown
// origin prints no via at all, never via=unknown. Display text is
// logSanitize'd like every other field here — display_name is an asserted
// label, never trusted raw into the log.
func logResolution(id, sessionID, state, reason, source, via string, attr CustosAttribution) {
	id, sessionID, reason = logSanitize(id), logSanitize(sessionID), logSanitize(reason)
	viaLabel := logSanitize(via)
	if isUserVerdict(source, reason) {
		if viaLabel == "" {
			viaLabel = "unknown"
		}
		if attr.DeviceID != "" {
			// #nosec G706 -- id/sessionID/viaLabel and both attribution fields are logSanitize'd here.
			stdlog.Printf("approval %s (session %s): USER-%s via=%s device_id=%s display_name=%q",
				id, sessionID, strings.ToUpper(state), viaLabel,
				logSanitize(attr.DeviceID), logSanitize(attr.DisplayName))
			return
		}
		// #nosec G706 -- id/sessionID/viaLabel are logSanitize'd above.
		stdlog.Printf("approval %s (session %s): USER-%s via=%s", id, sessionID, strings.ToUpper(state), viaLabel)
		return
	}
	switch {
	case viaLabel != "" && attr.DeviceID != "":
		// #nosec G706 -- id/sessionID/viaLabel and both attribution fields are logSanitize'd here.
		stdlog.Printf("approval %s (session %s): AUTO-%s reason=%s via=%s device_id=%s display_name=%q",
			id, sessionID, strings.ToUpper(state), reason, viaLabel,
			logSanitize(attr.DeviceID), logSanitize(attr.DisplayName))
	case viaLabel != "":
		// #nosec G706 -- id/sessionID/viaLabel are logSanitize'd above.
		stdlog.Printf("approval %s (session %s): AUTO-%s reason=%s via=%s",
			id, sessionID, strings.ToUpper(state), reason, viaLabel)
	default:
		// #nosec G706 -- id/sessionID/reason are logSanitize'd above.
		stdlog.Printf("approval %s (session %s): AUTO-%s reason=%s", id, sessionID, strings.ToUpper(state), reason)
	}
}

func (h *ApprovalHub) fanTerminalVia(id, sessionID, state, reason, source, via string) {
	h.fanTerminalViaAttributed(id, sessionID, state, reason, source, via, CustosAttribution{})
}

// fanTerminalViaAttributed is fanTerminalVia carrying the resolve's
// optional v18 device attribution into the journal line.
func (h *ApprovalHub) fanTerminalViaAttributed(id, sessionID, state, reason, source, via string, attr CustosAttribution) {
	logResolution(id, sessionID, state, reason, source, via, attr)
	h.mu.Lock()
	f := h.fanout
	ap, ok := h.findLocked(id)
	turn := !ok || (ap.cred == "" && ap.cell == "")
	h.mu.Unlock()
	if f != nil {
		if fv, ok := f.(ApprovalTerminalVia); ok {
			fv.ApprovalTerminalVia(id, sessionID, state, reason, source, via)
		} else {
			f.ApprovalTerminal(id, sessionID, state, reason, source)
		}
	}
	if turn {
		gone := &CustosGone{ID: id, State: hubGoneState(state), Reason: reason}
		for _, o := range h.observerSnapshot() {
			o(nil, gone)
		}
	}
}

// settle applies a terminal transition under the caller's lock and
// reports whether it changed state (first-wins).
func (ap *approval) settle(state, reason, source string, now time.Time) bool {
	if !ap.stamp(state, reason, source, now) {
		return false
	}
	ap.deliver(state == "approved")
	return true
}

// deliver pushes the terminal decision to the parked waiter and to every
// joined follower (issue #348: an exact in-turn repeat parks on the same
// card instead of minting a second one). Each channel is buffered and
// receives at most once.
func (ap *approval) deliver(allow bool) {
	select {
	case ap.ch <- allow:
	default:
	}
	for _, f := range ap.followers {
		select {
		case f <- allow:
		default:
		}
	}
}

// stamp marks a resolution WITHOUT releasing the parked waiter: the
// cancel path uses it so the engine's select cannot wake with a bogus
// user decision; it exits via its context (V-suite: no tool_result).
func (ap *approval) stamp(state, reason, source string, now time.Time) bool {
	if ap.state != "pending" {
		return false
	}
	ap.state, ap.reason, ap.source, ap.settledAt = state, reason, source, now
	if ap.timer != nil {
		ap.timer.Stop()
		ap.timer = nil
	}
	return true
}

// runTrustHook runs the connector trust-mint hook and converts a panic
// into an error so the mid-mint claim is always rolled back (or settled)
// and never left minting forever. The panic payload is logged (sanitized)
// server-side and never returned: callers echo err.Error() in HTTP/RPC
// 500 bodies.
func runTrustHook(hook func(string) error, tool string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			stdlog.Printf("surface: connector trust hook for %s panicked: %s", logSanitize(tool), logSanitize(fmt.Sprint(r)))
			err = errors.New("connector trust hook panicked")
		}
	}()
	return hook(tool)
}

// runMCPPreAuthHook runs the MCP pre-authorization bridge hook (issue
// #357), recovering a panic the same way runTrustHook does. Unlike
// runTrustHook, there is deliberately no error return: a failed or
// panicking bridge call must never fail the approval the human already
// granted — it only means the worker-lane gate will ask again, exactly
// as it did before this feature existed.
func runMCPPreAuthHook(hook func(connector, tool, via string), connector, tool, via string) {
	defer func() {
		if r := recover(); r != nil {
			stdlog.Printf("surface: mcp preauth hook for %s/%s panicked: %s", logSanitize(connector), logSanitize(tool), logSanitize(fmt.Sprint(r)))
		}
	}()
	hook(connector, tool, via)
}

// runMCPPreAuthAttributedHook is the v18 attribution-aware variant of
// runMCPPreAuthHook, with the same panic-recovery and best-effort
// contract (a failed bridge only means the worker-lane asks again).
func runMCPPreAuthAttributedHook(hook func(connector, tool, via string, attr CustosAttribution), connector, tool, via string, attr CustosAttribution) {
	defer func() {
		if r := recover(); r != nil {
			stdlog.Printf("surface: mcp preauth hook for %s/%s panicked: %s", logSanitize(connector), logSanitize(tool), logSanitize(fmt.Sprint(r)))
		}
	}()
	hook(connector, tool, via, attr)
}

func (h *ApprovalHub) resolveTimeout(id string) {
	h.mu.Lock()
	ap, ok := h.findLocked(id)
	reason := "timed_out"
	if ap != nil && ap.source == "custos" {
		reason = "timeout"
	}
	if !ok || !ap.settle("timed_out", reason, "timer", h.nowLocked()) {
		h.mu.Unlock()
		return
	}
	sid := ap.sessionID
	fastiHook := h.fastiVerdictHook
	h.mu.Unlock()
	if fastiHook != nil {
		fastiHook(id, false, true, "timer", "timeout")
	}
	h.fanTerminal(id, sid, "timed_out", reason, "timer")
}

// findLocked locates an approval by its globally unique id. Callers
// hold h.mu.
func (h *ApprovalHub) findLocked(id string) (*approval, bool) {
	for _, session := range h.bySession {
		if ap, ok := session[id]; ok {
			return ap, true
		}
	}
	return nil, false
}

// maxTerminalEntriesPerSession caps retained terminal entries per session (M19).
const maxTerminalEntriesPerSession = 50

// pruneTerminalLocked drops older terminal entries when the terminal count
// for sessionID exceeds maxTerminalEntriesPerSession (M19). Pending entries are
// never pruned. Callers hold h.mu.
func (h *ApprovalHub) pruneTerminalLocked(sessionID string) {
	session := h.bySession[sessionID]
	if len(session) <= maxTerminalEntriesPerSession {
		return
	}
	var terminals []*approval
	for _, ap := range session {
		// A minting card only looks terminal because of its pre-mint
		// stamp; it can still roll back to pending, so it is not history
		// yet and must not be eviction fodder.
		if ap.state != "pending" && !ap.minting {
			terminals = append(terminals, ap)
		}
	}
	if len(terminals) <= maxTerminalEntriesPerSession {
		return
	}
	// #320: evict by settle time, not creation time — a card parked long
	// before its verdict is the newest history, not the oldest. (settledAt
	// is always stamped on a committed terminal record; createdAt only
	// backstops pre-#320 in-flight records.)
	sort.Slice(terminals, func(i, j int) bool {
		a, b := terminals[i], terminals[j]
		ki, kj := a.settledAt, b.settledAt
		if ki.IsZero() {
			ki = a.createdAt
		}
		if kj.IsZero() {
			kj = b.createdAt
		}
		if !ki.Equal(kj) {
			return ki.Before(kj)
		}
		// Batch settlements (disconnect, custody lock, hub close) stamp
		// one instant on many cards; break the tie deterministically.
		if !a.createdAt.Equal(b.createdAt) {
			return a.createdAt.Before(b.createdAt)
		}
		return a.id < b.id
	})
	excess := len(terminals) - maxTerminalEntriesPerSession
	for i := range excess {
		delete(session, terminals[i].id)
	}
}

// Resolve settles a pending approval from the web channel. Returns the
// HTTP status the caller should answer with: 200 resolved, 400 bad request,
// 404 unknown session or id, 410 already resolved (denied/approved/timed_out).
func (h *ApprovalHub) Resolve(sessionID, id string, allow bool, scope ...string) int {
	sc := ""
	if len(scope) > 0 {
		sc = scope[0]
	}
	code, _ := h.ResolveScopeVia(sessionID, id, allow, "web", "", sc)
	return code
}

// ResolveFrom settles a pending approval attributing the decision to
// source ("web" | "telegram"). Same status codes as Resolve; a losing
// click answers 410 with zero state change (§7.2 race: first wins).
func (h *ApprovalHub) ResolveFrom(sessionID, id string, allow bool, source string, scope ...string) int {
	sc := ""
	if len(scope) > 0 {
		sc = scope[0]
	}
	code, _ := h.ResolveScopeVia(sessionID, id, allow, source, "", sc)
	return code
}

// ResolveFromVia settles a pending approval attributing the decision to
// source and via per CUSTOS-SPEC §6.4b, with optional scope parameter (issue #142).
func (h *ApprovalHub) ResolveFromVia(sessionID, id string, allow bool, source, via string, scope ...string) int {
	sc := ""
	if len(scope) > 0 {
		sc = scope[0]
	}
	code, _ := h.ResolveScopeVia(sessionID, id, allow, source, via, sc)
	return code
}

// ResolveFromViaAttributed is ResolveFromVia carrying the caller's
// server-derived per-device attribution (CUSTOS-SPEC amendment v18) into
// the journal line and, when the card is an MCP turn approval, into the
// preauth bridge hook. A zero attr is byte-identical to ResolveFromVia.
func (h *ApprovalHub) ResolveFromViaAttributed(sessionID, id string, allow bool, source, via string, attr CustosAttribution) int {
	code, _ := h.ResolveScopeViaAttributed(sessionID, id, allow, source, via, "", attr)
	return code
}

// ResolveScope settles a pending approval with explicit scope attribution (issue #142).
func (h *ApprovalHub) ResolveScope(sessionID, id string, allow bool, source, scope string) (int, error) {
	return h.ResolveScopeVia(sessionID, id, allow, source, "", scope)
}

// ResolveScopeVia settles a pending approval with explicit scope and via attribution.
// When scope is "connector" and allow is true, the connector trust rule is minted
// atomically from the caller's point of view: if rule minting fails, the resolve
// does not silently succeed and the approval remains pending (issue #142).
func (h *ApprovalHub) ResolveScopeVia(sessionID, id string, allow bool, source, via, scope string) (int, error) {
	return h.ResolveScopeViaAttributed(sessionID, id, allow, source, via, scope, CustosAttribution{})
}

// ResolveScopeViaAttributed is ResolveScopeVia plus the server-derived
// per-device attribution of the caller who settled the card (CUSTOS-SPEC
// amendment v18). A zero attr is today's exact behavior: the plain
// MCP-preauth hook (when wired) and unchanged journal lines. A non-empty
// attr rides the attributed preauth hook (when wired) and appends
// device_id/display_name to the USER-* journal line; AUTO-* settlement
// paths never see one because no human verdict carries them.
func (h *ApprovalHub) ResolveScopeViaAttributed(sessionID, id string, allow bool, source, via, scope string, attr CustosAttribution) (int, error) {
	if !allow && scope != "" {
		return 400, errors.New("cannot combine scope with deny")
	}
	if scope != "" && scope != "connector" {
		return 400, errors.New("invalid scope")
	}

	h.mu.Lock()
	if sessionID == "" {
		ap, ok2 := h.findLocked(id)
		if !ok2 {
			h.mu.Unlock()
			return 404, errors.New("not found")
		}
		sessionID = ap.sessionID
	}
	session, ok := h.bySession[sessionID]
	if !ok {
		h.mu.Unlock()
		return 404, errors.New("not found")
	}
	ap, ok := session[id]
	if !ok {
		h.mu.Unlock()
		return 404, errors.New("not found")
	}
	if ap.state != "pending" {
		return h.lateResolveLocked(id, sessionID, via, ap, allow)
	}

	toolName := ap.name
	trustHook := h.connectorTrustHook
	mcpConnector, mcpTool, isMCPTool := mcpConnectorTool(toolName)
	isTurnCard := ap.cred == "" && ap.cell == ""
	preAuthHook := h.mcpPreAuthHook
	preAuthAttrHook := h.mcpPreAuthAttributedHook

	state, reason := "denied", "denied"
	if allow {
		state, reason = "approved", "ok"
	}

	// issue #183 (mint-on-win): the connector trust rule must exist iff the
	// card actually ends approved. Claim the card with stamp() — which does
	// NOT release the parked waiter — mint the rule outside the lock, then
	// release the verdict. A competing resolve that arrives mid-mint sees
	// the claimed state and gets 410, so a losing click can never orphan a
	// minted rule; a failed mint puts the card back exactly pending, with
	// its auto-deny timer re-armed.
	if allow && scope == "connector" {
		if trustHook == nil {
			h.mu.Unlock()
			return 500, errors.New("connector trust hook unavailable")
		}
		prevReason, prevSource, prevTimer := ap.reason, ap.source, ap.timer
		if !ap.stamp(state, reason, source, h.nowLocked()) {
			return h.lateResolveLocked(id, sessionID, via, ap, allow)
		}
		ap.via = via
		ap.minting = true
		h.mu.Unlock()
		err := runTrustHook(trustHook, toolName)
		h.mu.Lock()
		if err != nil && h.closed {
			// The hub closed while the mint ran: DenyAllAll skipped this
			// claimed card, so settle it here. Rolling it back to pending
			// would park a waiter and re-arm a timer on a closed hub.
			ap.minting = false
			ap.state, ap.reason, ap.source, ap.via, ap.settledAt = "denied", "shutdown", "shutdown", "", h.nowLocked()
			ap.deliver(false)
			h.mu.Unlock()
			h.fanTerminal(id, sessionID, "denied", "shutdown", "shutdown")
			return 500, fmt.Errorf("failed to mint connector trust rule: %w", err)
		}
		if err != nil {
			ap.minting = false
			ap.state, ap.reason, ap.source, ap.via, ap.settledAt = "pending", prevReason, prevSource, "", time.Time{}
			if prevTimer != nil {
				if d := ap.expiresAt.Sub(h.nowLocked()); d > 0 {
					ap.timer = h.afterFuncLocked(d, func() { h.resolveTimeout(id) })
				} else {
					ap.timer = nil
				}
			}
			h.mu.Unlock()
			return 500, fmt.Errorf("failed to mint connector trust rule: %w", err)
		}
		ap.minting = false
		// The claim stamped settledAt before the (possibly slow) mint; the
		// terminal record becomes real now, so retention and audit order
		// by commit time.
		ap.settledAt = h.nowLocked()
		ap.deliver(true)
		h.mu.Unlock()
		h.fanTerminalViaAttributed(id, sessionID, state, reason, source, via, attr)
		return 200, nil
	}

	if allow && isMCPTool && isTurnCard && (preAuthHook != nil || preAuthAttrHook != nil) {
		// Claim (not deliver) before unlocking so a competing resolve
		// during the bridge call sees non-pending and 410s, mirroring
		// the connector-trust-mint claim above — the bridge call must
		// never run concurrently with another resolve of the same card.
		if !ap.stamp(state, reason, source, h.nowLocked()) {
			return h.lateResolveLocked(id, sessionID, via, ap, allow)
		}
		ap.via = via
		h.mu.Unlock()
		if preAuthAttrHook != nil {
			// v18: the attributed hook wins when wired; it receives the
			// resolve's device attribution (empty when the verdict
			// carried none, which sends the exact tail-less bridge).
			runMCPPreAuthAttributedHook(preAuthAttrHook, mcpConnector, mcpTool, via, attr)
		} else {
			runMCPPreAuthHook(preAuthHook, mcpConnector, mcpTool, via)
		}
		h.mu.Lock()
		ap.settledAt = h.nowLocked()
		ap.deliver(allow)
		h.mu.Unlock()
		h.fanTerminalViaAttributed(id, sessionID, state, reason, source, via, attr)
		return 200, nil
	}

	if !ap.settle(state, reason, source, h.nowLocked()) {
		return h.lateResolveLocked(id, sessionID, via, ap, allow)
	}
	ap.via = via
	fastiHook := h.fastiVerdictHook
	h.mu.Unlock()
	if fastiHook != nil {
		fastiHook(id, allow, false, source, via)
	}
	h.fanTerminalViaAttributed(id, sessionID, state, reason, source, via, attr)
	return 200, nil
}

// lateResolveLocked handles a resolve attempt against an already terminal
// (or mid-mint claimed) card: log, optionally re-present via the stale
// verdict hook (allow only), 410. Called with h.mu held; unlocks before
// invoking the hook.
func (h *ApprovalHub) lateResolveLocked(id, sessionID, via string, ap *approval, allow bool) (int, error) {
	hook := h.staleVerdictHook
	cred := ap.cred
	cell := ap.cell
	origReason := ap.reason
	currState := ap.state
	h.mu.Unlock()
	stdlog.Printf("approvals: ignored late resolution attempt for %s (already terminal %s, via %q)", logSanitize(id), logSanitize(currState), logSanitize(via)) //nolint:gosec // logSanitize neutralizes control chars
	if allow && hook != nil {
		hook(id, sessionID, cred, cell, origReason)
	}
	return 410, errors.New("already resolved")
}

// CancelByCredential cancels every pending card for cred (and optional cell) with reason credential_revoked per CUSTOS CA-3, §6.4.
// Cancel, not settle: no user verdict is implied.
func (h *ApprovalHub) CancelByCredential(cred, cell string) int {
	h.mu.Lock()
	now := h.nowLocked()
	var cancelled []*approval
	for _, session := range h.bySession {
		for _, ap := range session {
			if ap.state != "pending" {
				continue
			}
			if ap.cred != cred && ap.name != cred {
				continue
			}
			if cell != "" && ap.cell != "" && ap.cell != cell {
				continue
			}
			if ap.settle("denied", "credential_revoked", "custos", now) {
				cancelled = append(cancelled, ap)
			}
		}
	}
	h.mu.Unlock()
	for _, ap := range cancelled {
		h.fanTerminal(ap.id, ap.sessionID, "denied", "credential_revoked", "custos")
	}
	return len(cancelled)
}

// CancelCard cancels a specific approval with reason and source per CUSTOS CA-3 (e.g. flow_gone).
func (h *ApprovalHub) CancelCard(id, reason, source string) bool {
	h.mu.Lock()
	ap, ok := h.findLocked(id)
	if !ok || !ap.settle("denied", reason, source, h.nowLocked()) {
		h.mu.Unlock()
		return false
	}
	sid := ap.sessionID
	h.mu.Unlock()
	h.fanTerminal(id, sid, "denied", reason, source)
	return true
}

// SettleCustosLocked settles every pending card for custos with reason custos_locked per CUSTOS §C3, CA-3.
func (h *ApprovalHub) SettleCustosLocked(source string) int {
	h.mu.Lock()
	now := h.nowLocked()
	var settled []*approval
	for _, session := range h.bySession {
		for _, ap := range session {
			if ap.state != "pending" {
				continue
			}
			if ap.cred == "" && ap.source != "custos" {
				continue
			}
			if ap.settle("denied", "custos_locked", source, now) {
				settled = append(settled, ap)
			}
		}
	}
	h.mu.Unlock()
	for _, ap := range settled {
		h.fanTerminal(ap.id, ap.sessionID, "denied", "custos_locked", source)
	}
	return len(settled)
}

// CancelOrigin names the channel a turn stop arrived on so the approvals
// stamped by that stop can attribute it in the journal (#370). Via is a
// verdict-wire channel name ("web", "device", "telegram") or "" when the
// caller has no channel at all (legacy callers): an AUTO line then prints
// no via, never via=unknown. Attr is the v18 device attribution, supplied
// only for stops carried by a device-bound credential.
type CancelOrigin struct {
	Via  string
	Attr CustosAttribution
}

// DenyAllFor denies every pending approval of a session unconditionally
// (reason carries the cause, e.g. "cancelled"; source "hub").
func (h *ApprovalHub) DenyAllFor(sessionID, reason string) {
	h.denyAllFor(sessionID, reason, "hub", true, CancelOrigin{})
}

// CancelAllFor denies every pending approval of a cancelled turn (A5):
// an approval whose turn no longer exists is meaningless; source is the
// cancelling surface. Releases waiters with a denial — Hub.Cancel uses
// MarkCancelledFor instead; see its comment.
func (h *ApprovalHub) CancelAllFor(sessionID, source string) {
	h.denyAllFor(sessionID, "cancelled", source, true, CancelOrigin{})
}

// MarkCancelledFor stamps every pending approval of a cancelled turn
// denied:cancelled (A5) WITHOUT releasing the engine's wait, so the
// engine cannot wake with what looks like a user decision and commit a
// tool_result (V-suite: the cancel path must write none). Hub.Cancel
// calls it immediately before cancelling the turn's context — the
// engine exits via that context instead. Stamping FIRST also wins the
// record race against the teardown's deny(disconnected), fixing the
// mislabeled-cause bug (#81).
//
// origin names the channel the stop arrived on (#370): the stamp keeps
// the caller's stored source untouched, and only the journal line gains
// the origin via/attribution.
func (h *ApprovalHub) MarkCancelledFor(sessionID, source string, origin CancelOrigin) {
	h.denyAllFor(sessionID, "cancelled", source, false, origin)
}

func (h *ApprovalHub) denyAllFor(sessionID, reason, source string, release bool, origin CancelOrigin) {
	h.mu.Lock()
	now := h.nowLocked()
	var fired [][3]string
	for _, ap := range h.bySession[sessionID] {
		var ok bool
		if release {
			ok = ap.settle("denied", reason, source, now)
		} else {
			ok = ap.stamp("denied", reason, source, now)
		}
		if ok {
			fired = append(fired, [3]string{ap.id, ap.state, reason})
		}
	}
	h.mu.Unlock()
	for _, f := range fired {
		// The origin rides only into the journal. mapTerminalToGone names
		// a cancelled card by reason alone, so the door wire stays
		// byte-identical; the MCP-add audit reads via only for cards
		// registered outside any session, which this sweep never reaches.
		h.fanTerminalViaAttributed(f[0], sessionID, f[1], f[2], source, origin.Via, origin.Attr)
	}
}

// DisconnectFor applies the web-listener disconnect (A1/A9 presence,
// §7.6(c)): the web channel dies for the session's approvals; each
// pending approval survives only if another live approver remains — a
// live bridge with a live card (bridge live AND card not dead) OR a
// live paired-device custody subscription (deviceUp). Approvals with no
// live approver resolve denied:disconnected immediately — never a freeze.
func (h *ApprovalHub) DisconnectFor(sessionID string) {
	h.mu.Lock()
	now := h.nowLocked()
	bridgeUp := h.bridgeLive != nil && h.bridgeLive()
	deviceUp := h.deviceLive != nil && h.deviceLive()
	var fired [][3]string
	for _, ap := range h.bySession[sessionID] {
		if ap.state != "pending" {
			continue
		}
		ap.webLive = false
		if (bridgeUp && !ap.cardDead) || deviceUp {
			continue // another live approver (Telegram card or paired device) covers this one (A1/A9)
		}
		if ap.settle("denied", "disconnected", "listener_closed", now) {
			fired = append(fired, [3]string{ap.id, "denied", "disconnected"})
		}
	}
	h.mu.Unlock()
	for _, f := range fired {
		h.fanTerminal(f[0], sessionID, f[1], f[2], "listener_closed")
	}
}

// DeviceChannelLost applies the symmetric disconnect rule when the last
// paired-device custody subscription detaches (NUNTIUS-SPEC §7.3, A9):
// every pending approval across all sessions without another live
// approver (an attached web SSE listener, or a live Telegram bridge
// whose card is not dead) settles denied:disconnected with internal
// source "device" (confined to "hub" on the §6 audit wire per A8) —
// never a freeze. A1 survival is evaluated live regardless of creation
// channel bits.
func (h *ApprovalHub) DeviceChannelLost() {
	h.mu.Lock()
	// TOCTOU guard (A1 evaluated live): the detach event may have been
	// computed against the subscription map before another device (re)
	// attached. If a custody subscription is live right now, the device
	// channel has not been lost — a later detach that truly empties the
	// map fires this rule again.
	if h.deviceLive != nil && h.deviceLive() {
		h.mu.Unlock()
		return
	}
	now := h.nowLocked()
	bridgeUp := h.bridgeLive != nil && h.bridgeLive()
	var fired [][4]string
	for sid, session := range h.bySession {
		for _, ap := range session {
			if ap.state != "pending" {
				continue
			}
			if ap.webLive || (bridgeUp && !ap.cardDead) {
				continue // another live approver (web SSE or Telegram card) covers this one (A1/A9)
			}
			if ap.settle("denied", "disconnected", "device", now) {
				fired = append(fired, [4]string{ap.id, sid, ap.state, "disconnected"})
			}
		}
	}
	h.mu.Unlock()
	for _, f := range fired {
		h.fanTerminal(f[0], f[1], f[2], f[3], "device")
	}
}

// MarkUndeliverable is the inbound undeliverable signal from the
// in-process bridge (A7): if Telegram is the sole live approver
// channel for this approval it resolves immediately
// denied:undeliverable (source "hub"); otherwise the per-approval
// card_dead flag is set — the bridge stops counting as an approver
// FOR THIS APPROVAL (A1 refinement) and the timer keeps running.
// Under A9 a live paired-device custody subscription also counts as
// another live approver: the card goes card_dead, never denied, while
// a device still holds it (evaluated live, like every A1 survival).
func (h *ApprovalHub) MarkUndeliverable(id string) {
	h.mu.Lock()
	ap, ok := h.findLocked(id)
	if !ok || ap.state != "pending" {
		h.mu.Unlock()
		return
	}
	if (ap.channels&ChannelWeb != 0 && ap.webLive) || (h.deviceLive != nil && h.deviceLive()) {
		ap.cardDead = true
		h.mu.Unlock()
		return
	}
	if !ap.settle("denied", "undeliverable", "hub", h.nowLocked()) {
		h.mu.Unlock()
		return
	}
	sid := ap.sessionID
	h.mu.Unlock()
	h.fanTerminal(id, sid, "denied", "undeliverable", "hub")
}

// Closed reports whether the approval hub has been closed by Shutdown (issue #259).
func (h *ApprovalHub) Closed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

// ClosedNotify returns a channel that is closed when the hub is shut down (issue #259).
func (h *ApprovalHub) ClosedNotify() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closeNotify == nil {
		h.closeNotify = make(chan struct{})
		if h.closed {
			close(h.closeNotify)
		}
	}
	return h.closeNotify
}

// Shutdown closes the approval hub against further registrations (issue #259)
// and denies every pending approval across all sessions.
func (h *ApprovalHub) Shutdown() {
	h.mu.Lock()
	h.closed = true
	if h.closeNotify == nil {
		h.closeNotify = make(chan struct{})
	}
	select {
	case <-h.closeNotify:
	default:
		close(h.closeNotify)
	}
	h.mu.Unlock()
	h.DenyAllAll("shutdown", "shutdown")
}

// DenyAllAll denies every pending approval across all sessions
// (shutdown path: reason "shutdown", source "shutdown").
func (h *ApprovalHub) DenyAllAll(reason, source string) {
	h.mu.Lock()
	now := h.nowLocked()
	var fired [][4]string
	for sid, session := range h.bySession {
		for id, ap := range session {
			if ap.settle("denied", reason, source, now) {
				fired = append(fired, [4]string{id, sid, ap.state, reason})
			}
		}
	}
	h.mu.Unlock()
	for _, f := range fired {
		h.fanTerminal(f[0], f[1], f[2], f[3], source)
	}
}

// PendingCount is the number of pending approvals for a session.
func (h *ApprovalHub) PendingCount(sessionID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	count := 0
	for _, ap := range h.bySession[sessionID] {
		if ap.state == "pending" {
			count++
		}
	}
	return count
}

// ApprovalCard is a read-only snapshot of an approval entry
// (CUSTOS CA-3: carries the custody fields).
type ApprovalCard struct {
	ID        string
	SessionID string
	Cred      string
	Dest      string // custody destination host[:port] ("" for turn cards)
	Cell      string
	State     string
}

func (h *ApprovalHub) pendingLocked() []ApprovalCard {
	var out []ApprovalCard
	for _, byID := range h.bySession {
		for _, ap := range byID {
			if ap.state == "pending" {
				out = append(out, ApprovalCard{
					ID: ap.id, SessionID: ap.sessionID,
					Cred: ap.cred, Dest: ap.dest, Cell: ap.cell, State: ap.state,
				})
			}
		}
	}
	return out
}

// Pending returns snapshots of all pending cards across sessions
// (CUSTOS V26/V16 test seam: parked-flow observation).
func (h *ApprovalHub) Pending() []ApprovalCard {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pendingLocked()
}

// PendingSnapshot returns snapshots of all pending cards across sessions while executing
// beforeRead under the hub lock (CUSTOS-SPEC §6.4b atomic replay).
func (h *ApprovalHub) PendingSnapshot(beforeRead func()) []ApprovalCard {
	h.mu.Lock()
	defer h.mu.Unlock()
	if beforeRead != nil {
		beforeRead()
	}
	return h.pendingLocked()
}

// Terminal atomically snapshots the hub's terminal record for (sessionID, id)
// under a single lock. Returns found=false for an unknown id or while the
// approval is still pending.
func (h *ApprovalHub) Terminal(sessionID, id string) (state, reason, source string, settledAt time.Time, found bool) {
	if h == nil {
		return "", "", "", time.Time{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	ap, ok := h.bySession[sessionID][id]
	if !ok || ap.state == "pending" || ap.minting {
		return "", "", "", time.Time{}, false
	}
	return ap.state, ap.reason, ap.source, ap.settledAt, true
}

// Reason is the raw hub cause an approval resolved with (ok|denied|
// timed_out|timeout|disconnected|cancelled|shutdown|undeliverable|
// custos_locked|credential_revoked|...). It is not the §6 audit enum;
// audit callers use Terminal, which snapshots the whole record
// atomically, and map it through mapAuditReason.
func (h *ApprovalHub) Reason(sessionID, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	ap, ok := h.bySession[sessionID][id]
	if !ok {
		return ""
	}
	return ap.reason
}

// Source is which surface or hub mechanism caused the terminal
// transition (web|telegram|ctl|custos|timer|shutdown|hub|...) — audit
// attribution A2. Custody cards carry "custos" from registration; other
// cards are empty while pending. Raw hub values may fall outside the §6
// enum; audit callers map them through mapAuditSource.
func (h *ApprovalHub) Source(sessionID, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	ap, ok := h.bySession[sessionID][id]
	if !ok {
		return ""
	}
	return ap.source
}

// Via is which external door channel carried the verdict (web|telegram).
// Empty for non-door resolutions per CUSTOS-SPEC §6.4b.
func (h *ApprovalHub) Via(sessionID, id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()

	ap, ok := h.bySession[sessionID][id]
	if !ok {
		return ""
	}
	return ap.via
}

// NameOf returns the tool name a pending approval was raised for
// (issue #132: the card-minted always-rule path needs the name before
// the card settles; after settlement the approval is gone).
func (h *ApprovalHub) NameOf(id string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ap, ok := h.findLocked(id)
	if !ok {
		return "", false
	}
	return ap.name, true
}

// SessionOf maps an approval id to its session (§7.2: Telegram
// callbacks never name a session; the server resolves it).
func (h *ApprovalHub) SessionOf(id string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	ap, ok := h.findLocked(id)
	if !ok {
		return "", false
	}
	return ap.sessionID, true
}
