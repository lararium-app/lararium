package surface

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lararium-app/lararium/internal/fasti"
	"github.com/lararium-app/lararium/internal/web"
)

// SessionInfo is the wire shape of one session in GET /v1/sessions
// (spec §5: id, created, kind, optional title/parent/model_pin, revision).
// Private is true when the session's audience is scoped (not shared with
// every device); it is omitted otherwise, so clients that predate it see
// an unchanged shape. The audience itself never leaves the server.
type SessionInfo struct {
	ID       string  `json:"id"`
	Created  string  `json:"created"`
	Kind     string  `json:"kind"`
	Title    *string `json:"title,omitempty"`
	Parent   *string `json:"parent,omitempty"`
	ModelPin *string `json:"model_pin,omitempty"`
	Revision int64   `json:"revision"`
	Private  bool    `json:"private,omitempty"`

	audience []string
}

// SessionSource is the storage view the handlers need: list, create,
// configure, delete, and replay session logs. PenatusSource implements it
// over the frozen Penatus file layer.
type SessionSource interface {
	List() ([]SessionInfo, error)
	Create(title string, modelPin string) (SessionInfo, error)
	Events(id string, afterSeq int64, limit int) (events []json.RawMessage, inFlight bool, err error)
	Delete(id string) error
	Configure(id string, modelPin *string, expectedRevision *int64) (SessionInfo, error)
}

// TurnHub is the live-turn view the handlers need: the in_flight flag
// for catch-up (spec §5) and POST /cancel.
type TurnHub interface {
	InFlight(sessionID string) bool
	// CancelTurn cancels the running turn; a non-empty turnID (learned
	// from turn_start) cancels only the turn bearing that id, an empty
	// one keeps the legacy session-scoped behaviour (#345). origin names
	// the channel the stop arrived on so the approvals journal attributes
	// it (#370).
	CancelTurn(sessionID, turnID string, origin CancelOrigin) bool
	// Cancel is the legacy session-scoped form of CancelTurn.
	Cancel(sessionID string) bool
	// Shutdown resolves every pending approval denied:shutdown and
	// cancels every running turn (V12).
	Shutdown()
}

