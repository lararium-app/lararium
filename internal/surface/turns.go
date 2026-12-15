package surface

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	stdlog "log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/lararium-app/lararium/internal/keystore"
	"github.com/lararium-app/lararium/internal/loop"
	"github.com/lararium-app/lararium/internal/penatus"
	"github.com/lararium-app/lararium/internal/router"
	"github.com/lararium-app/lararium/internal/web"
)

// ErrTurnInFlight is returned when a turn is already running for the
// session (spec §5 concurrency gate).
var ErrTurnInFlight = errors.New("turn in flight")

// ErrInvalidSessionID reports a headless turn requested for a session id
// that is not a safe session directory name.
var ErrInvalidSessionID = errors.New("invalid session id")

// ErrSessionGone reports a turn requested for a session that was deleted (or
// is being deleted) between the caller's existence check and the turn's
// registration.
var ErrSessionGone = errors.New("session gone")

// runawayCapBytes aborts a turn that generates this many streamed bytes
// (spec §5: cap enforced engine-side so a disconnected client cannot let
// a runaway loop burn tokens forever).
const runawayCapBytes = 4 << 20

// defaultTurnTimeout is the floor engine ceiling when serve.turn_timeout
// is unset; approvalTurnSlack is the room kept on top of the approval
// window so the turn containing an approval wait still runs its tail
// after the card settles (CUSTOS-SPEC amendment v19).
const (
	defaultTurnTimeout = 5 * time.Minute
	approvalTurnSlack  = 5 * time.Minute
)

// turn is a running engine loop for one session. Only the cancel func is
// stored: the contexts themselves live in the handler's scope.
type turn struct {
	// id is the opaque per-turn identity surfaced on the wire as the
	// turn_start event (#345) and matched by turn-scoped cancel.
	id     string
	cancel context.CancelFunc
}

// newTurnID mints the opaque turn identity ("t_" + 8 hex). crypto/rand
// failing is unrecoverable on any supported platform; if it ever did, an
// empty id simply makes turn-scoped cancels decline (fail-closed) while
// legacy session-scoped cancels keep working.
func newTurnID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return "t_" + hex.EncodeToString(b[:])
}

// Hub runs HTTP-initiated turns through the frozen loop engine, one turn
// per session at a time (spec §5 concurrency gate).
type Hub struct {
	cfg        ServeConfig
	hearthHome string
	maxTokens  int
	// MaxToolCalls is the per-turn executed tool-call cap (0 = loop default).
	MaxToolCalls         int
	compactionTriggerPct int
	tools                []loop.Tool
	// toolSource, when set, contributes dynamic tools (MCP rail,
	// issue #83) merged over the static registry at turn start.
	toolSource atomic.Pointer[func() []loop.Tool]
	router     *router.Router
	ap         *ApprovalHub
	// keys is the live key registry handed to every Session (nil-safe).
	keys *keystore.Registry
	// secrets is the R3 redaction-needle closure handed to every Session
	// (nil = disabled). Surface never imports custos; hearthd supplies it.
	secrets atomic.Pointer[func() []string]
	mu      sync.Mutex
	running map[string]*turn
	// deleting counts session deletions in progress per id. A deletion
	// claims its id under mu (BeginDelete) only while no turn is running,
	// and a turn registers under mu only while no deletion is in progress,
	// so a delete and a turn on the same session never overlap.
	deleting       map[string]int
	singleWriterMu sync.RWMutex
}

// TrySingleWriterLock attempts to acquire the hub's single-writer serialization point non-blockingly (PENATUS §4.5.3.3).
func (h *Hub) TrySingleWriterLock() (func(), bool) {
	if !h.singleWriterMu.TryLock() {
		return nil, false
	}
	return func() {
		h.singleWriterMu.Unlock()
	}, true
}

// SingleWriterLock acquires the hub's single-writer serialization point non-blockingly (PENATUS §4.5.3.1, §4.5.3.3).
func (h *Hub) SingleWriterLock() (func(), bool) {
	return h.TrySingleWriterLock()
}

// RLock acquires the hub's writer RLock (PENATUS §4.5.3.1, M9).
func (h *Hub) RLock() func() {
	h.singleWriterMu.RLock()
	return func() {
		h.singleWriterMu.RUnlock()
	}
}

// AttachKeys gives the hub the live key registry (KEYS-SPEC K6).
func (h *Hub) AttachKeys(r *keystore.Registry) { h.keys = r }

// SetSecrets installs the redaction-needle source for new sessions
// (CREDHANDLE-SPEC R3); nil disables.
func (h *Hub) SetSecrets(f func() []string) {
	if f == nil {
		h.secrets.Store(nil)
		return
	}
	h.secrets.Store(&f)
}

// secretsFn is the closure handed to Session.Secrets: it resolves the
// current source lazily so a later SetSecrets still applies.
func (h *Hub) secretsFn() func() []string {
	return func() []string {
		if f := h.secrets.Load(); f != nil {
			return (*f)()
		}
		return nil
	}
}

// SecretNeedles returns the lazy redaction-needle closure (PROACTIVITY-SPEC D9,
// CREDHANDLE-SPEC R3): it resolves SetSecrets lazily at call time, returning nil
// when unset or after SetSecrets(nil).
func (h *Hub) SecretNeedles() func() []string {
	if h == nil {
		return nil
	}
	return h.secretsFn()
}

// Approvals returns the hub's approval coordinator (NUNTIUS-SPEC §7.1).
func (h *Hub) Approvals() *ApprovalHub { return h.ap }

