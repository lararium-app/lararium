package surface

import (
	"encoding/binary"
	"io"
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"
)

// startStoppableServer boots a real ListenAndServe on an ephemeral port and
// returns the server, its bearer token, and the channel carrying
// ListenAndServe's return value.
func startStoppableServer(t *testing.T) (*Server, string, chan error) {
	t.Helper()
	store, err := OpenTokenStore(t.TempDir() + "/tokens.json")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := store.Create("test")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Cfg: ServeConfig{
			Listen:          "127.0.0.1:0",
			ApprovalTimeout: 5 * time.Second,
			TurnTimeout:     10 * time.Second,
		},
		Store:       store,
		Sessions:    &fakeSessionSource{},
		Hub:         &fakeHub{},
		ShutdownSig: make(chan os.Signal, 1),
		ListenReady: make(chan struct{}),
	}
	srv.SetApprovalHub(NewApprovalHub(5 * time.Second))

	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case <-srv.ListenReady:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not bind within timeout")
	}
	return srv, tok, done
}

// TestStop_ClosesLiveWebSocketAndSSE pins issue #355: a daemon stop with a
// live authenticated WebSocket AND an open SSE stream must return cleanly
// and promptly (not after the 60s drain deadline with a non-nil error), the
// socket must receive a 1001 going-away close, and the SSE body must end.
func TestStop_ClosesLiveWebSocketAndSSE(t *testing.T) {
	srv, tok, done := startStoppableServer(t)
	base := "http://" + srv.Cfg.Listen

	ws := dialAuthenticatedWS(t, base, tok)

	req, err := http.NewRequest(http.MethodGet, base+"/v1/custos/cards/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	sseEnded := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		close(sseEnded)
	}()

	start := time.Now()
	srv.ShutdownSig <- syscall.SIGTERM

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServe returned %v, want nil on a clean stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ListenAndServe did not return within 10s with live connections open")
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("stop took %v, want prompt", elapsed)
	}

	select {
	case <-sseEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("SSE stream still open after stop")
	}

	op, payload := ws.readServerFrame(t)
	if op != wsOpClose {
		t.Fatalf("frame opcode = %d, want close (%d)", op, wsOpClose)
	}
	if len(payload) < 2 {
		t.Fatalf("close payload too short: %v", payload)
	}
	if code := binary.BigEndian.Uint16(payload[:2]); code != WSCloseGoingAway {
		t.Fatalf("close code = %d, want %d", code, WSCloseGoingAway)
	}
	if reason := string(payload[2:]); reason != WSReasonServerShutdown {
		t.Fatalf("close reason = %q, want %q", reason, WSReasonServerShutdown)
	}
}

// TestStop_RefusesLateUpgrade pins the register-vs-stop race: a socket that
// finishes upgrading after closeLiveConns ran is refused, never left open.
func TestStop_RefusesLateUpgrade(t *testing.T) {
	srv := &Server{}
	srv.closeLiveConns()
	if srv.trackLiveConn(&RPCConn{}) {
		t.Fatal("trackLiveConn accepted a socket after stop")
	}
	if n := srv.closeLiveConns(); n != 0 {
		t.Fatalf("second closeLiveConns closed %d sockets, want 0 (idempotent)", n)
	}
}