// Server wires the HTTP surface: config, token store, session storage,
// and the turn hub. NewServer builds the handler chain.
type Server struct {
	Cfg      ServeConfig
	Store    *TokenStore
	Sessions SessionSource
	Hub      TurnHub
	Fasti    *fasti.Engine
	// Models is the cached model catalog; nil means the catalog is not
	// configured and model routes answer 503.
	Models ModelCatalog
	// PersonaHome is the hearth home directory holding SOUL.md, IDENTITY.md,
	// USER.md, and MEMORY.md for profile.describe / profile.configure.
	PersonaHome string
	// ProfileAudit is an optional audit callback invoked after profile.configure
	// applies one or more persona file edits (actor, field names, byte deltas only).
	ProfileAudit func(actor string, changes []ProfileAuditChange)
	// Settings is the persisted runtime-setting overlay (settings.json in the
	// hearth home) backing /v1/settings/approvals (CUSTOS-SPEC amendment v19,
	// issue #371). nil means no persistence: GET still answers the
	// config/default tiers; PUT answers 503.
	Settings *SettingsStore
	// ApprovalWindowAudit is an optional audit callback invoked after an
	// accepted approval-window change (amendment v19): the old and new
	// windows, the channel derived from the credential binding, and the
	// server-derived attribution. Wiring lives in cmd/hearthd.
	ApprovalWindowAudit func(oldWindow, newWindow time.Duration, via string, attr CustosAttribution)
	profileMu           sync.Mutex
	// HearthName is the display name served on /v1/health; empty resolves to
	// the hostname label.
	HearthName string
	// OnShutdown is called on shutdown signals before Hub.Shutdown()
	// (NUNTIUS-SPEC §2: bridge stops before hub drops pending approvals).
	OnShutdown func()
	// ShutdownSig is an optional test seam to inject a shutdown signal (issue #259).
	ShutdownSig chan os.Signal
	// ListenReady is an optional test seam closed when the listener is bound (issue #259).
	ListenReady chan struct{}
	// keys is nil until AttachKeys; routes answer 404 without it.
	keys *KeysDeps

	custosMu  sync.RWMutex
	custosReg CustosRegistry

	// approvals bridges turn-approval cards into the custody registry
	// surface (issue #128). nil-safe: routes behave registry-only.
	approvals *ApprovalHub

	policyMu  sync.RWMutex
	policySrc PolicySource

	// connLife is the connector lifecycle state (CONNECTOR-LIFE-SPEC D3-D6):
	// door, committed-shape record, pending add/edit gates, rail pokes.
	connLife connectorLife

	// credSrc backs the /v1/credentials admin routes (CREDHANDLE-SPEC D5);
	// nil answers locked.
	credMu  sync.RWMutex
	credSrc CredentialSource

	// alwaysHook mints the card-minted always-rule when a turn-approval
	// card settles with "always" (issue #132; SURFACE-SPEC §4: always-
	// rules are card-minted). Set by wiring; nil-safe: the verdict then
	// degrades to once, loudly logged.
	alwaysMu           sync.RWMutex
	alwaysHook         func(toolName string) error
	connectorTrustHook func(toolName string) error

	Backup      BackupFunc
	BackupCheck func() error

	// PairStore is the optional pairing storage dependency (issue #184).
	PairStore PairStore
	// Enroll is the optional per-device enrollment code store (DEVICE-RAILS-SPEC D-ENROLL).
	Enroll      EnrollStore
	pairMu      sync.Mutex
	pairLimiter *pairLimiter

	// DeviceAutoApprove bypasses custody cards on device registration (DEVICE-RAILS-SPEC Rev 3).
	DeviceAutoApprove bool

	devicesMu       sync.RWMutex
	devicesDoor     DeviceDoor
	devicesBroker   *deviceBroker
	devicePendingMu sync.Mutex
	devicePending   map[string]*pendingDevice
	devicePokeMu    sync.RWMutex
	devicePokes     map[int64]func()
	devicePokeSeq   int64

	webMu       sync.RWMutex
	webWallet   *web.Wallet
	webIndex    *web.WalletIndex
	webActivity *web.ActivityLogger
	webSignin   *web.SigninManager
	webCfg      web.Config
	webHome     string

	// wsAuthTimeout overrides the 5s auth.hello handshake timeout in tests.
	wsAuthTimeout time.Duration
	// wsWriteTimeout overrides the per-frame WebSocket write deadline in tests.
	wsWriteTimeout time.Duration
	rpcMu          sync.RWMutex
	rpcMethods     map[string]RPCMethodHandler
	rpcSubsMu      sync.RWMutex
	rpcSubs        map[string]map[*RPCConn]*rpcSessionSub
	rpcCustosMu    sync.Mutex
	rpcCustosSubs  map[*RPCConn]*custosRPCSub

	// rpcDeviceConns indexes live RPC connections by bound device id so
	// forgetting a device can terminate its sessions (CUSTOS-SPEC
	// amendment v16, issue #344).
	rpcDeviceMu    sync.Mutex
	rpcDeviceConns map[string]map[*RPCConn]struct{}

	// Daemon-stop plumbing (issue #355): stopCtx is the http.Server base
	// context (cancelled on stop so SSE streams return) and liveConns holds
	// every upgraded WebSocket so stop can close them.
	stopOnce   sync.Once
	stopCtx    context.Context //nolint:containedctx // http.Server BaseContext source, cancelled once on daemon stop
	stopCancel context.CancelFunc
	liveMu     sync.Mutex
	liveConns  map[*RPCConn]struct{}
	liveClosed bool

	verdictWg sync.WaitGroup
}

// Drain waits for all background verdict handlers to complete.
func (s *Server) Drain() {
	s.verdictWg.Wait()
}

// SetWebWallet attaches the session wallet, index, and activity logger to the Server.
func (s *Server) SetWebWallet(w *web.Wallet, idx *web.WalletIndex, act *web.ActivityLogger) {
	s.webMu.Lock()
	defer s.webMu.Unlock()
	s.webWallet = w
	s.webIndex = idx
	s.webActivity = act
}

