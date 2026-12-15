package surface

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/lararium-app/lararium/web"
)

// NewServer wires all routes behind the Host gate and the body limit.
// The inner mux owns dispatch; the returned handler is the full chain —
// never register the mux inside itself (that self-recurses on any
// unmatched path).
func NewServer(s *Server) http.Handler {
	s.registerDefaultRPCMethods()
	mux := http.NewServeMux()

	// Static routes (no auth; Host gate still applies).
	RegisterStatic(mux, web.FS)

	// Health endpoint (no auth).
	mux.HandleFunc("/v1/health", s.healthHandler)

	// WebSocket JSON-RPC transport endpoint (auth happens in-band via auth.hello; RPC-SPEC §2).
	mux.HandleFunc("/v1/ws", s.wsHandler)

	// Pairing endpoint (no auth; issue #184).
	mux.HandleFunc("/v1/pair", s.pairHandler)

	// Guided sign-in window routes: /signin/v/<token>, /signin/api/<token>/...
	// Mounted outside /v1/ as auth-exempt from BearerAuth: protected by the 256-bit
	// ephemeral token itself and token TTL so paired mobile/browser viewers can open the link directly.
	// HostGate and cleanPathGate still apply.
	s.registerSigninRoutes(mux)

	// Everything under /v1/ requires a bearer token.
	mux.Handle("/v1/", BearerAuth(s.Store)(http.HandlerFunc(s.dispatch)))

	// Host gate first, then reject unclean paths before the mux can
	// 301 them (spec V4: fuzzed ids get a direct 404, no redirect dance).
	return HostGate(s.Cfg.AllowedHosts)(bodyLimitMiddleware(cleanPathGate(mux)))
}

// cleanPathGate answers dot-segment and double-slash paths with a JSON
// 404. Without it, net/http's mux issues a 301 to the cleaned path,
// which leaks redirect noise on every fuzzed id (spec V4).
func cleanPathGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p != "" && p != path.Clean(p) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// dispatch routes authenticated /v1/ requests.
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/keys" || strings.HasPrefix(r.URL.Path, "/v1/keys/") {
		if s.dispatchKeys(w, r) {
			return
		}
	}
	if r.URL.Path == "/v1/custos/cards" || strings.HasPrefix(r.URL.Path, "/v1/custos/cards/") {
		if s.dispatchCustos(w, r) {
			return
		}
	}
	if r.URL.Path == "/v1/mcp/connectors" || r.URL.Path == "/v1/mcp/connector-form" ||
		strings.HasPrefix(r.URL.Path, "/v1/mcp/connectors/") {
		s.dispatchMCPConnectors(w, r)
		return
	}
	if r.URL.Path == "/v1/web/sessions" || strings.HasPrefix(r.URL.Path, "/v1/web/sessions/") {
		s.dispatchWebSessions(w, r)
		return
	}
	if r.URL.Path == "/v1/settings/approvals" {
		s.settingsApprovalsHandler(w, r)
		return
	}
	if r.URL.Path == "/v1/policy/rules" || strings.HasPrefix(r.URL.Path, "/v1/policy/rules/") {
		if s.dispatchPolicy(w, r) {
			return
		}
	}
	if r.URL.Path == "/v1/credentials" || strings.HasPrefix(r.URL.Path, "/v1/credentials/") {
		s.dispatchCredentials(w, r)
		return
	}
	if r.URL.Path == "/v1/devices" || strings.HasPrefix(r.URL.Path, "/v1/devices/") {
		s.dispatchDevices(w, r)
		return
	}
	if r.URL.Path == "/v1/fasti" || strings.HasPrefix(r.URL.Path, "/v1/fasti/") {
		s.dispatchFasti(w, r)
		return
	}
	if r.URL.Path == "/v1/models" {
		if r.Method != http.MethodGet {
			s.error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.modelsHandler(w)
		return
	}
	if r.URL.Path == "/v1/sessions" {
		switch r.Method {
		case http.MethodGet:
			s.listSessionsHandler(w, r)
		case http.MethodPost:
			s.createSessionHandler(w, r)
		default:
			s.error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	if strings.HasPrefix(r.URL.Path, "/v1/sessions/") {
		s.dispatchSession(w, r)
		return
	}
	s.error(w, "not found", http.StatusNotFound)
}

// dispatchSession handles /v1/sessions/{id}/... subroutes.
func (s *Server) dispatchSession(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/sessions/")

	// Audience gate (SURFACE-SPEC §4b): a session the caller may not see
	// answers exactly what this path answers for an unknown id, before any
	// handler acts on it.
	if id, _, _ := strings.Cut(rest, "/"); ValidSessionID(id) && !s.sessionVisibleTo(callerFrom(r.Context()), id) {
		switch {
		case id == rest && r.Method == http.MethodDelete:
			s.error(w, "no such session", http.StatusNotFound)
		case strings.HasSuffix(rest, "/cancel") && r.Method == http.MethodPost:
			s.error(w, "no turn in flight", http.StatusNotFound)
		default:
			s.error(w, "not found", http.StatusNotFound)
		}
		return
	}

	switch {
	case rest == "":
		s.error(w, "not found", http.StatusNotFound)
	case !strings.Contains(rest, "/") && r.Method == http.MethodDelete:
		s.deleteSessionHandler(w, rest)
	case !strings.Contains(rest, "/") && r.Method == http.MethodPatch:
		s.patchSessionHandler(w, r, rest)
	case strings.HasSuffix(rest, "/events") && r.Method == http.MethodGet:
		s.eventsHandler(w, r)
	case strings.HasSuffix(rest, "/cancel") && r.Method == http.MethodPost:
		s.cancelHandler(w, r)
	case strings.HasSuffix(rest, "/messages") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(rest, "/messages")
		if !ValidSessionID(id) {
			s.error(w, "not found", http.StatusNotFound)
			return
		}
		// A turn creates its session directory on demand, so an id that
		// names no session must be refused here, before the turn gate and
		// before any SSE bytes. main is the exception: the first turn on
		// a fresh hearth creates it.
		if id != "main" && !s.sessionExists(id) {
			s.error(w, "not found", http.StatusNotFound)
			return
		}
		hub, ok := s.Hub.(*Hub)
		if !ok {
			s.error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		// The check above only fails fast: the gate is re-run inside the
		// hub's registration step, after the body is read, so a delete in
		// between cannot let this turn recreate the session.
		var exists func() bool
		if id != "main" {
			exists = func() bool { return s.sessionExists(id) }
		}
		hub.HandleMessageGated(w, r, id, exists)
	case strings.Contains(rest, "/approvals/") && r.Method == http.MethodPost:
		parts := strings.SplitN(rest, "/approvals/", 2)
		if len(parts) != 2 || parts[1] == "" {
			s.error(w, "not found", http.StatusNotFound)
			return
		}
		if !ValidSessionID(parts[0]) || !ValidApprovalID(parts[1]) {
			s.error(w, "not found", http.StatusNotFound)
			return
		}
		hub, ok := s.Hub.(*Hub)
		if !ok {
			s.error(w, "not implemented", http.StatusNotImplemented)
			return
		}
		hub.HandleApproval(w, r, parts[0], parts[1])
	default:
		s.error(w, "not found", http.StatusNotFound)
	}
}

// newHTTPServer creates the http.Server with configured timeouts (M17)
// and connection local address plumbing (M18).
func (s *Server) newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second, // bounds slow-body requests (M17)
		IdleTimeout:       120 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, http.LocalAddrContextKey, c.LocalAddr())
		},
		// BaseContext lets a daemon stop cancel every request context at once
		// so open SSE streams return (issue #355).
		BaseContext: func(net.Listener) context.Context { return s.shutdownContext() },
		// WriteTimeout is deliberately zero: Go's http.Server does not support WriteIdleTimeout;
		// WriteTimeout bounds the entire response write duration, which would terminate long-lived
		// SSE turn streams (/v1/sessions/{id}/messages) and custody card feeds (/v1/custos/cards/events).
	}
}

