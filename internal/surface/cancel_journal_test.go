package surface

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lararium-app/lararium/internal/router"
)

// #370: a stop press must journal AUTO-DENIED reason=cancelled (never
// USER-* via=unknown), with the channel — and for a paired device the
// attribution — the stop actually arrived on.

// startBlockingTurn registers a turn on the hub that parks inside the
// provider until the returned release runs, mirroring the #345 harness.
func startBlockingTurn(t *testing.T) *Hub {
	t.Helper()
	block := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(block) }) }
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
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/messages", strings.NewReader(`{"text":"journal"}`))
		req.Header.Set("Content-Type", "application/json")
		hub.HandleMessage(httptest.NewRecorder(), req, "main")
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !hub.InFlight("main") {
		if time.Now().After(deadline) {
			release()
			t.Fatal("turn never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { release(); <-done })
	return hub
}

// journalLine returns the approval journal entry for id from captured
// stdlog output, stripped of the logger's timestamp prefix ("" if absent).
func journalLine(out, id string) string {
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, "approval "+id+" "); i >= 0 {
			return strings.TrimSpace(line[i:])
		}
	}
	return ""
}

func TestCancelJournalRESTDeviceAttribution(t *testing.T) {
	// (a) device-bound token over REST: the exact attributed AUTO line.
	srv, tokStore, ts := newTestRPCServer(t, 2*time.Second)
	door := &fakeAttrDeviceDoor{
		devices: map[string]DeviceCard{
			"phone-journal": {DeviceID: "phone-journal", DisplayName: "Journal Phone"},
		},
		errByID: map[string]error{},
	}
	srv.SetDeviceDoor(door)
	hub := startBlockingTurn(t)
	srv.Hub = hub

	id, decision := hub.ap.RegisterOn("main", "echo", "args", true, func(string) {})
	devTok, err := tokStore.CreateDeviceToken("dev-journal", "phone-journal", "Journal Phone", "android", "1.0")
	if err != nil {
		t.Fatal(err)
	}

	out := captureStdlog(t, func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions/main/cancel", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+devTok)
		req.Header.Set("User-Agent", "LarariumMobile/1.2")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("cancel status = %d, want 200", resp.StatusCode)
		}
	})
	want := fmt.Sprintf("approval %s (session main): AUTO-DENIED reason=cancelled via=device device_id=phone-journal display_name=%q", id, "Journal Phone")
	if got := journalLine(out, id); got != want {
		t.Fatalf("journal line = %q, want %q", got, want)
	}
	// (g) on the attributed path: the stamp must not release the engine's
	// waiter (A5 / V-suite; the unit-level pin is
	// TestMarkCancelledForStampsWithoutWake).
	select {
	case got := <-decision:
		t.Fatalf("cancelled approval must not release the waiter (got %v)", got)
	default:
	}
}

func TestCancelJournalRESTPlainToken(t *testing.T) {
	// (b) plain token: AUTO line via=web, no device fields.
	srv, tokStore, ts := newTestRPCServer(t, 2*time.Second)
	hub := startBlockingTurn(t)
	srv.Hub = hub

	id, _ := hub.ap.RegisterOn("main", "echo", "args", true, func(string) {})
	ownerTok, err := tokStore.Create("owner-web")
	if err != nil {
		t.Fatal(err)
	}

	out := captureStdlog(t, func() {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions/main/cancel", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+ownerTok)
		req.Header.Set("User-Agent", "TestBrowser/5.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("cancel status = %d, want 200", resp.StatusCode)
		}
	})
	want := fmt.Sprintf("approval %s (session main): AUTO-DENIED reason=cancelled via=web", id)
	if got := journalLine(out, id); got != want {
		t.Fatalf("journal line = %q, want %q", got, want)
	}
	if strings.Contains(out, "device_id=") {
		t.Fatalf("unbound token must not carry device fields: %q", out)
	}
}