// AuditApprovalFor maps an engine approval string to the frozen
// SURFACE-SPEC §6 audit object with the "telegram" fallback channel
// (NUNTIUS-SPEC §7.1).
func (h *Hub) AuditApprovalFor(sessionID, approval string) (json.RawMessage, bool) {
	return auditApprovalFor(h.ap, sessionID, approval, "telegram")
}

// ApprovalHub returns the underlying ApprovalHub wired to this turn hub.
func (h *Hub) ApprovalHub() *ApprovalHub {
	if h == nil {
		return nil
	}
	return h.ap
}

// SetFastiVerdictHook registers the fasti proposal verdict hook on the hub's ApprovalHub.
func (h *Hub) SetFastiVerdictHook(hook FastiVerdictHook) {
	if h != nil && h.ap != nil {
		h.ap.SetFastiVerdictHook(hook)
	}
}

// NewHub builds the turn hub. hearthHome is the persona root; session
// logs live under <hearthHome>/sessions/<id> exactly where repl.go puts
// them, so REPL and API see the same logs.
func NewHub(cfg ServeConfig, hearthHome string, maxTokens int, compactionTriggerPct int, tools []loop.Tool, rt *router.Router, ap *ApprovalHub) *Hub {
	// Fill spec defaults here too: callers build the Hub before
	// ListenAndServe, and a zero TurnTimeout would arm an already-expired
	// context on every turn. Normalize only errors on a non-loopback
	// bind without allowed_hosts, which ListenAndServe reports properly.
	_ = cfg.Normalize()
	return &Hub{
		cfg:                  cfg,
		hearthHome:           hearthHome,
		maxTokens:            maxTokens,
		compactionTriggerPct: compactionTriggerPct,
		tools:                tools,
		router:               rt,
		ap:                   ap,
		running:              make(map[string]*turn),
	}
}

// engineTimeout is the effective engine deadline for one turn
// (CUSTOS-SPEC amendment v19): max(serve.turn_timeout, current approval
// window + 5 min slack). A turn may park on a human approval card for the
// whole window, so the ceiling that bounds the wait must follow the
// window; serve.turn_timeout still wins when it is larger. This is the
// single source for all three turn entry points.
func (h *Hub) engineTimeout() time.Duration {
	timeout := h.cfg.TurnTimeout
	if timeout <= 0 {
		timeout = defaultTurnTimeout
	}
	if h.ap != nil {
		if ceiling := h.ap.ApprovalTimeout() + approvalTurnSlack; ceiling > timeout {
			timeout = ceiling
		}
	}
	return timeout
}

// SetToolSource installs a dynamic tool provider merged over the static
// registry at every turn start (nil clears). Names already claimed by a
// static tool lose: the static registry always wins. Safe to call while
// turns run — each turn snapshots the merged list.
func (h *Hub) SetToolSource(src func() []loop.Tool) {
	if src == nil {
		h.toolSource.Store(nil)
		return
	}
	h.toolSource.Store(&src)
}

// currentTools snapshots the static registry plus the dynamic source.
func (h *Hub) currentTools() []loop.Tool {
	fn := h.toolSource.Load()
	if fn == nil {
		return h.tools
	}
	extra := (*fn)()
	if len(extra) == 0 {
		return h.tools
	}
	claimed := make(map[string]bool, len(h.tools))
	for _, t := range h.tools {
		claimed[t.Spec.Name] = true
	}
	out := make([]loop.Tool, 0, len(h.tools)+len(extra))
	out = append(out, h.tools...)
	for _, t := range extra {
		if !claimed[t.Spec.Name] {
			out = append(out, t)
		}
	}
	return out
}

// InFlight reports whether a turn is running for the session (the
// in_flight flag of GET /v1/sessions/{id}/events, spec §5 catch-up).
func (h *Hub) InFlight(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.running[sessionID]
	return ok
}

// BeginDelete claims sessionID for deletion. It reports false while a turn
// is registered for the session; otherwise it returns end, which the caller
// must run once the deletion has finished. Between the two calls no turn can
// register on the session (acquire answers ErrSessionGone), so the
// in-flight check and the removal are one atomic step with respect to turns.
func (h *Hub) BeginDelete(sessionID string) (end func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, busy := h.running[sessionID]; busy {
		return nil, false
	}
	if h.deleting == nil {
		h.deleting = make(map[string]int)
	}
	h.deleting[sessionID]++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.deleting[sessionID]--; h.deleting[sessionID] <= 0 {
			delete(h.deleting, sessionID)
		}
	}, true
}

// acquire registers t as the running turn for sessionID. exists, when
// non-nil, confirms the session is still stored. It runs after t is
// registered: a deletion cannot start while a turn is registered, and one
// already underway is refused here, so a session that passes the check
// cannot be deleted under the turn, and one that fails it is never
// recreated by the turn. ErrTurnInFlight and ErrSessionGone leave nothing
// registered.
func (h *Hub) acquire(sessionID string, t *turn, exists func() bool) error {
	h.mu.Lock()
	if _, ok := h.running[sessionID]; ok {
		h.mu.Unlock()
		return ErrTurnInFlight
	}
	if h.deleting[sessionID] > 0 {
		h.mu.Unlock()
		return ErrSessionGone
	}
	h.running[sessionID] = t
	h.mu.Unlock()

	if exists != nil && !exists() {
		h.release(sessionID)
		return ErrSessionGone
	}
	return nil
}