// ListenAndServe normalizes config, binds, and serves until failure.
// Timeouts are set on the http.Server (gosec G114) EXCEPT WriteTimeout,
// which is deliberately zero: SSE turn streams are long-lived by design
// and bounded instead by serve.turn_timeout inside the turn engine.
func (s *Server) ListenAndServe() error {
	if err := s.Cfg.Normalize(); err != nil {
		return err
	}

	host, _, err := net.SplitHostPort(s.Cfg.Listen)
	if err != nil {
		host = s.Cfg.Listen
	}

	if !isLoopbackHost(host) {
		log.Printf("WARNING: listening beyond loopback on %s", s.Cfg.Listen)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", s.Cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	s.Cfg.Listen = ln.Addr().String()
	if s.ListenReady != nil {
		close(s.ListenReady)
	}

	srv := s.newHTTPServer(NewServer(s))

	// V12 (SURFACE-SPEC): SIGTERM/SIGINT resolves every pending
	// approval denied:shutdown, cancels running turns (append-only
	// integrity: a cancelled turn commits no partial assistant event),
	// and drains within 60 s.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sigs)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	select {
	case err := <-serveErr:
		return err
	case <-sigs:
	case <-s.ShutdownSig:
	}
	if s.OnShutdown != nil {
		s.OnShutdown()
	}
	if s.Hub != nil {
		s.Hub.Shutdown()
	}
	s.Drain()
	// Issue #355: Shutdown never closes hijacked WebSockets and cannot end
	// SSE streams on its own — close them first so it returns promptly
	// instead of burning the whole drain deadline and exiting non-zero.
	if n := s.closeLiveConns(); n > 0 {
		log.Printf("shutdown: closed %d live websocket(s)", n)
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := srv.Shutdown(drainCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}
