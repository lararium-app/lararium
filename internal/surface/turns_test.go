package surface

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lararium-app/lararium/internal/loop"
	"github.com/lararium-app/lararium/internal/penatus"
	"github.com/lararium-app/lararium/internal/router"
)

// stubProvider records requests and replies from a script.
type stubProvider struct {
	name    string
	caps    router.Caps
	replies func(n int, msgs []router.Message) (*router.Completion, error)
	n       int32
	mu      sync.Mutex
	got     []([]router.Message)
}

func (s *stubProvider) Name() string { return s.name }
func (s *stubProvider) Capabilities(ctx context.Context) (router.Caps, error) {
	return s.caps, nil
}

func (s *stubProvider) Complete(ctx context.Context, msgs []router.Message, opts router.Options) (*router.Completion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	s.got = append(s.got, msgs)
	return s.replies(int(s.n), msgs)
}

func (s *stubProvider) CompleteStream(ctx context.Context, msgs []router.Message, opts router.Options, onDelta func(string) error) (*router.Completion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	s.got = append(s.got, msgs)
	comp, err := s.replies(int(s.n), msgs)
	if err != nil {
		return nil, err
	}
	if comp.Text != "" {
		_ = onDelta(comp.Text)
	}
	return comp, nil
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func raw(t *testing.T, s string) json.RawMessage {
	t.Helper()
	return mustJSON(t, s)
}

func setupHub(t *testing.T, sp *stubProvider) *Hub {
	t.Helper()
	dir := t.TempDir()

	// Create main session
	_, err := penatus.CreateSession(dir, "main", "main")
	if err != nil {
		t.Fatal(err)
	}

	// Open log for main
	mainDir := dir + "/sessions/main"
	log, err := penatus.OpenLog(mainDir)
	if err != nil {
		t.Fatal(err)
	}

	// Write a system prompt
	_ = log.Append(penatus.Event{T: "msg", TS: time.Now().UTC().Format(time.RFC3339), Fields: map[string]json.RawMessage{
		"role": raw(t, "assistant"), "text": raw(t, "system prompt"), "model": raw(t, "test"),
		"usage": mustJSON(t, map[string]int{"in": 10, "out": 5}),
	}})

	rt := router.NewRouter(router.Profile{Chain: []router.Target{{Provider: sp}}})
	rt.SetProfile("compact", router.Profile{Chain: []router.Target{{Provider: sp}}})

	tools := []loop.Tool{
		{
			Spec: router.ToolSpec{
				Name:             "echo",
				Description:      "Echo tool",
				ParamsJSONSchema: `{"type":"object","properties":{"v":{"type":"string"}}}`,
			},
			Trusted: false, // untrusted to trigger approval
			Run: func(ctx context.Context, args string) (string, error) {
				return "ECHO:" + args, nil
			},
		},
	}

	cfg := ServeConfig{
		ApprovalTimeout: 5 * time.Second,
		TurnTimeout:     10 * time.Second,
	}

	ap := NewApprovalHub(cfg.ApprovalTimeout)
	return NewHub(cfg, dir, 1000, 80, tools, rt, ap)
}

func parseSSEFrames(body string) []map[string]any {
	var frames []map[string]any
	lines := strings.Split(body, "\n")
	var eventType string
	var data strings.Builder
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case strings.HasPrefix(line, "event: "):
			eventType = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data.WriteString(strings.TrimPrefix(line, "data: "))
			data.WriteString("\n")
		case line == "" && eventType != "":
			var m map[string]any
			_ = json.Unmarshal([]byte(data.String()), &m)
			frames = append(frames, map[string]any{
				"event": eventType,
				"data":  m,
			})
			eventType = ""
			data.Reset()
		case strings.HasPrefix(line, ": ping"):
			frames = append(frames, map[string]any{
				"event": "ping",
				"data":  nil,
			})
		}
	}
	return frames
}

func TestHub_GateConcurrentRequests(t *testing.T) {
	// This test uses a slow provider to ensure concurrent requests hit the gate.
	// The provider hooks must never block forever: releases is CLOSED by the
	// test (broadcast), and started publishes without blocking, so a stub call
	// that outlives the release point returns an error instead of deadlocking
	// the suite on slower schedulers (seen on the ARM runner).
	started := make(chan struct{}, 4)
	releases := make(chan struct{})
	// The loser's 409 is the only observable proof that it reached the gate
	// while the holder was parked. Under full-suite CPU pressure a starved
	// goroutine can reach the gate AFTER the holder has already been
	// released (both 200s — the historical load-dependent flake, same class
	// as the ARM note above), so release on the conflict signal, not on a
	// fixed point after the holder started.
	conflicted := make(chan struct{}, 2)

	sp := &stubProvider{
		name: "slow",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			<-releases
			return &router.Completion{Text: "done", Model: "slow"}, nil
		},
	}

	hub := setupHub(t, sp)

	wg := sync.WaitGroup{}
	wg.Add(2)

	var codes [2]int
	var bodies [2]string

	for i := range 2 {
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			hub.HandleMessage(w, req, "main")
			codes[idx] = w.Code
			bodies[idx] = w.Body.String()
			if w.Code == http.StatusConflict {
				select {
				case conflicted <- struct{}{}:
				default:
				}
			}
		}(i)
	}

	// Wait for the first request to start (acquire gate and call provider)
	// and for the loser to record its 409, THEN release — close()
	// broadcasts so every stub call returns. The timeout only bounds the
	// safety net; the counts below still fail loudly on any misorder.
	<-started
	select {
	case <-conflicted:
	case <-time.After(10 * time.Second):
	}
	close(releases)

	wg.Wait()

	// Exactly one 200, one 409
	successCount := 0
	conflictCount := 0
	for _, c := range codes {
		switch c {
		case 200:
			successCount++
		case 409:
			conflictCount++
		}
	}

	if successCount != 1 {
		t.Fatalf("expected 1 success, got %d (codes: %v)", successCount, codes)
	}
	if conflictCount != 1 {
		t.Fatalf("expected 1 conflict, got %d (codes: %v)", conflictCount, codes)
	}

	// Verify the 409 response
	for i, c := range codes {
		if c == 409 {
			var errResp map[string]string
			_ = json.Unmarshal([]byte(bodies[i]), &errResp)
			if errResp["error"] != "turn in flight" {
				t.Errorf("409 error = %q, want 'turn in flight'", errResp["error"])
			}
		}
	}
}