// release drops the running-turn registration for sessionID.
func (h *Hub) release(sessionID string) {
	h.mu.Lock()
	delete(h.running, sessionID)
	h.mu.Unlock()
}

// Shutdown resolves every pending approval denied:shutdown (source
// "shutdown", A2) and cancels every running turn (V12): a cancelled
// turn commits no partial assistant event, and pending approvals never
// outlive the process.
func (h *Hub) Shutdown() {
	if h.ap != nil {
		h.ap.Shutdown()
	}
	h.mu.Lock()
	turns := make([]*turn, 0, len(h.running))
	for _, t := range h.running {
		turns = append(turns, t)
	}
	h.mu.Unlock()
	for _, t := range turns {
		t.cancel()
	}
}

// Cancel aborts the running turn for the session, if any. This is the
// legacy session-scoped form; wire callers learned of turn identity use
// CancelTurn with the id from turn_start (#345). A zero origin names no
// channel, so cancelled approvals print no via (#370).
func (h *Hub) Cancel(sessionID string) bool {
	return h.CancelTurn(sessionID, "", CancelOrigin{})
}

// CancelTurn is Cancel with an optional turn identity (#345). With a
// non-empty turnID, only the running turn bearing that id is cancelled —
// a stale cancel from a previous turn answers false and can never kill a
// newly-acquired turn (the duplicate-card cascade of #345/#348 starts
// here). An empty turnID keeps the legacy session-scoped behaviour for
// clients that predate turn_start. origin names the channel the stop
// arrived on (#370) so the approvals it stamps journal as
// AUTO-DENIED reason=cancelled via=<origin>; an empty origin prints no
// via. The stamped record keeps the legacy "web" source unchanged: the
// §6 audit never reads a cancelled turn's record (a cancelled turn
// writes no audit line at all), and the door GONE frame names a
// cancelled card by reason alone.
//
// Per SURFACE-SPEC §5 (A5): every approval still pending on that turn
// resolves to denied (internal cause "cancelled") BEFORE the turn's own
// cancellation, so no approval can outlive its turn and a late decision
// POST answers 410. Like every cancelled turn no audit record is written
// — the tool never ran, and the absence of a tool_result IS the record.
func (h *Hub) CancelTurn(sessionID, turnID string, origin CancelOrigin) bool {
	// The turn handle is snapshotted under h.mu, but the fan-out and
	// cancellation run OUTSIDE it: CancelAllFor fires the bridge's
	// terminal hook, whose Telegram card edit can take ~15 s — holding
	// the hub lock across it would freeze every other session. A turn
	// that completes in the window makes both calls no-ops (cancel
	// funcs are idempotent, CancelAllFor sees nothing pending).
	h.mu.Lock()
	t, ok := h.running[sessionID]
	if ok && turnID != "" && t.id != turnID {
		// A cancel for a turn that is not the running one: the caller's
		// view is stale. Same answer as "nothing in flight" — the
		// running turn is left untouched.
		h.mu.Unlock()
		return false
	}
	h.mu.Unlock()
	if !ok {
		return false
	}
	// Order is the fix for the mislabeled-cause race (#81): STAMP the
	// approvals cancelled before tripping the turn's context. Stamping
	// (not releasing) keeps the engine parked — it exits via the context,
	// so no tool_result is committed — and the "cancelled" record is in
	// place before the teardown's deny(disconnected) can overwrite it.
	// Fan-out still runs without holding h.mu (the 15 s card-edit caveat
	// above); a turn that completed before we looked makes both calls
	// no-ops.
	h.ap.MarkCancelledFor(sessionID, "web", origin)
	t.cancel()
	return true
}

// SSE event payload shapes (spec §5). Concrete structs, not map[string]any:
// marshalling them cannot fail and the wire shape stays reviewable.
type deltaPayload struct {
	Text string `json:"text"`
}

type approvalPayload struct {
	ApprovalID  string `json:"approval_id"`
	Name        string `json:"name"`
	ArgsSummary string `json:"args_summary"`
}

type toolStartPayload struct {
	CallID string `json:"call_id"`
	Name   string `json:"name"`
}

type toolDonePayload struct {
	CallID   string `json:"call_id"`
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	Approval string `json:"approval"`
}

type turnDonePayload struct {
	Seq       int64 `json:"seq"`
	InTokens  int   `json:"in_tokens"`
	OutTokens int   `json:"out_tokens"`
}

func rawJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic("surface: rawJSON marshal: " + err.Error())
	}
	return json.RawMessage(b)
}

// payloadJSON marshals a payload struct built in this file; those types
// contain only strings/bools/ints, so Marshal cannot fail.
func payloadJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic("surface: payload marshal: " + err.Error())
	}
	return string(b)
}

// SessionDir is where repl.go keeps every session log: <home>/sessions/<id>
// (main included — it is NOT the hearth root).
func (h *Hub) SessionDir(sessionID string) string {
	return filepath.Join(h.hearthHome, "sessions", sessionID)
}

// turnStream is the SSE writer for one turn: serialized frames, a
// heartbeat, and an exactly-once terminal event (spec §5: every stream
// ends in exactly one turn_done or error).
type turnStream struct {
	w       http.ResponseWriter
	flusher http.Flusher
	quiet   bool
	onEvent func(event, data string)

	writeMu      sync.Mutex
	started      bool
	terminalOnce sync.Once

	hbStop     chan struct{}
	hbDone     chan struct{}
	stopHBOnce sync.Once

	denyAll       func()
	disconnectOnc sync.Once
}

