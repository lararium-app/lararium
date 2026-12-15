package surface

import (
	"bytes"
	stdlog "log"
	"strings"
	"testing"
	"time"
)

// v18 covers device attribution on the approval journal line and on the
// MCP preauth bridge hook.

func captureStdlog(t *testing.T, f func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := stdlog.Writer()
	stdlog.SetOutput(&buf)
	defer stdlog.SetOutput(prev)
	f()
	return buf.String()
}

func TestV18_LogResolutionAttribution(t *testing.T) {
	attr := CustosAttribution{DeviceID: "phone-1", DisplayName: "Pocket Phone"}

	withAttr := captureStdlog(t, func() {
		logResolution("a_1", "s1", "approved", "ok", "custos", "device", attr)
	})
	if !strings.Contains(withAttr, "USER-APPROVED via=device device_id=phone-1 display_name=\"Pocket Phone\"") {
		t.Fatalf("attributed USER line = %q", withAttr)
	}

	denyWithAttr := captureStdlog(t, func() {
		logResolution("a_1", "s1", "denied", "denied", "custos", "device", attr)
	})
	if !strings.Contains(denyWithAttr, "USER-DENIED via=device device_id=phone-1") {
		t.Fatalf("attributed USER deny line = %q", denyWithAttr)
	}

	noAttr := captureStdlog(t, func() {
		logResolution("a_1", "s1", "approved", "ok", "custos", "web", CustosAttribution{})
	})
	if strings.Contains(noAttr, "device_id=") {
		t.Fatalf("unattributed USER line must not carry device_id: %q", noAttr)
	}
	if !strings.Contains(noAttr, "USER-APPROVED via=web") {
		t.Fatalf("unattributed USER line = %q", noAttr)
	}

	emptyName := captureStdlog(t, func() {
		logResolution("a_1", "s1", "approved", "ok", "custos", "device", CustosAttribution{DeviceID: "phone-1"})
	})
	if !strings.Contains(emptyName, "device_id=phone-1 display_name=\"\"") {
		t.Fatalf("device with empty display name = %q", emptyName)
	}

	// #370 changed this pin: AUTO-* lines now carry the origin channel
	// and device suffix when the fan supplies them (a device-originated
	// stop journals AUTO-DENIED reason=cancelled via=device ...). No
	// internal AUTO path passes an origin except the attributed cancel;
	// a USER line remains impossible for a machine source like "timer".
	auto := captureStdlog(t, func() {
		logResolution("a_1", "s1", "timed_out", "timed_out", "timer", "device", attr)
	})
	if !strings.Contains(auto, "AUTO-TIMED_OUT reason=timed_out via=device device_id=phone-1") ||
		strings.Contains(auto, "USER-") {
		t.Fatalf("AUTO line with a supplied origin = %q", auto)
	}

	// Control characters must not forge a second journal line.
	dirty := captureStdlog(t, func() {
		logResolution("a_1", "s1", "approved", "ok", "custos", "device",
			CustosAttribution{DeviceID: "phone-1", DisplayName: "Fake\napproval x: USER-APPROVED"})
	})
	if strings.Count(dirty, "\n") != 1 || strings.Contains(dirty, "\napproval x") {
		t.Fatalf("dirty display_name forged a log line: %q", dirty)
	}
}

func TestV18_AttributedResolveBridgesHookAndJournal(t *testing.T) {
	hub := NewApprovalHub(time.Hour)

	type bridgeCall struct {
		connector, tool, via string
		attr                 CustosAttribution
	}
	calls := make(chan bridgeCall, 4)
	hub.SetMCPPreAuthAttributedHook(func(connector, tool, via string, attr CustosAttribution) {
		calls <- bridgeCall{connector, tool, via, attr}
	})

	attr := CustosAttribution{DeviceID: "phone-1", DisplayName: "Pocket Phone"}
	id, _ := hub.RegisterOn("s1", "mcp__demo__ping", "args", true, func(string) {})

	out := captureStdlog(t, func() {
		if code := hub.ResolveFromViaAttributed("s1", id, true, "custos", "device", attr); code != 200 {
			t.Fatalf("attributed resolve code = %d, want 200", code)
		}
	})
	select {
	case got := <-calls:
		if got.connector != "demo" || got.tool != "ping" || got.via != "device" {
			t.Fatalf("bridge call = %+v, want demo/ping/device", got)
		}
		if got.attr.DeviceID != "phone-1" || got.attr.DisplayName != "Pocket Phone" {
			t.Fatalf("bridge attr = %+v", got.attr)
		}
	default:
		t.Fatal("attributed preauth hook never fired")
	}
	if !strings.Contains(out, "USER-APPROVED via=device device_id=phone-1 display_name=\"Pocket Phone\"") {
		t.Fatalf("journal line = %q", out)
	}

	// Deny never bridges (the worker lane must still ask), but the
	// USER-DENIED journal line carries the attribution.
	id2, _ := hub.RegisterOn("s1", "mcp__demo__ping", "args", true, func(string) {})
	out2 := captureStdlog(t, func() {
		if code := hub.ResolveFromViaAttributed("s1", id2, false, "custos", "device", attr); code != 200 {
			t.Fatalf("attributed deny code = %d, want 200", code)
		}
	})
	select {
	case got := <-calls:
		t.Fatalf("deny must not bridge the worker lane: %+v", got)
	default:
	}
	if !strings.Contains(out2, "USER-DENIED via=device device_id=phone-1") {
		t.Fatalf("deny journal line = %q", out2)
	}
}