func TestHub_SSEOrderWithApproval(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			if n == 1 {
				// First call: return text chunks + tool call
				// The onDelta will be called for each chunk
				return &router.Completion{
					Text:      "hello there",
					ToolCalls: []router.ToolCall{{ID: "call_1", Name: "echo", ArgsJSON: `{"v":"hi there"}`}},
					Model:     "stub",
				}, nil
			}
			// Second call: return final text
			return &router.Completion{Text: "final", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	hub.HandleMessage(w, req, "main")

	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	frames := parseSSEFrames(w.Body.String())

	// Check event order - actual order from frozen loop package:
	// turn_start (#345 A1), then delta (from first completion text),
	// approval_request, tool_start, tool_done, delta (from second
	// completion), turn_done
	expectedEvents := []string{"turn_start", "delta", "approval_request", "tool_start", "tool_done", "delta", "turn_done"}
	var seenEvents []string
	for _, f := range frames {
		ev, _ := f["event"].(string)
		if ev != "ping" {
			seenEvents = append(seenEvents, ev)
		}
	}

	if len(seenEvents) != len(expectedEvents) {
		t.Fatalf("events = %v, want %v", seenEvents, expectedEvents)
	}
	for i, e := range expectedEvents {
		if seenEvents[i] != e {
			t.Fatalf("event[%d] = %s, want %s", i, seenEvents[i], e)
		}
	}

	// Verify exactly one terminal event
	terminalCount := 0
	for _, f := range frames {
		if f["event"] == "turn_done" || f["event"] == "error" {
			terminalCount++
		}
	}
	if terminalCount != 1 {
		t.Fatalf("terminal events = %d, want 1", terminalCount)
	}
}

func TestHub_DisconnectDeniesPending(t *testing.T) {
	cancelCall := make(chan struct{}, 1)

	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			// Return tool call immediately
			select {
			case <-cancelCall:
				return nil, context.Canceled
			default:
			}
			return &router.Completion{
				ToolCalls: []router.ToolCall{{ID: "call_1", Name: "echo", ArgsJSON: `{"v":"hi"}`}},
				Model:     "stub",
			}, nil
		},
	}

	hub := setupHub(t, sp)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		hub.HandleMessage(w, req, "main")
		close(done)
	}()

	// Wait a bit for the turn to start and create an approval
	time.Sleep(50 * time.Millisecond)

	// Cancel context (simulate client disconnect)
	cancel()

	// Signal stub to respect cancellation
	close(cancelCall)

	// Wait for handler to finish
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not finish after cancel")
	}

	// Pending count should be 0
	if hub.ap.PendingCount("main") != 0 {
		t.Fatalf("pending count after disconnect = %d, want 0", hub.ap.PendingCount("main"))
	}

	// Verify gate is released by checking InFlight is false
	if hub.InFlight("main") {
		t.Fatal("InFlight should be false after disconnect")
	}
}

func TestHub_Heartbeat(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			// Block indefinitely - this simulates an idle model
			select {}
		},
	}

	hub := setupHub(t, sp)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")

	// Mutex-guarded sink: the heartbeat goroutine writes while the test
	// reads, so ResponseRecorder's unsynchronized buffer would race.
	var mu sync.Mutex
	var buf strings.Builder
	pinged := make(chan struct{})
	var pingOnce sync.Once
	w := &funcWriter{
		header: make(http.Header),
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			n, err := buf.Write(p)
			if strings.Contains(buf.String(), ": ping") {
				pingOnce.Do(func() { close(pinged) })
			}
			return n, err
		},
	}

	go func() {
		hub.HandleMessage(w, req, "main")
	}()

	select {
	case <-pinged:
		cancel()
	case <-time.After(8 * time.Second):
		t.Fatal("no heartbeat ping received within 8 seconds")
	}
}

// funcWriter is a minimal http.ResponseWriter for tests that need
// synchronized access to the written bytes.
type funcWriter struct {
	header  http.Header
	writeFn func([]byte) (int, error)
}

func (f *funcWriter) Header() http.Header         { return f.header }
func (f *funcWriter) Write(p []byte) (int, error) { return f.writeFn(p) }
func (f *funcWriter) WriteHeader(int)             {}
func (f *funcWriter) Flush()                      {}