// newQuietTurnStream builds a quiet turnStream for headless execution
// (NUNTIUS-SPEC §7.1): no heartbeat goroutine is started, writeEvent/terminal
// update bookkeeping without writing bytes or touching w/flusher, and denyAll
// fires if disconnected is called.
func newQuietTurnStream(denyAll func()) *turnStream {
	return &turnStream{
		quiet:   true,
		denyAll: denyAll,
	}
}

// newRPCTurnStream builds a turnStream that forwards live turn events to onEvent
// (used by RPC session.event notifications) and runs denyAll once on disconnect.
func newRPCTurnStream(onEvent func(event, data string), denyAll func()) *turnStream {
	return &turnStream{
		onEvent: onEvent,
		denyAll: denyAll,
	}
}

var turnHeartbeat = 5 * time.Second

// newTurnStream starts the heartbeat (a `: ping` comment every 5 s so
// proxies keep the stream warm). The stream is committed with an immediate
// comment frame so the 200 status line reaches the client before the first
// model token; heartbeat write failures fire the disconnect policy once.
// end() guarantees the heartbeat goroutine is DONE before the handler
// returns, so the ResponseWriter is never touched after that point. denyAll
// fires once when the listener dies.
func newTurnStream(w http.ResponseWriter, flusher http.Flusher, denyAll func()) *turnStream {
	ts := &turnStream{w: w, flusher: flusher, hbStop: make(chan struct{}), hbDone: make(chan struct{}), denyAll: denyAll}
	go func() {
		defer close(ts.hbDone)
		ticker := time.NewTicker(turnHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				ts.writeMu.Lock()
				if _, err := w.Write([]byte(": ping\n\n")); err != nil {
					ts.writeMu.Unlock()
					ts.disconnected()
					return
				}
				flusher.Flush()
				ts.writeMu.Unlock()
			case <-ts.hbStop:
				return
			}
		}
	}()
	ts.writeMu.Lock()
	var writeErr error
	if !ts.quiet {
		_, writeErr = w.Write([]byte(": open\n\n"))
		flusher.Flush()
		ts.started = true
	}
	ts.writeMu.Unlock()
	if writeErr != nil {
		ts.disconnected()
	}
	return ts
}

// writeEvent emits one SSE frame or invokes the RPC event sink.
func (ts *turnStream) writeEvent(event, data string) {
	ts.writeMu.Lock()
	defer ts.writeMu.Unlock()
	ts.started = true
	if ts.quiet {
		return
	}
	if ts.onEvent != nil {
		ts.onEvent(event, data)
		return
	}
	_, _ = ts.w.Write([]byte("event: " + event + "\n"))
	_, _ = ts.w.Write([]byte("data: " + data + "\n\n"))
	ts.flusher.Flush()
}

// terminal closes the stream with exactly one terminal event.
func (ts *turnStream) terminal(event, data string) {
	ts.terminalOnce.Do(func() { ts.writeEvent(event, data) })
}

// fail is the generic terminal error frame.
func (ts *turnStream) fail() {
	ts.terminal("error", `{"error":"turn failed"}`)
}

// failPreStream answers a setup failure: plain JSON 500 while no SSE
// frame has gone out yet, terminal error frame once the stream exists.
func (ts *turnStream) failPreStream(w http.ResponseWriter) {
	ts.writeMu.Lock()
	started := ts.started
	ts.writeMu.Unlock()
	if started {
		ts.fail()
		return
	}
	if ts.quiet || w == nil {
		ts.fail()
		return
	}
	writeJSONBody(w, http.StatusInternalServerError, `{"error":"turn failed"}`)
}

// disconnected fires the disconnect policy once: pending approvals die
// with the listener (spec §5).
func (ts *turnStream) disconnected() {
	ts.disconnectOnc.Do(ts.denyAll)
}

// end stops the heartbeat and waits for the writer goroutine to drain.
func (ts *turnStream) end() {
	if ts.quiet || ts.hbStop == nil {
		return
	}
	ts.stopHBOnce.Do(func() { close(ts.hbStop) })
	<-ts.hbDone
}

// HandleMessage serves POST /v1/sessions/{id}/messages: one streamed
// turn ending in exactly one terminal event (delta*/tool_*/
// approval_request/turn_done|error), per spec §5.
func (h *Hub) HandleMessage(w http.ResponseWriter, r *http.Request, sessionID string) {
	h.HandleMessageGated(w, r, sessionID, nil)
}