// SetWebSignin attaches a SigninManager to the Server.
func (s *Server) SetWebSignin(sm *web.SigninManager) {
	s.webMu.Lock()
	defer s.webMu.Unlock()
	s.webSignin = sm
}

// SetWebConfig sets the web configuration.
func (s *Server) SetWebConfig(cfg web.Config) {
	s.webMu.Lock()
	defer s.webMu.Unlock()
	s.webCfg = cfg
}

// SetWebHome sets the base directory for lazily creating web wallet dependencies.
func (s *Server) SetWebHome(home string) {
	s.webMu.Lock()
	defer s.webMu.Unlock()
	s.webHome = home
}

func (s *Server) getWebDeps() (*web.Wallet, *web.WalletIndex, *web.ActivityLogger) {
	s.webMu.Lock()
	defer s.webMu.Unlock()
	if s.webIndex == nil && s.webHome != "" {
		s.webWallet = web.NewWallet(s.webHome, nil)
		s.webIndex = web.NewWalletIndex(s.webHome)
		s.webActivity = web.NewActivityLogger(s.webHome)
	}
	return s.webWallet, s.webIndex, s.webActivity
}

func (s *Server) getWebSignin() *web.SigninManager {
	s.webMu.Lock()
	defer s.webMu.Unlock()
	if s.webSignin == nil && s.webHome != "" {
		if s.webWallet == nil {
			s.webWallet = web.NewWallet(s.webHome, nil)
		}
		host, _, err := net.SplitHostPort(s.Cfg.Listen)
		if err != nil || host == "" {
			host = s.Cfg.Listen
		}
		if host == "" {
			host = "127.0.0.1"
		}

		timeoutS := s.webCfg.Signin.TimeoutS
		if timeoutS <= 0 {
			timeoutS = web.DefaultSigninTimeoutS
		}
		novncDir := s.webCfg.Signin.NoVNCDir
		if novncDir == "" {
			novncDir = web.DefaultNoVNCDir
		}
		viewBaseURL := s.webCfg.Signin.ViewBaseURL

		runner := web.NewRealRunner(s.webHome, web.WithRunnerNoVNCDir(novncDir), web.WithRunnerIsolation(s.webCfg.Isolate))
		s.webSignin = web.NewSigninManager(s.webWallet, runner,
			web.WithTimeout(time.Duration(timeoutS)*time.Second),
			web.WithBindAddr(host),
			web.WithViewBaseURL(viewBaseURL),
			web.WithListenAddr(s.Cfg.Listen),
			web.WithNoVNCDir(novncDir),
		)
	}
	return s.webSignin
}

// SigninManager returns the shared lazily-built sign-in manager so the
// engine's session_login tool and the /signin/ routes operate on one
// instance (one window, one wallet key cache, one card binding).
func (s *Server) SigninManager() *web.SigninManager {
	return s.getWebSignin()
}

func (s *Server) registerSigninRoutes(mux *http.ServeMux) {
	handler := web.NewSigninHTTPHandlerFunc(
		func() *web.SigninManager {
			return s.getWebSignin()
		},
		func(cardID string, allow bool) error {
			if cardID == "" {
				return nil
			}
			if hub := s.approvalsViaRegistry(); hub != nil {
				hub.ResolveFromVia("", cardID, allow, "custos", "signin")
			}
			return nil
		},
	)
	mux.Handle("/signin/", handler)
}

// SetDeviceDoor attaches the device control plane.
func (s *Server) SetDeviceDoor(door DeviceDoor) {
	s.devicesMu.Lock()
	defer s.devicesMu.Unlock()
	s.devicesDoor = door
	broker := newDeviceBroker(s)
	s.devicesBroker = broker
	if door != nil {
		door.SetActionBroker(broker)
	}
}

func (s *Server) getDeviceDoor() DeviceDoor {
	s.devicesMu.RLock()
	defer s.devicesMu.RUnlock()
	return s.devicesDoor
}

// DeviceBroker returns the currently attached ActionBroker, if any.
func (s *Server) DeviceBroker() ActionBroker {
	s.devicesMu.RLock()
	defer s.devicesMu.RUnlock()
	return s.devicesBroker
}