func TestHub_Cancel(t *testing.T) {
	cancelCall := make(chan struct{}, 1)

	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			// First call: block until cancelled
			select {
			case <-cancelCall:
				return nil, context.Canceled
			case <-time.After(100 * time.Millisecond):
				return &router.Completion{
					ToolCalls: []router.ToolCall{{ID: "call_1", Name: "echo", ArgsJSON: `{"v":"hi"}`}},
					Model:     "stub",
				}, nil
			}
		},
	}

	hub := setupHub(t, sp)

	// First request - will be cancelled
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
	req = req.WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	// Start handler in goroutine
	done := make(chan struct{})
	go func() {
		hub.HandleMessage(w, req, "main")
		close(done)
	}()

	// Wait for turn to start (InFlight true)
	time.Sleep(50 * time.Millisecond)
	if !hub.InFlight("main") {
		t.Fatal("InFlight should be true during turn")
	}

	// Cancel the turn
	ok := hub.Cancel("main")
	if !ok {
		t.Fatal("Cancel should return true when turn in flight")
	}

	// Signal the stub to return cancellation
	close(cancelCall)

	// Cancel the request context to unblock the handler
	cancel()

	// Wait for handler to finish
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not finish after cancel")
	}

	// InFlight should be false now (gate released)
	if hub.InFlight("main") {
		t.Fatal("InFlight should be false after cancel")
	}
}

// V15 hub-side assertion (SURFACE-SPEC A5): a cancel with an approval
// pending on the turn resolves it to denied (cause "cancelled") before
// the turn's terminal event; a later decision POST answers 410.
func TestHub_CancelResolvesPendingApproval(t *testing.T) {
	gate := make(chan struct{})
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			if n == 1 {
				return &router.Completion{
					ToolCalls: []router.ToolCall{{ID: "call_1", Name: "echo", ArgsJSON: `{"v":"hi"}`}},
					Model:     "stub",
				}, nil
			}
			// Never reached: the turn is cancelled while the approval
			// waiter blocks.
			<-gate
			return nil, context.Canceled
		},
	}

	hub := setupHub(t, sp)

	done := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
		req.Header.Set("Content-Type", "application/json")
		hub.HandleMessage(httptest.NewRecorder(), req, "main")
		close(done)
	}()

	// Wait until an approval is pending (the untrusted echo tool gates).
	deadline := time.Now().Add(3 * time.Second)
	for hub.ap.PendingCount("main") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no approval became pending")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !hub.Cancel("main") {
		t.Fatal("Cancel should return true while a turn is in flight")
	}
	close(gate)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not finish after cancel")
	}

	// The pending approval must be denied with cause "cancelled" and a
	// late decision POST must answer 410 (already resolved).
	hub.ap.mu.Lock()
	var id, reason, state string
	for sid, m := range hub.ap.bySession {
		if sid != "main" {
			continue
		}
		for aid, ap := range m {
			id, reason, state = aid, ap.reason, ap.state
		}
	}
	hub.ap.mu.Unlock()
	if id == "" {
		t.Fatal("approval record missing after cancel")
	}
	if state != "denied" || reason != "cancelled" {
		t.Fatalf("approval after cancel: state=%q reason=%q, want denied/cancelled", state, reason)
	}
	if code := hub.ap.Resolve("main", id, true); code != 410 {
		t.Fatalf("late decision after cancel: code=%d, want 410", code)
	}
}

func TestHub_CancelNoInFlight(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "done", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// Cancel with no in-flight turn
	cancelled := hub.Cancel("main")
	if cancelled {
		t.Fatal("Cancel should return false when no turn in flight")
	}
}