// HandleMessageGated is HandleMessage with a session-existence gate: exists
// is consulted after the turn is registered (see acquire), and a session it
// reports gone answers 404 before any SSE bytes. nil skips the check — the
// main session, which its first turn creates, passes nil.
func (h *Hub) HandleMessageGated(w http.ResponseWriter, r *http.Request, sessionID string, exists func() bool) {
	// Body first: a bad request must fail as plain JSON before any SSE
	// bytes exist.
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONBody(w, http.StatusBadRequest, `{"error":"invalid request body"}`)
		return
	}
	if strings.TrimFunc(req.Text, unicode.IsSpace) == "" {
		writeJSONBody(w, http.StatusBadRequest, `{"error":"empty message text"}`)
		return
	}

	// Atomic gate: check-and-install before writing any response.
	// Two contexts (spec §5 disconnect policy): the ENGINE survives
	// client disconnect — the model call completes and persists (P3),
	// bounded only by the effective engine ceiling (amendment v19: at
	// least the approval window + slack), so it deliberately does NOT
	// inherit r.Context(). The WRITER/approvals side dies with the request.
	engineCtx, cancelEngine := context.WithTimeout(context.Background(), h.engineTimeout())
	reqCtx, cancelReq := context.WithCancel(r.Context())
	t := &turn{id: newTurnID(), cancel: func() { cancelReq(); cancelEngine() }}
	switch err := h.acquire(sessionID, t, exists); {
	case errors.Is(err, ErrSessionGone):
		cancelEngine()
		cancelReq()
		writeJSONBody(w, http.StatusNotFound, `{"error":"not found"}`)
		return
	case err != nil:
		cancelEngine()
		cancelReq()
		writeJSONBody(w, http.StatusConflict, `{"error":"turn in flight"}`)
		return
	}

	defer func() {
		h.release(sessionID)
		cancelEngine()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONBody(w, http.StatusInternalServerError, `{"error":"streaming unsupported"}`)
		return
	}

	ts := newTurnStream(w, flusher, func() {
		// A1 presence: the web channel dies; each pending approval
		// survives only if a live Telegram card covers it.
		h.ap.DisconnectFor(sessionID)
	})
	defer ts.end()

	// Disconnect policy: the request context dying means the listener
	// is gone — deny pending approvals.
	go func() {
		<-reqCtx.Done()
		ts.disconnected()
	}()

	h.runTurn(engineCtx, reqCtx, w, ts, t, sessionID, req.Text)
}

// RunHeadlessTurn runs one turn with no SSE listener (NUNTIUS-SPEC
// §7.1): events are dropped, persistence and approvals are unchanged.
// channel names the src channel for msg events and audit fallback
// ("telegram"). The running-map gate is shared with web turns: a
// session already in flight returns ErrTurnInFlight. ctx bounds the
// engine like the effective engine ceiling does for web (use min of ctx
// and h.engineTimeout()).
func (h *Hub) RunHeadlessTurn(ctx context.Context, sessionID, text, channel string, updateID int64, onDelta func(string)) error {
	// Sink guard: the session id becomes a directory under <home>/sessions.
	// The scheduler's create paths validate it, but a row already on disk
	// (or any future caller) must not be able to steer the join out of
	// the sessions root.
	if !penatus.ValidSessionDirName(sessionID) {
		return ErrInvalidSessionID
	}
	engineCtx, cancelEngine := context.WithTimeout(ctx, h.engineTimeout())
	defer cancelEngine()

	reqCtx := engineCtx
	t := &turn{id: newTurnID(), cancel: cancelEngine}

	// No existence gate: a headless turn creates its own session directory
	// on demand (cron-<id>, goal-<id>), and those ids are never deletable.
	if err := h.acquire(sessionID, t, nil); err != nil {
		return err
	}
	defer h.release(sessionID)

	ts := newQuietTurnStream(func() {
		h.ap.DisconnectFor(sessionID)
	})
	defer ts.end()

	return h.executeTurn(engineCtx, reqCtx, nil, ts, t, sessionID, text, channel, channel, updateID, onDelta)
}

// StartRPCTurn validates and starts an asynchronous turn initiated by sessions.send over WebSocket RPC (RPC-SPEC §4, §7.2).
// connCtx is the long-lived connection context of the originating RPCConn (Translation note #1):
// if the WebSocket connection closes mid-turn, pending approvals are denied immediately via DisconnectFor,
// whereas the turn engine itself persists bounded only by the effective
// engine ceiling (h.engineTimeout()).
func (h *Hub) StartRPCTurn(connCtx context.Context, sessionID, text string, onEvent func(event, data string)) error {
	return h.StartRPCTurnGated(connCtx, sessionID, text, onEvent, nil)
}

// StartRPCTurnGated is StartRPCTurn with the session-existence gate of
// HandleMessageGated; a session it reports gone returns ErrSessionGone and
// starts nothing.
func (h *Hub) StartRPCTurnGated(connCtx context.Context, sessionID, text string, onEvent func(event, data string), exists func() bool) error {
	engineCtx, cancelEngine := context.WithTimeout(context.Background(), h.engineTimeout())
	reqCtx, cancelReq := context.WithCancel(connCtx)
	t := &turn{id: newTurnID(), cancel: func() { cancelReq(); cancelEngine() }}

	if err := h.acquire(sessionID, t, exists); err != nil {
		cancelEngine()
		cancelReq()
		return err
	}

	ts := newRPCTurnStream(onEvent, func() {
		h.ap.DisconnectFor(sessionID)
	})

	go func() {
		defer func() {
			ts.end()
			h.release(sessionID)
			cancelReq()
			cancelEngine()
		}()

		go func() {
			<-reqCtx.Done()
			if connCtx.Err() != nil {
				ts.disconnected()
			}
		}()

		_ = h.executeTurn(engineCtx, reqCtx, nil, ts, t, sessionID, text, "api", "web", 0, nil)
	}()

	return nil
}

// runTurn executes one engine loop and streams its events; when it
// returns, exactly one terminal event has left the stream.
func (h *Hub) runTurn(engineCtx, reqCtx context.Context, w http.ResponseWriter, ts *turnStream, t *turn, sessionID, text string) {
	_ = h.executeTurn(engineCtx, reqCtx, w, ts, t, sessionID, text, "api", "web", 0, nil)
}

