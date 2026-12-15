package main

import (
	"bytes"
	"context"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lararium-app/lararium/internal/router"
)

// blockingProvider parks inside Complete until the turn's context (or the
// test's cleanup) releases it, so a turn stays in flight while the test
// drives a stop through the wire closure.
type blockingProvider struct{ block chan struct{} }

func (p *blockingProvider) Name() string { return "blocking" }
func (p *blockingProvider) Capabilities(_ context.Context) (router.Caps, error) {
	return router.Caps{SupportsTools: true, ContextLength: 100000, Source: "blocking"}, nil
}

func (p *blockingProvider) Complete(ctx context.Context, _ []router.Message, _ router.Options) (*router.Completion, error) {
	select {
	case <-p.block:
	case <-ctx.Done():
	}
	return nil, context.Canceled
}

func TestNuntiusWireCancelJournalsTelegramVia(t *testing.T) {
	// #370 (d): the Telegram /cancel closure stops the turn with
	// via=telegram and no device attribution, so the stamped approval
	// journals AUTO-DENIED reason=cancelled via=telegram.
	provider := &blockingProvider{block: make(chan struct{})}
	hub, ap, _ := setupTestHub(t, provider)
	wire := nuntiusWire(hub, ap, "prov/default-model")

	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"journal"}`))
		req.Header.Set("Content-Type", "application/json")
		hub.HandleMessage(httptest.NewRecorder(), req, "main")
	}()
	t.Cleanup(func() { close(provider.block); <-done })
	deadline := time.Now().Add(5 * time.Second)
	for !hub.InFlight("main") {
		if time.Now().After(deadline) {
			t.Fatal("turn never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	id, decision := ap.RegisterOn("main", "echo", "args", true, func(string) {})

	var buf bytes.Buffer
	prev := stdlog.Writer()
	stdlog.SetOutput(&buf)
	ok := wire.CancelTurn("main")
	stdlog.SetOutput(prev)

	if !ok {
		t.Fatal("wire.CancelTurn must stop the running turn")
	}
	out := buf.String()
	want := "approval " + id + " (session main): AUTO-DENIED reason=cancelled via=telegram"
	if !strings.Contains(out, want) {
		t.Fatalf("journal = %q, want line %q", out, want)
	}
	if strings.Contains(out, "device_id=") || strings.Contains(out, "USER-") {
		t.Fatalf("telegram stop must journal no device fields and no USER line: %q", out)
	}
	// The A5 stamp must not release the engine's waiter.
	select {
	case got := <-decision:
		t.Fatalf("cancelled approval must not release the waiter (got %v)", got)
	default:
	}
}