func TestHub_HandleApproval(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "done", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// Register an approval
	id, ch := hub.ap.Register("main", "echo", `{"v":"hi"}`, func(id string) {})

	// Allow it
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id, strings.NewReader(`{"decision":"allow"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	hub.HandleApproval(w, req, "main", id)

	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	var resp map[string]bool
	_ = json.NewDecoder(w.Body).Decode(&resp)
	if !resp["ok"] {
		t.Fatal("response ok should be true")
	}

	// Decision should be received
	select {
	case decision := <-ch:
		if !decision {
			t.Fatal("decision should be true")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("decision not received")
	}

	// Double resolve should return 410
	req2 := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id, strings.NewReader(`{"decision":"allow"}`))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	hub.HandleApproval(w2, req2, "main", id)

	if w2.Code != 410 {
		t.Fatalf("second resolve status = %d, want 410", w2.Code)
	}
}

func TestHub_HandleApprovalForeignSession(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "done", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// Register an approval in session A
	id, _ := hub.ap.Register("s_AAA", "echo", `{"v":"hi"}`, func(id string) {})

	// Try to resolve from session B
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/s_BBB/approvals/"+id, strings.NewReader(`{"decision":"allow"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	hub.HandleApproval(w, req, "s_BBB", id)

	if w.Code != 404 {
		t.Fatalf("foreign session status = %d, want 404", w.Code)
	}
}

func TestHub_HandleApprovalScope(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "done", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// 1. Deny with scope -> 400
	id1, _ := hub.ap.Register("main", "mcp__tool__one", `{}`, func(id string) {})
	req1 := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id1, strings.NewReader(`{"decision":"deny","scope":"connector"}`))
	req1.Header.Set("Content-Type", "application/json")
	w1 := httptest.NewRecorder()
	hub.HandleApproval(w1, req1, "main", id1)
	if w1.Code != http.StatusBadRequest {
		t.Fatalf("deny+scope status = %d, want 400", w1.Code)
	}

	// 2. Invalid scope -> 400
	id2, _ := hub.ap.Register("main", "mcp__tool__two", `{}`, func(id string) {})
	req2 := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id2, strings.NewReader(`{"decision":"allow","scope":"something_else"}`))
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	hub.HandleApproval(w2, req2, "main", id2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("invalid scope status = %d, want 400", w2.Code)
	}

	// 3. Allow with scope connector when hook is nil -> 500, not resolved
	id3, ch3 := hub.ap.Register("main", "mcp__tool__three", `{}`, func(id string) {})
	req3 := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id3, strings.NewReader(`{"decision":"allow","scope":"connector"}`))
	req3.Header.Set("Content-Type", "application/json")
	w3 := httptest.NewRecorder()
	hub.HandleApproval(w3, req3, "main", id3)
	if w3.Code != http.StatusInternalServerError {
		t.Fatalf("no hook status = %d, want 500", w3.Code)
	}
	select {
	case <-ch3:
		t.Fatal("ch3 settled prematurely")
	default:
	}

	// 4. Allow with scope connector when hook returns error -> 500, not resolved
	hub.SetConnectorTrustHook(func(tool string) error {
		return errors.New("simulated mint failure")
	})
	w3b := httptest.NewRecorder()
	req3b := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id3, strings.NewReader(`{"decision":"allow","scope":"connector"}`))
	req3b.Header.Set("Content-Type", "application/json")
	hub.HandleApproval(w3b, req3b, "main", id3)
	if w3b.Code != http.StatusInternalServerError {
		t.Fatalf("hook error status = %d, want 500", w3b.Code)
	}
	if !strings.Contains(w3b.Body.String(), "simulated mint failure") {
		t.Fatalf("response body = %s, want simulated mint failure error", w3b.Body.String())
	}
	select {
	case <-ch3:
		t.Fatal("ch3 settled despite hook error")
	default:
	}

	// 5. Allow with scope connector when hook succeeds -> 200, resolved
	var mintedTool string
	hub.SetConnectorTrustHook(func(tool string) error {
		mintedTool = tool
		return nil
	})
	w3c := httptest.NewRecorder()
	req3c := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/approvals/"+id3, strings.NewReader(`{"decision":"allow","scope":"connector"}`))
	req3c.Header.Set("Content-Type", "application/json")
	hub.HandleApproval(w3c, req3c, "main", id3)
	if w3c.Code != http.StatusOK {
		t.Fatalf("hook success status = %d, want 200", w3c.Code)
	}
	if mintedTool != "mcp__tool__three" {
		t.Fatalf("mintedTool = %q, want mcp__tool__three", mintedTool)
	}
	select {
	case dec := <-ch3:
		if !dec {
			t.Fatal("expected allow")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("timeout waiting for settlement")
	}
}

func TestHeadlessTurnSharesGate(t *testing.T) {
	startedCh := make(chan struct{})
	unblockCh := make(chan struct{})

	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			// Signal turn has entered engine
			select {
			case startedCh <- struct{}{}:
			default:
			}
			<-unblockCh
			return &router.Completion{Text: "web turn reply", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// Create session s1
	if _, err := penatus.CreateSession(hub.hearthHome, "s1", "side"); err != nil {
		t.Fatal(err)
	}
	log1, err := penatus.OpenLog(hub.SessionDir("s1"))
	if err != nil {
		t.Fatal(err)
	}
	_ = log1.Append(penatus.Event{T: "msg", TS: time.Now().UTC().Format(time.RFC3339), Fields: map[string]json.RawMessage{
		"role": raw(t, "assistant"), "text": raw(t, "system prompt"), "model": raw(t, "test"),
		"usage": mustJSON(t, map[string]int{"in": 10, "out": 5}),
	}})

	// Start web turn on s1
	webDone := make(chan struct{})
	go func() {
		defer close(webDone)
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/s1/messages", strings.NewReader(`{"text":"hello web"}`))
		req.Header.Set("Content-Type", "application/json")
		hub.HandleMessage(w, req, "s1")
	}()

	// Wait until s1 is running
	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("web turn did not start in time")
	}

	// s1 is in flight: RunHeadlessTurn on s1 must return ErrTurnInFlight
	err = hub.RunHeadlessTurn(context.Background(), "s1", "headless text", "telegram", 0, nil)
	if !errors.Is(err, ErrTurnInFlight) {
		t.Fatalf("RunHeadlessTurn on running session: got %v, want ErrTurnInFlight", err)
	}

	// Release web turn
	close(unblockCh)
	<-webDone

	// Setup fake replies for headless turn
	sp.replies = func(n int, msgs []router.Message) (*router.Completion, error) {
		return &router.Completion{Text: "headless reply", Model: "stub"}, nil
	}

	// Create session s2
	if _, err := penatus.CreateSession(hub.hearthHome, "s2", "side"); err != nil {
		t.Fatal(err)
	}
	log2, err := penatus.OpenLog(hub.SessionDir("s2"))
	if err != nil {
		t.Fatal(err)
	}
	_ = log2.Append(penatus.Event{T: "msg", TS: time.Now().UTC().Format(time.RFC3339), Fields: map[string]json.RawMessage{
		"role": raw(t, "assistant"), "text": raw(t, "system prompt"), "model": raw(t, "test"),
		"usage": mustJSON(t, map[string]int{"in": 10, "out": 5}),
	}})

	// Headless turn on s2 succeeds
	var deltas []string
	err = hub.RunHeadlessTurn(context.Background(), "s2", "hello from headless", "telegram", 42, func(d string) {
		deltas = append(deltas, d)
	})
	if err != nil {
		t.Fatalf("RunHeadlessTurn on s2 failed: %v", err)
	}

	// Check penatus log for s2
	log2Reloaded, err := penatus.OpenLog(hub.SessionDir("s2"))
	if err != nil {
		t.Fatal(err)
	}
	var userFound, assistantFound bool
	for _, ev := range log2Reloaded.Live() {
		if ev.T != "msg" {
			continue
		}
		var f struct {
			Role     string `json:"role"`
			Text     string `json:"text"`
			UpdateID *int64 `json:"update_id"`
			Src      struct {
				Channel string `json:"channel"`
			} `json:"src"`
		}
		b, _ := ev.MarshalJSON()
		_ = json.Unmarshal(b, &f)
		if f.Role == "user" && f.Text == "hello from headless" {
			userFound = true
			// A3 + PENATUS-SPEC §2: nuntius turns tag BOTH msg
			// events with update_id and carry src.channel telegram.
			if f.UpdateID == nil || *f.UpdateID != 42 {
				t.Fatalf("user event update_id = %v, want 42", f.UpdateID)
			}
			if f.Src.Channel != "telegram" {
				t.Fatalf("user event src.channel = %q, want telegram", f.Src.Channel)
			}
		}
		if f.Role == "assistant" && f.Text == "headless reply" {
			assistantFound = true
			// A3 freezes update_id on BOTH events. src stays on the
			// user event only — loop's provenance convention for
			// every channel ("where did this instruction come from").
			if f.UpdateID == nil || *f.UpdateID != 42 {
				t.Fatalf("assistant event update_id = %v, want 42", f.UpdateID)
			}
		}
	}
	if !userFound {
		t.Fatal("user event not found in s2 log")
	}
	if !assistantFound {
		t.Fatal("assistant event not found in s2 log")
	}
}