// SetDeviceAutoApprove configures whether device registration is auto-approved without consent cards.
func (s *Server) SetDeviceAutoApprove(auto bool) {
	s.DeviceAutoApprove = auto
}

func (s *Server) deviceAutoApprove() bool {
	return s.DeviceAutoApprove || s.Cfg.DeviceAutoApprove
}

// BackupFunc handles control-socket backup verbs (PENATUS §4.5.3.1).
type BackupFunc func(outAbs string, noConfig bool, progress func(string)) error

// osHostname is a seam so tests can stub the machine hostname lookup.
var osHostname = os.Hostname

// resolveHearthName returns the configured display name, falling back to the
// first DNS label of the hostname so an unconfigured hearth is still
// distinguishable from its siblings on a phone header.
func resolveHearthName(s *Server) string {
	if name := strings.TrimSpace(s.HearthName); name != "" {
		return name
	}
	h, err := osHostname()
	if err != nil {
		return "hearth"
	}
	if label := strings.SplitN(h, ".", 2)[0]; label != "" {
		return label
	}
	return "hearth"
}

func (s *Server) healthHandler(w http.ResponseWriter, _ *http.Request) {
	// Map + marshal (not a literal) because the name is operator-typed text
	// that must always be JSON-escaped.
	writeJSONAny(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": "1.0.0-beta12",
		"name":    resolveHearthName(s),
	})
}

func (s *Server) listSessionsHandler(w http.ResponseWriter, r *http.Request) {
	sessions, err := s.Sessions.List()
	if err != nil {
		log.Printf("surface: list sessions failed: %v", err)
		s.error(w, "internal error", http.StatusInternalServerError)
		return
	}

	writeJSONAny(w, http.StatusOK, visibleSessions(sessions, callerFrom(r.Context())))
}