func (h *Hub) executeTurn(
	engineCtx, reqCtx context.Context,
	w http.ResponseWriter,
	ts *turnStream,
	t *turn,
	sessionID, text, srcChannel, turnFallback string,
	updateID int64,
	userOnDelta func(string),
) error {
	approver := func(name, argsSummary string) (bool, string) {
		// Spec §5 + NUNTIUS-SPEC A1: an approval needs at least one
		// live approver channel — this SSE listener or the polling
		// bridge. The hub probes presence and applies the deny rule.
		// The decision is awaited from ANY channel; reqCtx no longer
		// short-circuits it.
		webLive := !ts.quiet && reqCtx.Err() == nil
		id, decisionCh := h.ap.RegisterTurn(sessionID, t.id, name, argsSummary, webLive, func(approvalID string) {
			ts.writeEvent("approval_request", payloadJSON(approvalPayload{
				ApprovalID:  approvalID,
				Name:        name,
				ArgsSummary: argsSummary,
			}))
		})
		select {
		case decision := <-decisionCh:
			return decision, id
		case <-engineCtx.Done():
			return false, id
		}
	}

	// Runaway cap: count streamed deltas; abort the engine (not just the
	// writer) at 4 MiB and persist nothing further.
	var genBytes int
	onDelta := func(delta string) {
		genBytes += len(delta)
		if genBytes > runawayCapBytes {
			ts.fail()
			t.cancel() // aborts engine AND writer; no assistant event
			return
		}
		ts.writeEvent("delta", payloadJSON(deltaPayload{Text: delta}))
		if userOnDelta != nil {
			userOnDelta(delta)
		}
	}

	// loop's OnTool carries no call id; the approval string is unique per
	// call ("approved:a_…"/"denied:a_…"), so it doubles as the correlation
	// key the client matches tool_start against tool_done with.
	onTool := func(phase, name, approval string, ok bool) {
		switch phase {
		case "start":
			ts.writeEvent("tool_start", payloadJSON(toolStartPayload{CallID: approval, Name: name}))
		case "done":
			ts.writeEvent("tool_done", payloadJSON(toolDonePayload{
				CallID:   approval,
				Name:     name,
				OK:       ok,
				Approval: approval,
			}))
		}
	}

	h.singleWriterMu.RLock()
	defer h.singleWriterMu.RUnlock()

	sessDir := h.SessionDir(sessionID)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		ts.failPreStream(w)
		return err
	}

	log, err := penatus.OpenLog(sessDir)
	if err != nil {
		ts.failPreStream(w)
		return err
	}

	sys, _, _ := loop.SystemPrompt(h.hearthHome)

	chatProfile := h.resolveSessionChatProfile(sessDir, sessionID)

	sess := &loop.Session{
		Secrets:        h.secretsFn(),
		MaxTokens:      h.maxTokens,
		MaxToolCalls:   h.MaxToolCalls,
		OnTool:         onTool,
		Log:            log,
		Sys:            sys,
		Router:         h.router,
		ChatProfile:    chatProfile,
		CompactProfile: "compact",
		TriggerPct:     h.compactionTriggerPct,
		Keys:           h.keys,
		SrcChannel:     srcChannel,
		UpdateID:       updateID,
		AuditApproval: func(approval string) (json.RawMessage, bool) {
			return auditApprovalFor(h.ap, sessionID, approval, turnFallback)
		},
	}

	// engineCtx is intentionally not r.Context(): the turn persists after
	// client disconnect (spec §5 P3), bounded by turn_timeout only.
	// The web layer's act gate resolves its approver from ctx so gated
	// acts surface the same approval cards this machinery raises for
	// untrusted tools.
	engineCtx = web.ContextWithApprover(engineCtx, approver)
	engineCtx = web.ContextWithDenialAudit(engineCtx, func(approval string) (json.RawMessage, bool) {
		return auditApprovalFor(h.ap, sessionID, approval, turnFallback)
	})
	// Scheduled sessions are long-lived and tick unattended: bound the
	// prompt BEFORE the turn too, so a transcript that grew past the
	// trigger (or whose last turn failed) is compacted instead of failing
	// every tick forever (issue #292).
	if isScheduledChannel(srcChannel) {
		h.maybeCompact(engineCtx, sess, sessionID)
	}
	// #345: turn identity on the wire. The client must be able to cancel
	// THIS turn — emitted before the engine runs so it is always the
	// first event of a turn stream (SSE and RPC alike).
	ts.writeEvent("turn_start", payloadJSON(map[string]string{"turn_id": t.id}))

	_, err = sess.RunTurnTools(engineCtx, text, onDelta, h.currentTools(), approver)
	if err != nil {
		if reason, ok := router.ProviderErrorReason(err); ok {
			stdlog.Printf("hearthd serve: turn on %s failed: %s", sessionID, reason) //nolint:gosec // sessionID is regex-validated (spec §4), reason is formatted
			asstFields := map[string]json.RawMessage{
				"role":  rawJSON("assistant"),
				"text":  rawJSON(""),
				"error": rawJSON(reason),
			}
			if updateID != 0 {
				asstFields["update_id"] = rawJSON(updateID)
			}
			_ = log.Append(penatus.Event{
				T:      "msg",
				TS:     time.Now().UTC().Format(time.RFC3339),
				Fields: asstFields,
			})
			ts.terminal("error", payloadJSON(map[string]string{"error": reason}))
			return err
		}
		stdlog.Printf("hearthd serve: turn on %s failed: %v", sessionID, err) //nolint:gosec // sessionID is regex-validated (spec §4), err is ours
		ts.fail()
		return err
	}

	// seq + token usage come from the assistant msg event loop just
	// appended (loop exposes usage there; we never touch loop).
	seq, inTok, outTok := lastAssistantUsage(log)

	ts.terminal("turn_done", payloadJSON(turnDonePayload{
		Seq:       seq,
		InTokens:  inTok,
		OutTokens: outTok,
	}))

	// Post-turn compaction check (issue #269; REPL parity, spec §3:
	// after completed turns only). Runs after the terminal event has left
	// the stream so the client never waits on it; the running-map slot and
	// single-writer lock are still held, so no other turn can touch the
	// log meanwhile. Failure is logged and never fails the finished turn.
	h.maybeCompact(engineCtx, sess, sessionID)
	return nil
}