func TestHeadlessTurnNoWriter(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "no writer reply", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// Run headless turn without ResponseWriter — must not panic and must return nil error
	err := hub.RunHeadlessTurn(context.Background(), "main", "test no writer", "telegram", 0, nil)
	if err != nil {
		t.Fatalf("RunHeadlessTurn returned unexpected error: %v", err)
	}

	// Verify quiet turnStream terminal bookkeeping and terminalOnce
	disconnectedFired := false
	ts := newQuietTurnStream(func() { disconnectedFired = true })
	if ts.started {
		t.Fatal("new quiet stream should not have started=true")
	}
	ts.terminal("turn_done", `{"seq":1}`)
	if !ts.started {
		t.Fatal("terminal should have marked started=true")
	}
	// Calling terminal again should not panic and terminalOnce ensures exactly-once execution
	ts.terminal("error", `{"error":"second"}`)

	ts.disconnected()
	if !disconnectedFired {
		t.Fatal("disconnected should invoke denyAll callback")
	}
	// Calling disconnected again should not fire denyAll again
	disconnectedFired = false
	ts.disconnected()
	if disconnectedFired {
		t.Fatal("second disconnected call should be no-op")
	}
	// end should not block or panic
	ts.end()
}

func TestTurn_ProviderFailureExplicitError(t *testing.T) {
	sp := &stubProvider{
		name: "failer",
		caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return nil, errors.New("connection refused")
		},
	}

	hub := setupHub(t, sp)

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello failed"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	hub.HandleMessage(w, req, "main")

	// 1. Assert turn settled terminal (no longer in flight)
	if hub.InFlight("main") {
		t.Fatal("turn should have settled terminal, but InFlight is true")
	}

	// 2. Parse SSE frames and assert terminal event is error
	frames := parseSSEFrames(w.Body.String())
	if len(frames) == 0 {
		t.Fatal("expected SSE frames, got none")
	}
	lastFrame := frames[len(frames)-1]
	if lastFrame["event"] != "error" {
		t.Fatalf("terminal SSE event = %v, want 'error'", lastFrame["event"])
	}
	data, ok := lastFrame["data"].(map[string]any)
	if !ok || data["error"] == nil || data["error"] == "" {
		t.Fatalf("terminal error frame missing non-empty error field: %v", lastFrame)
	}

	// 3. Inspect persisted penatus log
	log, err := penatus.OpenLog(hub.SessionDir("main"))
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	var lastAssistant struct {
		Role  string  `json:"role"`
		Text  string  `json:"text"`
		Error *string `json:"error"`
	}
	var assistantCount int
	for _, ev := range log.Live() {
		if ev.T != "msg" {
			continue
		}
		var f struct {
			Role  string  `json:"role"`
			Text  string  `json:"text"`
			Error *string `json:"error"`
		}
		b, err := ev.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON: %v", err)
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if f.Role == "assistant" {
			assistantCount++
			lastAssistant = f
		}
	}
	if assistantCount < 2 {
		t.Fatalf("expected at least 2 assistant events (system prompt + turn), got %d", assistantCount)
	}
	if lastAssistant.Text != "" {
		t.Fatalf("failed turn assistant text = %q, want empty", lastAssistant.Text)
	}
	if lastAssistant.Error == nil || *lastAssistant.Error == "" {
		t.Fatal("failed turn assistant error field is missing or empty")
	}
	if !strings.Contains(*lastAssistant.Error, "all chain targets failed") || !strings.Contains(*lastAssistant.Error, "connection refused") {
		t.Fatalf("unexpected assistant error text: %q", *lastAssistant.Error)
	}
}