func TestV18_ZeroAttrResolveIsByteIdentical(t *testing.T) {
	hub := NewApprovalHub(time.Hour)
	seen := make(chan bridgeCall2, 4)
	hub.SetMCPPreAuthAttributedHook(func(connector, tool, via string, attr CustosAttribution) {
		seen <- bridgeCall2{connector, tool, via, attr}
	})

	id, _ := hub.RegisterOn("s1", "mcp__demo__ping", "args", true, func(string) {})
	out := captureStdlog(t, func() {
		if code := hub.ResolveFromViaAttributed("s1", id, true, "custos", "web", CustosAttribution{}); code != 200 {
			t.Fatalf("zero-attr resolve code = %d, want 200", code)
		}
	})
	call := <-seen
	if call.attr.DeviceID != "" || call.attr.DisplayName != "" {
		t.Fatalf("zero-attr resolve forwarded attribution: %+v", call.attr)
	}
	if strings.Contains(out, "device_id=") {
		t.Fatalf("zero-attr journal line must match pre-v18: %q", out)
	}
	if !strings.Contains(out, "USER-APPROVED via=web") {
		t.Fatalf("zero-attr journal line = %q", out)
	}
}

type bridgeCall2 struct {
	connector, tool, via string
	attr                 CustosAttribution
}

// TestV18_PlainHookBackCompat pins the pre-v18 wiring: with only the
// plain hook registered, an attributed resolve entry point still drives
// it, and journal lines stay in the pre-v18 format.
func TestV18_PlainHookBackCompat(t *testing.T) {
	hub := NewApprovalHub(time.Hour)
	type plainCall struct{ connector, tool, via string }
	calls := make(chan plainCall, 4)
	hub.SetMCPPreAuthHook(func(connector, tool, via string) {
		calls <- plainCall{connector, tool, via}
	})

	id, _ := hub.RegisterOn("s1", "mcp__demo__ping", "args", true, func(string) {})
	out := captureStdlog(t, func() {
		code, err := hub.ResolveScopeVia("s1", id, true, "custos", "device", "")
		if code != 200 || err != nil {
			t.Fatalf("plain resolve = (%d,%v), want (200,nil)", code, err)
		}
	})
	call := <-calls
	if call != (plainCall{"demo", "ping", "device"}) {
		t.Fatalf("plain hook call = %+v", call)
	}
	if strings.Contains(out, "device_id=") {
		t.Fatalf("plain wiring must keep pre-v18 journal lines: %q", out)
	}
}

// TestV18_AttributedHookWinsOverPlain documents that registering both
// hooks routes the bridge exactly once, through the attributed variant.
func TestV18_AttributedHookWinsOverPlain(t *testing.T) {
	hub := NewApprovalHub(time.Hour)
	var plainHits, attrHits int
	hub.SetMCPPreAuthHook(func(string, string, string) { plainHits++ })
	hub.SetMCPPreAuthAttributedHook(func(string, string, string, CustosAttribution) { attrHits++ })

	id, _ := hub.RegisterOn("s1", "mcp__demo__ping", "args", true, func(string) {})
	if code := hub.ResolveFromViaAttributed("s1", id, true, "custos", "device",
		CustosAttribution{DeviceID: "phone-1"}); code != 200 {
		t.Fatalf("resolve code = %d, want 200", code)
	}
	if attrHits != 1 || plainHits != 0 {
		t.Fatalf("hits: attributed=%d plain=%d, want 1/0", attrHits, plainHits)
	}
}