// isScheduledChannel reports whether a turn's source channel is a
// fasti-scheduled one (cron job, goal, heartbeat).
func isScheduledChannel(ch string) bool {
	return ch == "cron" || ch == "goal" || ch == "heartbeat"
}

// maybeCompact runs the session's post-turn compaction trigger under a
// bounded context detached from the turn's cancellation (the turn has
// already committed; a disconnecting client must not kill the cleanup)
// while still inheriting the turn's context values. Under-trigger turns
// return cheaply with no effect.
func (h *Hub) maybeCompact(parent context.Context, sess *loop.Session, sessionID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 60*time.Second)
	defer cancel()
	if _, err := sess.MaybeCompact(ctx); err != nil {
		stdlog.Printf("hearthd serve: compaction on %s failed: %v", sessionID, err) //nolint:gosec // sessionID is regex-validated (spec §4), err is ours
	}
}

// lastAssistantUsage reads seq and token usage off the newest assistant
// msg event in the log (the one RunTurnTools just appended).
func lastAssistantUsage(log *penatus.Log) (seq int64, inTok, outTok int) {
	for _, ev := range log.Live() {
		if ev.T != "msg" {
			continue
		}
		var f struct {
			Role  string `json:"role"`
			Usage struct {
				In  int `json:"in"`
				Out int `json:"out"`
			} `json:"usage"`
		}
		b, merr := ev.MarshalJSON()
		if merr != nil {
			continue
		}
		if err := json.Unmarshal(b, &f); err != nil {
			continue
		}
		if f.Role == "assistant" {
			seq, inTok, outTok = ev.Seq, f.Usage.In, f.Usage.Out
		}
	}
	return seq, inTok, outTok
}

// auditApprovalFor maps the engine approval string ("auto" |
// "approved:<id>" | "denied:<id>") to the frozen SURFACE-SPEC §6 audit
// object. When a hub terminal record exists for the approval id,
// decision, reason, and source come exclusively from that record
// (A2/A8 authority); the engine prefix is a fallback only for approvals
// settled outside a hub (REPL nick, no-approver). Explicit decisions
// carry reason "ok" with the deciding surface as source; non-verdict
// terminal causes map onto the frozen enum (fail-safe to "cancelled").
// turnFallback names the turn's channel ("web" here, "telegram" for
// nuntius, "repl" for the REPL) and covers trusted tools (reason
// "not_required").
func auditApprovalFor(ap *ApprovalHub, sessionID, approval, turnFallback string) (json.RawMessage, bool) {
	decision, reason, source := "allowed", "not_required", turnFallback
	var (
		prefixDecision string
		id             string
		hasPrefix      bool
	)
	switch {
	case approval == "auto" || approval == "":
	case strings.HasPrefix(approval, "approved:"):
		prefixDecision = "allowed"
		id = strings.TrimPrefix(approval, "approved:")
		hasPrefix = true
	case strings.HasPrefix(approval, "denied:"):
		prefixDecision = "denied"
		id = strings.TrimPrefix(approval, "denied:")
		hasPrefix = true
	default:
		// A8 fail-closed: a malformed approval string is not evidence that
		// no approval was required; audit it as a cancelled denial instead
		// of failing open as allowed/not_required.
		decision, reason = "denied", "cancelled"
	}

	if hasPrefix {
		var found bool
		if id != "" && id != "none" && ap != nil {
			var hubState, hubReason, hubSource string
			hubState, hubReason, hubSource, _, found = ap.Terminal(sessionID, id)
			if found {
				decision = "denied"
				if hubState == "approved" {
					decision = "allowed"
				}
				reason = mapAuditReason(hubState, hubReason)
				source = hubSource
				if source == "" {
					source = turnFallback
				}
				if decision != prefixDecision {
					stdlog.Printf("surface: audit authority mismatch session=%s approval=%s engine=%s hub=%s", logSanitize(sessionID), logSanitize(id), prefixDecision, decision) //nolint:gosec // logSanitize neutralizes control chars
				}
			}
		}
		if !found {
			decision = prefixDecision
			if prefixDecision == "allowed" {
				reason = "ok"
			} else {
				reason = "disconnected"
			}
		}
	}

	// A8(iv): every path (hub record, engine-prefix fallback, trusted
	// tool, malformed string) confines source to the frozen enum; the
	// turn channel is caller-supplied (headless task kinds) and is not
	// trusted to be an enum member.
	if mapped := mapAuditSource(source); mapped != source {
		if source != "" {
			stdlog.Printf("surface: audit source %q outside frozen §6 enum mapped to hub (session=%s approval=%s)", logSanitize(source), logSanitize(sessionID), logSanitize(approval))
		}
		source = mapped
	}

	obj, err := json.Marshal(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
		Source   string `json:"source"`
	}{decision, reason, source})
	if err != nil {
		return nil, false
	}
	return obj, true
}