func TestTurn_SuccessfulTurnNoErrorMessage(t *testing.T) {
	sp := &stubProvider{
		name: "success",
		caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "all good reply", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello ok"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	hub.HandleMessage(w, req, "main")

	if hub.InFlight("main") {
		t.Fatal("turn should have settled terminal, but InFlight is true")
	}

	frames := parseSSEFrames(w.Body.String())
	if len(frames) == 0 {
		t.Fatal("expected SSE frames, got none")
	}
	lastFrame := frames[len(frames)-1]
	if lastFrame["event"] != "turn_done" {
		t.Fatalf("terminal SSE event = %v, want 'turn_done'", lastFrame["event"])
	}

	log, err := penatus.OpenLog(hub.SessionDir("main"))
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	var assistantFound bool
	for _, ev := range log.Live() {
		if ev.T != "msg" {
			continue
		}
		var f struct {
			Role  string  `json:"role"`
			Text  string  `json:"text"`
			Error *string `json:"error"`
		}
		b, err := ev.MarshalJSON()
		if err != nil {
			t.Fatalf("MarshalJSON: %v", err)
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		if f.Role == "assistant" && f.Text == "all good reply" {
			assistantFound = true
			if f.Error != nil {
				t.Fatalf("successful assistant event must not have error field, got: %q", *f.Error)
			}
			// Also inspect raw unmarshalled map to guarantee key 'error' is absent
			var rawMap map[string]any
			if err := json.Unmarshal(b, &rawMap); err != nil {
				t.Fatalf("Unmarshal rawMap: %v", err)
			}
			if _, hasErr := rawMap["error"]; hasErr {
				t.Fatalf("successful assistant event JSON contains 'error' key: %v", rawMap["error"])
			}
		}
	}
	if !assistantFound {
		t.Fatal("assistant event not found in session log after successful turn")
	}
}

// failingResponseWriter is a minimal http.ResponseWriter and http.Flusher
// whose Write always fails, used for testing dead listeners.
type failingResponseWriter struct {
	header http.Header
}

var (
	_ http.ResponseWriter = (*failingResponseWriter)(nil)
	_ http.Flusher        = (*failingResponseWriter)(nil)
)

func (f *failingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated write error: dead listener")
}

func (f *failingResponseWriter) WriteHeader(int) {}

func (f *failingResponseWriter) Flush() {}

func (f *failingResponseWriter) WriteNow() bool { return false }

func TestHub_Commit(t *testing.T) {
	oldHeartbeat := turnHeartbeat
	turnHeartbeat = 50 * time.Millisecond
	t.Cleanup(func() { turnHeartbeat = oldHeartbeat })

	pinged := make(chan struct{})
	var pingOnce sync.Once

	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			select {
			case <-pinged:
			case <-time.After(8 * time.Second):
				t.Fatal("no heartbeat ping received within 8 seconds")
			}
			return &router.Completion{Text: "commit test reply", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
	req.Header.Set("Content-Type", "application/json")

	var mu sync.Mutex
	var buf strings.Builder
	w := &funcWriter{
		header: make(http.Header),
		writeFn: func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			n, err := buf.Write(p)
			if strings.Contains(buf.String(), ": ping") {
				pingOnce.Do(func() { close(pinged) })
			}
			return n, err
		},
	}

	done := make(chan struct{})
	go func() {
		hub.HandleMessage(w, req, "main")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("turn did not complete within 8 seconds")
	}

	mu.Lock()
	body := buf.String()
	mu.Unlock()

	if !strings.HasPrefix(body, ": open\n\n") {
		t.Fatalf("expected response body to begin with ': open\\n\\n', got: %q", body)
	}

	if !strings.Contains(body, ": ping\n\n") {
		t.Fatalf("expected response body to contain ': ping\\n\\n', got: %q", body)
	}

	frames := parseSSEFrames(body)
	var events []string
	for _, f := range frames {
		ev, _ := f["event"].(string)
		if ev != "ping" {
			events = append(events, ev)
		}
	}
	// turn_start leads every turn stream since #345 (turn-scoped cancel).
	expected := []string{"turn_start", "delta", "turn_done"}
	if len(events) != len(expected) {
		t.Fatalf("events = %v, want %v", events, expected)
	}
	for i, e := range expected {
		if events[i] != e {
			t.Fatalf("events[%d] = %q, want %q", i, events[i], e)
		}
	}
}

func TestHub_DeadListener(t *testing.T) {
	oldHeartbeat := turnHeartbeat
	turnHeartbeat = 50 * time.Millisecond
	t.Cleanup(func() { turnHeartbeat = oldHeartbeat })

	var counter atomic.Int64
	called := make(chan struct{}, 1)

	fw := &failingResponseWriter{}
	ts := newTurnStream(fw, fw, func() {
		counter.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
	})
	defer ts.end()

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("counter did not reach 1 within 2 seconds")
	}

	deadline := time.Now().Add(2 * time.Second)
	for counter.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatal("counter did not reach 1 within 2 seconds")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := counter.Load(); got != 1 {
		t.Fatalf("counter = %d, want 1", got)
	}
}

func TestHub_DeadListenerOnPing(t *testing.T) {
	oldHeartbeat := turnHeartbeat
	turnHeartbeat = 50 * time.Millisecond
	t.Cleanup(func() { turnHeartbeat = oldHeartbeat })

	var counter atomic.Int64
	called := make(chan struct{}, 1)

	var writes atomic.Int32
	pw := &funcWriter{
		header: make(http.Header),
		writeFn: func(p []byte) (int, error) {
			if writes.Add(1) > 1 {
				return 0, errors.New("heartbeat ping write failed")
			}
			return len(p), nil
		},
	}
	ts := newTurnStream(pw, pw, func() {
		counter.Add(1)
		select {
		case called <- struct{}{}:
		default:
		}
	})
	defer ts.end()

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("denyAll was not called within 2 seconds on ping write failure")
	}

	if got := counter.Load(); got != 1 {
		t.Fatalf("counter = %d, want 1", got)
	}
}