func (s *Server) createSessionHandler(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title    string `json:"title,omitempty"`
		ModelPin string `json:"model_pin,omitempty"`
		Private  bool   `json:"private,omitempty"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	if req.ModelPin != "" {
		if ok, reason := s.validateModelPin(req.ModelPin); !ok {
			status := http.StatusBadRequest
			if reason == "model_catalog_unavailable" {
				status = http.StatusServiceUnavailable
			}
			s.error(w, reason, status)
			return
		}
	}

	session, err := s.createSession(callerFrom(r.Context()), req.Title, req.ModelPin, req.Private)
	switch {
	case errors.Is(err, errPrivateNeedsIdentity):
		s.error(w, "private_requires_identity", http.StatusBadRequest)
		return
	case errors.Is(err, errAudienceUnsupported):
		s.error(w, "not implemented", http.StatusNotImplemented)
		return
	case err != nil:
		log.Printf("surface: create session failed: %v", err)
		s.error(w, "internal error", http.StatusInternalServerError)
		return
	}

	writeJSONAny(w, http.StatusCreated, session)
}

// errSessionBusy reports a delete refused because a turn is running.
var errSessionBusy = errors.New("session busy")

// sessionDeleteGuard is implemented by the live hub: it makes "no turn is
// running" and "the session is being removed" one atomic claim, so a turn
// cannot register between the in-flight check and the removal.
type sessionDeleteGuard interface {
	BeginDelete(sessionID string) (end func(), ok bool)
}

// deleteSessionExclusive removes session id while holding the hub's delete
// claim, or answers errSessionBusy when a turn is running. A hub without the
// claim (test doubles) falls back to the plain in-flight check.
func (s *Server) deleteSessionExclusive(id string) error {
	if g, ok := s.Hub.(sessionDeleteGuard); ok {
		end, free := g.BeginDelete(id)
		if !free {
			return errSessionBusy
		}
		defer end()
	} else if s.Hub != nil && s.Hub.InFlight(id) {
		return errSessionBusy
	}
	err := s.Sessions.Delete(id)
	if err == nil || errors.Is(err, ErrNoSession) {
		// Runs while the delete claim is held and after the removal: a
		// subscribe that registered before the removal is dropped here, one
		// that registers later finds no session and unregisters itself.
		s.dropRPCSubsFor(id)
	}
	return err
}

// deleteSessionHandler removes a side chat (DELETE /v1/sessions/{id}).
// A turn in flight answers 409 busy; the main session is protected;
// unknown ids are a plain 404.
func (s *Server) deleteSessionHandler(w http.ResponseWriter, id string) {
	if !ValidSessionID(id) {
		s.error(w, "no such session", http.StatusNotFound)
		return
	}
	err := s.deleteSessionExclusive(id)
	switch {
	case errors.Is(err, errSessionBusy):
		s.error(w, "session busy", http.StatusConflict)
	case errors.Is(err, ErrNoSession):
		s.error(w, "no such session", http.StatusNotFound)
	case errors.Is(err, ErrProtectedSession):
		s.error(w, "session is protected", http.StatusForbidden)
	case err != nil:
		log.Printf("surface: delete session failed: %v", err)
		s.error(w, "delete failed", http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) eventsHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/sessions/")
	id = strings.TrimSuffix(id, "/events")

	if !ValidSessionID(id) {
		s.error(w, "not found", http.StatusNotFound)
		return
	}

	afterSeq := int64(0)
	if v := r.URL.Query().Get("after_seq"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed < 0 {
			s.error(w, "invalid after_seq", http.StatusBadRequest)
			return
		}
		afterSeq = parsed
	}

	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			s.error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = parsed
	}

	if limit > 1000 {
		limit = 1000
	}

	events, inFlight, err := s.Sessions.Events(id, afterSeq, limit)
	if err != nil {
		if errors.Is(err, ErrNoSession) {
			s.error(w, "not found", http.StatusNotFound)
			return
		}
		log.Printf("surface: get session events failed: %v", err)
		s.error(w, "internal error", http.StatusInternalServerError)
		return
	}

	writeJSONAny(w, http.StatusOK, map[string]any{
		"events":    events,
		"in_flight": inFlight,
	})
}

func (s *Server) cancelHandler(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/sessions/")
	id = strings.TrimSuffix(id, "/cancel")

	if !ValidSessionID(id) {
		s.error(w, "not found", http.StatusNotFound)
		return
	}

	// #345: optional turn scope. With turn_id present only the turn
	// bearing that id is cancelled — a stale cancel for a previous turn
	// answers the same 404 as "nothing running" and never kills a
	// newly-acquired turn. An absent/empty turn_id keeps the legacy
	// session-scoped cancel for old clients.
	var body struct {
		TurnID string `json:"turn_id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.error(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}

	// #370: attribute the stop to the channel its credential proves —
	// the same server-derived derivation the custody resolve uses. A
	// device-bound credential also carries the enrolled device_id and the
	// observed User-Agent into the approvals journal; nothing here reads
	// anything the body sends.
	origin := CancelOrigin{Via: viaForKind(callerKindFrom(r.Context()))}
	if origin.Via == viaDevice {
		origin.Attr = s.resolveAttribution(callerDeviceIDFrom(r.Context()), r.Header.Get("User-Agent"))
	}

	if s.Hub.CancelTurn(id, body.TurnID, origin) {
		writeJSONBody(w, http.StatusOK, `{"cancelled":true}`)
		return
	}

	s.error(w, "no turn in flight", http.StatusNotFound)
}

func (s *Server) error(w http.ResponseWriter, msg string, code int) {
	writeJSONAny(w, code, map[string]string{"error": msg})
}

// writeJSONAny marshals v first (a marshal failure is a server bug, not
// a client error) and answers with the bytes; a write failure means the
// client is gone and there is nobody left to tell.
func writeJSONAny(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("surface: json marshal failed: %v", err)
		writeJSONBody(w, http.StatusInternalServerError, `{"error":"internal error"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func bodyLimitMiddleware(next http.Handler) http.Handler {
	const maxBody = 1 << 20 // 1 MiB
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBody {
			writeJSONBody(w, http.StatusRequestEntityTooLarge, `{"error":"body too large"}`)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		next.ServeHTTP(w, r)
	})
}