func TestCancelJournalRPCAttributedFromConn(t *testing.T) {
	// (c) sessions.cancel over WS: channel and attribution derive from
	// the authenticated connection (never from params).
	srv, tokStore, ts := newTestRPCServer(t, 2*time.Second)
	door := &fakeAttrDeviceDoor{
		devices: map[string]DeviceCard{
			"phone-journal": {DeviceID: "phone-journal", DisplayName: "Journal Phone"},
		},
		errByID: map[string]error{},
	}
	srv.SetDeviceDoor(door)
	hub := startBlockingTurn(t)
	srv.Hub = hub

	id, _ := hub.ap.RegisterOn("main", "echo", "args", true, func(string) {})
	devTok, err := tokStore.CreateDeviceToken("dev-journal", "phone-journal", "Journal Phone", "android", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	client := dialAuthenticatedWSWithUA(t, ts.URL, devTok, "LarariumMobile/1.2")

	out := captureStdlog(t, func() {
		resp := client.callRPC(t, 77, "sessions.cancel", map[string]any{"id": "main"})
		if resp.Error != nil {
			t.Fatalf("sessions.cancel error = %+v", resp.Error)
		}
	})
	want := fmt.Sprintf("approval %s (session main): AUTO-DENIED reason=cancelled via=device device_id=phone-journal display_name=%q", id, "Journal Phone")
	if got := journalLine(out, id); got != want {
		t.Fatalf("journal line = %q, want %q", got, want)
	}
}

func TestCancelJournalDisconnectStaysAuto(t *testing.T) {
	// (e) #370's already-broken sibling: DisconnectFor stamps source
	// "listener_closed", which the old default-USER classifier printed
	// as a human verdict. It must journal AUTO-DENIED reason=disconnected
	// with no via at all.
	ap := NewApprovalHub(time.Hour)
	id, _ := ap.RegisterOn("s1", "echo", "args", true, func(string) {})

	out := captureStdlog(t, func() { ap.DisconnectFor("s1") })
	want := fmt.Sprintf("approval %s (session s1): AUTO-DENIED reason=disconnected", id)
	if got := journalLine(out, id); got != want {
		t.Fatalf("journal line = %q, want %q", got, want)
	}
}

func TestCancelJournalMachineStampsStayAuto(t *testing.T) {
	// Stamps that ride a human channel name without a verdict reason are
	// machine decisions too (#370's "keep the AUTO family honest"):
	// credential_revoked and flow_gone arrive with the custody source
	// "custos", which the old classifier printed as USER-* via=unknown
	// even though no human tapped anything.
	ap := NewApprovalHub(time.Hour)
	credID, _ := ap.RegisterCustosNamed("cell", "journal-cred", "journal-tool", "dest", "args", time.Hour, nil)
	out := captureStdlog(t, func() { ap.CancelByCredential("journal-cred", "") })
	if !strings.Contains(out, "AUTO-DENIED reason=credential_revoked") || strings.Contains(out, "USER-") {
		t.Fatalf("credential_revoked stamp = %q, want AUTO-DENIED", out)
	}
	if !strings.Contains(out, "approval "+credID+" ") {
		t.Fatalf("revoked card %s missing from journal: %q", credID, out)
	}

	flowID, _ := ap.RegisterCustosNamed("cell", "journal-flow", "journal-flow-tool", "dest", "args", time.Hour, nil)
	out2 := captureStdlog(t, func() { ap.CancelCard(flowID, "flow_gone", "custos") })
	if !strings.Contains(out2, "AUTO-DENIED reason=flow_gone") || strings.Contains(out2, "USER-") {
		t.Fatalf("flow_gone stamp = %q, want AUTO-DENIED", out2)
	}
}

func TestHumanResolveStillJournalsUser(t *testing.T) {
	// (f) Regression for the inversion: verdict reasons on human
	// channels keep USER-* exactly as v18 pins them — the web approval
	// endpoint, the RPC web approval endpoint's source, and the Telegram
	// callback channel included. (The USER line keeps its pre-#370
	// via=unknown fallback when the resolve carries no via.)
	ap := NewApprovalHub(time.Hour)
	id1, _ := ap.RegisterOn("s1", "echo", "args", true, func(string) {})
	out1 := captureStdlog(t, func() {
		if _, err := ap.ResolveScopeVia("s1", id1, true, "web", "", ""); err != nil {
			t.Fatalf("web resolve: %v", err)
		}
	})
	if want := fmt.Sprintf("approval %s (session s1): USER-APPROVED via=unknown", id1); journalLine(out1, id1) != want {
		t.Fatalf("journal line = %q, want %q", journalLine(out1, id1), want)
	}

	id2, _ := ap.RegisterOn("s1", "echo", "args", true, func(string) {})
	out2 := captureStdlog(t, func() {
		if code := ap.ResolveFrom("s1", id2, false, "telegram"); code != http.StatusOK {
			t.Fatalf("telegram deny code = %d", code)
		}
	})
	// ResolveFrom names the source but not a via, so the human line keeps
	// the pre-#370 via=unknown fallback: the regression here is that it
	// must stay USER-*, never fall to AUTO.
	if !strings.Contains(out2, "USER-DENIED") || strings.Contains(out2, "AUTO-") {
		t.Fatalf("telegram deny journal = %q", out2)
	}
}