func TestHub_SetupFailureTerminal(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "should not run", Model: "stub"}, nil
		},
	}

	hub := setupHub(t, sp)

	// Make the session directory a regular file so MkdirAll fails in executeTurn.
	sessDir := hub.SessionDir("fail_setup")
	if err := os.WriteFile(sessDir, []byte("regular file collision"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/fail_setup/messages", strings.NewReader(`{"text":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	hub.HandleMessage(w, req, "fail_setup")

	// Must be an SSE stream ending with event: error, not a plain 500 body.
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if w.Code == http.StatusInternalServerError {
		t.Fatalf("status = 500, want 200 SSE stream (body: %s)", w.Body.String())
	}

	body := w.Body.String()
	if !strings.HasPrefix(body, ": open\n\n") {
		t.Fatalf("expected stream body to begin with ': open\\n\\n', got: %q", body)
	}

	frames := parseSSEFrames(body)
	if len(frames) == 0 {
		t.Fatalf("expected SSE frames, got none (body: %s)", body)
	}
	lastFrame := frames[len(frames)-1]
	if lastFrame["event"] != "error" {
		t.Fatalf("terminal event = %v, want 'error'", lastFrame["event"])
	}
	data, ok := lastFrame["data"].(map[string]any)
	if !ok || data["error"] != "turn failed" {
		t.Fatalf("error data = %v, want 'turn failed'", lastFrame["data"])
	}

	if hub.InFlight("fail_setup") {
		t.Fatal("session should not be in flight after setup failure")
	}
}

func TestHub_HandleMessage_EmptyTextValidation(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		wantTurn   bool
	}{
		{
			name:       "missing text key",
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantTurn:   false,
		},
		{
			name:       "text empty string",
			body:       `{"text":""}`,
			wantStatus: http.StatusBadRequest,
			wantTurn:   false,
		},
		{
			name:       "text whitespace only",
			body:       `{"text":"   \t\n"}`,
			wantStatus: http.StatusBadRequest,
			wantTurn:   false,
		},
		{
			name:       "valid text",
			body:       `{"text":"hello"}`,
			wantStatus: http.StatusOK,
			wantTurn:   true,
		},
		{
			name:       "valid text with extra keys",
			body:       `{"text":"hello with extra","client_id":"123"}`,
			wantStatus: http.StatusOK,
			wantTurn:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var turnCalls atomic.Int32
			sp := &stubProvider{
				name: "stub",
				caps: router.Caps{SupportsTools: false, ContextLength: 100000, Source: "stub"},
				replies: func(n int, msgs []router.Message) (*router.Completion, error) {
					turnCalls.Add(1)
					return &router.Completion{Text: "all good reply", Model: "stub"}, nil
				},
			}

			hub := setupHub(t, sp)

			req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			hub.HandleMessage(w, req, "main")

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", w.Code, tc.wantStatus, w.Body.String())
			}

			if !tc.wantTurn {
				if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
					t.Errorf("Content-Type = %q, want application/json", ct)
				}
				var errResp map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
					t.Fatalf("unmarshal error response: %v", err)
				}
				if errResp["error"] == "" {
					t.Errorf("expected non-empty error field in response body: %s", w.Body.String())
				}

				if calls := turnCalls.Load(); calls != 0 {
					t.Fatalf("turn ran %d times, want 0", calls)
				}

				log, err := penatus.OpenLog(hub.SessionDir("main"))
				if err != nil {
					t.Fatalf("OpenLog: %v", err)
				}
				events := log.Live()
				if len(events) != 1 {
					t.Fatalf("session log events count = %d, want 1", len(events))
				}
				for _, ev := range events {
					if ev.T != "msg" {
						continue
					}
					var f struct {
						Role string `json:"role"`
					}
					b, err := ev.MarshalJSON()
					if err != nil {
						t.Fatalf("MarshalJSON: %v", err)
					}
					if err := json.Unmarshal(b, &f); err != nil {
						t.Fatalf("Unmarshal: %v", err)
					}
					if f.Role == "user" {
						t.Fatalf("unexpected user message event found in session log: %s", string(b))
					}
				}
			} else {
				if calls := turnCalls.Load(); calls != 1 {
					t.Fatalf("turn ran %d times, want 1", calls)
				}

				frames := parseSSEFrames(w.Body.String())
				if len(frames) == 0 {
					t.Fatal("expected SSE frames, got none")
				}
				lastFrame := frames[len(frames)-1]
				if lastFrame["event"] != "turn_done" {
					t.Fatalf("terminal SSE event = %v, want 'turn_done'", lastFrame["event"])
				}

				log, err := penatus.OpenLog(hub.SessionDir("main"))
				if err != nil {
					t.Fatalf("OpenLog: %v", err)
				}
				var userFound bool
				for _, ev := range log.Live() {
					if ev.T != "msg" {
						continue
					}
					var f struct {
						Role string `json:"role"`
					}
					b, err := ev.MarshalJSON()
					if err != nil {
						t.Fatalf("MarshalJSON: %v", err)
					}
					if err := json.Unmarshal(b, &f); err != nil {
						t.Fatalf("Unmarshal: %v", err)
					}
					if f.Role == "user" {
						userFound = true
					}
				}
				if !userFound {
					t.Fatal("user message event not found in session log after successful turn")
				}
			}

			if hub.InFlight("main") {
				t.Fatal("session should not be in flight after HandleMessage finishes")
			}
		})
	}
}

