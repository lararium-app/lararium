package surface

import "context"

// Daemon-stop handling for long-lived connections (issue #355).
//
// http.Server.Shutdown waits for in-flight requests but never closes
// hijacked connections (every RPC WebSocket) and cannot end an SSE stream
// whose handler is blocked on its own request context. Without help, one
// connected client holds Shutdown to its hard deadline and the daemon exits
// non-zero on a clean stop. The pieces below give stop a way to end both:
//
//   - stopCtx is the http.Server BaseContext, so cancelling it cancels every
//     request context and each SSE handler's <-r.Context().Done() fires;
//   - liveConns indexes every upgraded socket so stop can close each with
//     1001 going_away (clients reconnect rather than treat it as an auth
//     failure, unlike 4003).

// shutdownContext returns the server-wide context used as the http.Server
// base context. It is created lazily so a zero-value Server stays usable in
// tests.
func (s *Server) shutdownContext() context.Context {
	s.stopOnce.Do(func() {
		s.stopCtx, s.stopCancel = context.WithCancel(context.Background())
	})
	return s.stopCtx
}

// trackLiveConn registers an upgraded socket for daemon-stop closure. It
// returns false when the stop sequence already ran, in which case the caller
// must close the socket itself instead of serving it.
func (s *Server) trackLiveConn(rc *RPCConn) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveClosed {
		return false
	}
	if s.liveConns == nil {
		s.liveConns = make(map[*RPCConn]struct{})
	}
	s.liveConns[rc] = struct{}{}
	return true
}

// untrackLiveConn drops a socket from the stop index. A missing entry is a
// no-op: closeLiveConns may already have swapped the whole set out.
func (s *Server) untrackLiveConn(rc *RPCConn) {
	s.liveMu.Lock()
	delete(s.liveConns, rc)
	s.liveMu.Unlock()
}

// closeLiveConns ends every long-lived connection ahead of http.Server.Shutdown:
// it cancels the base context (SSE streams return) and closes every tracked
// WebSocket with 1001 server_shutdown. It is idempotent and returns the number
// of sockets it closed. Sockets are closed after releasing the lock because
// CloseWithCode carries a write deadline and must never run under a lock
// shared with the connection's own teardown.
func (s *Server) closeLiveConns() int {
	s.shutdownContext() // ensure stopCancel is set
	s.stopCancel()

	s.liveMu.Lock()
	s.liveClosed = true
	victims := s.liveConns
	s.liveConns = nil
	s.liveMu.Unlock()

	for rc := range victims {
		_ = rc.CloseWithCode(WSCloseGoingAway, WSReasonServerShutdown)
	}
	return len(victims)
}