// mapAuditReason maps a hub terminal (state, reason) pair onto the frozen
// SURFACE-SPEC §6 audit reason enum (including amendment A8). Explicit
// verdicts map to "ok" only when state and reason agree (approved/ok,
// denied/denied — A2/V7); a verdict-shaped reason on a state that cannot
// carry one fails safe to "cancelled", never "ok". The custody lock/revoke
// family keeps its own members so the model-facing denial guidance can name
// the custos door; any other unmapped or non-verdict hub cause fails safe to
// "cancelled" and never leaks a raw string.
func mapAuditReason(state, hubReason string) string {
	switch hubReason {
	case "ok":
		if state == "approved" {
			return "ok"
		}
		return "cancelled"
	case "denied":
		if state == "denied" {
			return "ok"
		}
		return "cancelled"
	case "timed_out", "timeout":
		return "timeout"
	case "shutdown":
		return "shutdown"
	case "undeliverable":
		return "undeliverable"
	case "disconnected":
		return "disconnected"
	case "custos_locked":
		return "custos_locked"
	case "credential_revoked":
		return "credential_revoked"
	default:
		return "cancelled"
	}
}

// auditSourceEnum is the frozen SURFACE-SPEC §6 source enum plus the three
// headless-turn channels (cron, goal, heartbeat) that the wire has carried
// since headless turns shipped; A8 ratifies them explicitly.
var auditSourceEnum = map[string]bool{
	"repl": true, "web": true, "telegram": true, "ctl": true,
	"custos": true, "timer": true, "shutdown": true, "hub": true,
	"cron": true, "goal": true, "heartbeat": true,
}

// mapAuditSource keeps the §6 source field inside its enum: enumerated
// values pass through, everything else (hub-internal causes such as
// "listener_closed", "server_closed", "surface") fails safe to "hub". The
// caller logs the raw value before mapping so the ledger line stays
// attributable.
func mapAuditSource(source string) string {
	if auditSourceEnum[source] {
		return source
	}
	return "hub"
}

// SetConnectorTrustHook registers the minter hook called when an approval card
// is resolved with scope "connector" (issue #142).
func (h *Hub) SetConnectorTrustHook(hook func(toolName string) error) {
	if h.ap != nil {
		h.ap.SetConnectorTrustHook(hook)
	}
}

// HandleApproval serves POST /v1/sessions/{id}/approvals/{aid}: resolves
// a pending approval (allow|deny) with optional scope parameter (connector).
// 200 resolved, 400 bad request, 404 unknown, 410 already resolved (spec §5
// approval state machine, issue #142).
func (h *Hub) HandleApproval(w http.ResponseWriter, r *http.Request, sessionID, approvalID string) {
	var req struct {
		Decision string `json:"decision"`
		Scope    string `json:"scope"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONBody(w, http.StatusBadRequest, `{"error":"invalid request body"}`)
		return
	}

	scope := req.Scope
	if scope == "" {
		scope = r.URL.Query().Get("scope")
	}

	if req.Decision != "allow" && scope != "" {
		writeJSONBody(w, http.StatusBadRequest, `{"error":"cannot combine scope with deny"}`)
		return
	}

	if scope != "" && scope != "connector" {
		writeJSONBody(w, http.StatusBadRequest, `{"error":"invalid scope"}`)
		return
	}

	code, err := h.ap.ResolveScopeVia(sessionID, approvalID, req.Decision == "allow", "web", "", scope)
	switch code {
	case 200:
		writeJSONBody(w, http.StatusOK, `{"ok":true}`)
	case 400:
		errMsg := "invalid request"
		if err != nil {
			errMsg = err.Error()
		}
		writeJSONAny(w, http.StatusBadRequest, map[string]string{"error": errMsg})
	case 404:
		writeJSONBody(w, http.StatusNotFound, `{"error":"not found"}`)
	case 410:
		writeJSONBody(w, http.StatusGone, `{"error":"already resolved"}`)
	default:
		errMsg := "internal error"
		if err != nil {
			errMsg = err.Error()
		}
		writeJSONAny(w, code, map[string]string{"error": errMsg})
	}
}

// resolveSessionChatProfile reads <sessDir>/session.json and returns
// "pin:<ref>" when the session pins a model whose profile is registered on
// h.router. Missing/corrupt headers or unregistered profiles fall back to ""
// (default "chat" profile) so a turn never fails due to config drift.
func (h *Hub) resolveSessionChatProfile(sessDir, sessionID string) string {
	data, err := os.ReadFile(filepath.Join(sessDir, "session.json"))
	if err != nil {
		return ""
	}
	var header penatus.SessionHeader
	if err := json.Unmarshal(data, &header); err != nil {
		return ""
	}
	if header.ModelPin == nil || *header.ModelPin == "" {
		return ""
	}
	ref := *header.ModelPin
	profile := "pin:" + ref
	if h.router != nil && h.router.HasProfile(profile) {
		return profile
	}
	stdlog.Printf("hearthd serve: session %s pinned to %q but profile %q is not registered; falling back to default chat profile", sessionID, ref, profile) //nolint:gosec // sessionID is regex-validated
	return ""
}