// ---- #345: turn-scoped cancel + honest cancellation ------------------------

// TestTurnStartCarriesTurnID: every turn stream now leads with a
// turn_start event bearing the opaque id that scopes cancellation to
// this exact turn (SURFACE-SPEC §5, #345).
func TestTurnStartCarriesTurnID(t *testing.T) {
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			return &router.Completion{Text: "pong", Model: "stub"}, nil
		},
	}
	hub := setupHub(t, sp)

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	hub.HandleMessage(w, req, "main")

	var turnID string
	for _, f := range parseSSEFrames(w.Body.String()) {
		ev, _ := f["event"].(string)
		if ev == "ping" {
			continue
		}
		if ev != "turn_start" {
			t.Fatalf("first turn event = %q, want turn_start", ev)
		}
		data, _ := f["data"].(map[string]any)
		turnID, _ = data["turn_id"].(string)
		break
	}
	if !strings.HasPrefix(turnID, "t_") {
		t.Fatalf("turn_start carried no opaque turn id: %q", turnID)
	}
}

// TestCancelTurnScopeRejectsStaleID: CancelTurn with a stale id (the id
// of a previous turn, or a forged one) is refused — the newly-acquired
// turn must survive, which is what stops the #345/#348 cascade where a
// late cancel killed the turn that replaced the user's resend.
func TestCancelTurnScopeRejectsStaleID(t *testing.T) {
	block := make(chan struct{})
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			<-block
			return nil, context.Canceled
		},
	}
	hub := setupHub(t, sp)

	done := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
		req.Header.Set("Content-Type", "application/json")
		hub.HandleMessage(httptest.NewRecorder(), req, "main")
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !hub.InFlight("main") {
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	hub.mu.Lock()
	id := hub.running["main"].id
	hub.mu.Unlock()
	if id == "" {
		t.Fatal("running turn carries no id")
	}

	if hub.CancelTurn("main", "t_stale0000", CancelOrigin{}) {
		t.Fatal("cancel with stale turn id must return false")
	}
	if !hub.InFlight("main") {
		t.Fatal("stale cancel must leave the running turn untouched")
	}
	if !hub.CancelTurn("main", id, CancelOrigin{}) {
		t.Fatal("cancel with matching turn id must succeed")
	}

	close(block)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish after cancel")
	}
}

// TestCancelledTurnCommitsNoProviderFailure (#345 A1): a provider call
// killed by cancellation surfaces as a url.Error around context.Canceled
// — exactly the shape the live failure showed. The router reports the
// cancellation itself, so executeTurn must commit NO "provider failed"
// assistant event. Laundering it as an outage is what made the client
// resend and re-mint custody cards (#348).
func TestCancelledTurnCommitsNoProviderFailure(t *testing.T) {
	block := make(chan struct{})
	sp := &stubProvider{
		name: "stub",
		caps: router.Caps{SupportsTools: true, ContextLength: 100000, Source: "stub"},
		replies: func(n int, msgs []router.Message) (*router.Completion, error) {
			<-block
			return nil, &url.Error{
				Op:  "Post",
				URL: "https://example.invalid/v1/chat/completions",
				Err: context.Canceled,
			}
		},
	}
	hub := setupHub(t, sp)

	done := make(chan struct{})
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"hello"}`))
		req.Header.Set("Content-Type", "application/json")
		hub.HandleMessage(httptest.NewRecorder(), req, "main")
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !hub.InFlight("main") {
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !hub.Cancel("main") {
		t.Fatal("session-scoped cancel should hit the running turn")
	}
	close(block)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not finish after cancel")
	}

	data, err := os.ReadFile(hub.hearthHome + "/sessions/main/events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "provider failed") {
		t.Fatalf("cancelled turn committed a provider-failure event:\n%s", data)
	}
	// setupHub seeds exactly one assistant event (the system prompt);
	// a cancelled turn commits nothing else (A5).
	if got := strings.Count(string(data), `"role":"assistant"`); got != 1 {
		t.Fatalf("assistant events = %d, want 1 (the seeded prompt):\n%s", got, data)
	}
}
