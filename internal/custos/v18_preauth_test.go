package custos

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// v18 covers the optional attribution tail on MCP-PREAUTH: door-wire
// grammar (back-compat + rejections), PreAuthStore attributed
// round-trip, and the worker_call_allowed audit shape.

func TestV18_PreAuthDoorParser(t *testing.T) {
	v, _, sockPath, token := startAttributionDoorHarness(t)
	conn, br := dialRawDoor(t, sockPath, token, "v18_preauth")

	t.Run("TailLessCompat", func(t *testing.T) {
		if got := sendDoorCmd(t, conn, br, "MCP-PREAUTH mail send web"); got != "OK" {
			t.Fatalf("tail-less = %q, want OK", got)
		}
		via, ok := v.PreAuth().Consume("mail", "send")
		if !ok || via != "web" {
			t.Fatalf("Consume after tail-less = (%q,%v), want (web,true)", via, ok)
		}
		// Pre-v18 accepted any 4-token command verbatim (no via enum on
		// this verb); the tail-less path must keep doing exactly that.
		if got := sendDoorCmd(t, conn, br, "MCP-PREAUTH mail send bogus"); got != "OK" {
			t.Fatalf("tail-less bogus via = %q, want OK (pre-v18 parity)", got)
		}
		via, dev, dn, ok := v.PreAuth().ConsumeAttributed("mail", "send")
		if !ok || via != "bogus" || dev != "" || dn != "" {
			t.Fatalf("ConsumeAttributed tail-less = (%q,%q,%q,%v), want (bogus,,,true)", via, dev, dn, ok)
		}
	})

	t.Run("DevDnDecoded", func(t *testing.T) {
		cmd := "MCP-PREAUTH mail send device dev phone-1 dn " + b64u("Pocket Phone")
		if got := sendDoorCmd(t, conn, br, cmd); got != "OK" {
			t.Fatalf("full tail = %q, want OK", got)
		}
		via, dev, dn, ok := v.PreAuth().ConsumeAttributed("mail", "send")
		if !ok || via != "device" || dev != "phone-1" || dn != "Pocket Phone" {
			t.Fatalf("full tail entry = (%q,%q,%q,%v)", via, dev, dn, ok)
		}

		if got := sendDoorCmd(t, conn, br, "MCP-PREAUTH mail send device dev phone-2"); got != "OK" {
			t.Fatalf("dev-only = %q, want OK", got)
		}
		via, dev, dn, ok = v.PreAuth().ConsumeAttributed("mail", "send")
		if !ok || via != "device" || dev != "phone-2" || dn != "" {
			t.Fatalf("dev-only entry = (%q,%q,%q,%v)", via, dev, dn, ok)
		}

		// Slugs named like tail keywords must survive positional parsing.
		for _, slug := range []string{"dn", "dev"} {
			cmd := "MCP-PREAUTH mail send device dev " + slug + " dn " + b64u("Name "+slug)
			if got := sendDoorCmd(t, conn, br, cmd); got != "OK" {
				t.Fatalf("slug=%q = %q, want OK", slug, got)
			}
			_, dev, dn, ok = v.PreAuth().ConsumeAttributed("mail", "send")
			if !ok || dev != slug || dn != "Name "+slug {
				t.Fatalf("slug=%q entry = (%q,%q,%v)", slug, dev, dn, ok)
			}
		}
	})

	t.Run("GrammarRejections", func(t *testing.T) {
		validB64 := b64u("ok")
		padded := base64.URLEncoding.EncodeToString([]byte("hi")) // has '='
		oversized := strings.Repeat("A", 513)
		longSlug := strings.Repeat("a", 33)

		cases := []struct{ name, cmd string }{
			{"missing_value", "MCP-PREAUTH mail send device dev"},
			{"odd_trailing_token", "MCP-PREAUTH mail send device dev phone-1 extra"},
			{"duplicate_dev", "MCP-PREAUTH mail send device dev phone-1 dev phone-2"},
			{"reordered_dn_before_dev", "MCP-PREAUTH mail send device dn " + validB64 + " dev phone-1"},
			{"unknown_key_ua", "MCP-PREAUTH mail send device ua " + validB64},
			{"unknown_key", "MCP-PREAUTH mail send device foo bar"},
			{"dn_without_dev", "MCP-PREAUTH mail send device dn " + validB64},
			{"dev_on_web", "MCP-PREAUTH mail send web dev phone-1"},
			{"dn_on_web", "MCP-PREAUTH mail send web dev phone-1 dn " + validB64},
			{"dev_on_telegram", "MCP-PREAUTH mail send telegram dev phone-1"},
			{"bad_slug_upper", "MCP-PREAUTH mail send device dev Phone-1"},
			{"bad_slug_leading_dash", "MCP-PREAUTH mail send device dev -phone"},
			{"bad_slug_too_long", "MCP-PREAUTH mail send device dev " + longSlug},
			{"b64_padding", "MCP-PREAUTH mail send device dev phone-1 dn " + padded},
			{"b64_plus", "MCP-PREAUTH mail send device dev phone-1 dn ab+c"},
			{"b64_undecodable", "MCP-PREAUTH mail send device dev phone-1 dn !!!"},
			{"oversized_dn", "MCP-PREAUTH mail send device dev phone-1 dn " + oversized},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := sendDoorCmd(t, conn, br, tc.cmd); got != "ERR bad_request" {
					t.Fatalf("cmd %q -> %q, want ERR bad_request", tc.cmd, got)
				}
			})
		}

		// The connection must survive every bad_request, and a rejected
		// verb must have recorded nothing.
		if _, ok := v.PreAuth().Consume("mail", "send"); ok {
			t.Fatal("rejected preauth stored an entry")
		}
		if got := sendDoorCmd(t, conn, br, "MCP-PREAUTH mail send device dev phone-9"); got != "OK" {
			t.Fatalf("post-error valid command = %q, want OK (connection must survive)", got)
		}
		_, dev, _, ok := v.PreAuth().ConsumeAttributed("mail", "send")
		if !ok || dev != "phone-9" {
			t.Fatalf("post-error entry dev = %q, want phone-9", dev)
		}
	})
}

func TestV18_PreAuthStoreRoundTrip(t *testing.T) {
	s := NewPreAuthStore()

	s.PutAttributed("mail", "send", "device", "phone-1", "Alpha Phone")
	via, dev, dn, ok := s.ConsumeAttributed("mail", "send")
	if !ok || via != "device" || dev != "phone-1" || dn != "Alpha Phone" {
		t.Fatalf("attributed round-trip = (%q,%q,%q,%v)", via, dev, dn, ok)
	}
	if _, _, _, ok := s.ConsumeAttributed("mail", "send"); ok {
		t.Fatal("entry not single-use")
	}

	// Plain Put stores empty attribution (pre-v18 parity).
	s.Put("mail", "send", "web")
	via, dev, dn, ok = s.ConsumeAttributed("mail", "send")
	if !ok || via != "web" || dev != "" || dn != "" {
		t.Fatalf("plain Put via attributed lookup = (%q,%q,%q,%v), want empty attrs", via, dev, dn, ok)
	}

	// Consume (legacy view) still works over attributed entries.
	s.PutAttributed("mail", "recv", "device", "phone-2", "Beta")
	if via, ok := s.Consume("mail", "recv"); !ok || via != "device" {
		t.Fatalf("legacy Consume over attributed entry = (%q,%v)", via, ok)
	}

	// Nil store stays safe on both entry points.
	var nilStore *PreAuthStore
	nilStore.PutAttributed("x", "y", "device", "d", "n")
	if _, _, _, ok := nilStore.ConsumeAttributed("x", "y"); ok {
		t.Fatal("nil store must refuse")
	}

	// Expired entries drop attribution with the entry itself.
	exp := NewPreAuthStore()
	exp.mu.Lock()
	exp.entries[preAuthKey("mail", "send")] = preAuthEntry{
		via:         "device",
		deviceID:    "phone-1",
		displayName: "Stale",
		expiresAt:   time.Now().Add(-time.Second),
	}
	exp.mu.Unlock()
	if _, _, _, ok := exp.ConsumeAttributed("mail", "send"); ok {
		t.Fatal("expired entry must not consume")
	}
}

func TestV18_PreAuthAuditRecordShape(t *testing.T) {
	SetTestAgeWorkFactor(10)
	dir := t.TempDir()
	passphrase := "test-passphrase-v18"
	v := NewVault(dir, 5*time.Second)
	if err := v.Init(passphrase); err != nil {
		t.Fatalf("Vault.Init: %v", err)
	}
	if err := v.Unlock(passphrase, false); err != nil {
		t.Fatalf("Vault.Unlock: %v", err)
	}
	defer func() { _ = v.Lock() }()

	guard := MCPCallGuard{Vault: v, Actor: "door"}

	// Attributed: gate consumes the v18 entry and its attrs reach the line.
	v.PreAuth().PutAttributed("mail", "send", "device", "phone-1", "Pocket Phone")
	preAuth, err := guard.gate("mail", "send")
	if err != nil {
		t.Fatalf("gate with attributed preauth: %v", err)
	}
	if preAuth.via != "device" || preAuth.deviceID != "phone-1" || preAuth.displayName != "Pocket Phone" {
		t.Fatalf("gate returned %+v, want device/phone-1/Pocket Phone", preAuth)
	}
	guard.auditAllowedVia("mail", "send", preAuth.via, preAuth.deviceID, preAuth.displayName)
	rec, err := v.Audit().ReadTailRecord()
	if err != nil || rec == nil {
		t.Fatalf("ReadTailRecord: %v", err)
	}
	if rec.Kind != AuditKindWorkerCallAllowed || rec.Reason != "preauth" || rec.Via != "device" ||
		rec.DeviceID != "phone-1" || rec.DisplayName != "Pocket Phone" {
		t.Fatalf("attributed worker_call_allowed = %+v", rec)
	}

	// Tail-less: fields stay empty and are omitted from the raw line.
	v.PreAuth().Put("mail", "recv", "web")
	preAuth, err = guard.gate("mail", "recv")
	if err != nil {
		t.Fatalf("gate with tail-less preauth: %v", err)
	}
	if preAuth.via != "web" || preAuth.deviceID != "" || preAuth.displayName != "" {
		t.Fatalf("tail-less gate returned %+v, want via=web empty attrs", preAuth)
	}
	guard.auditAllowedVia("mail", "recv", preAuth.via, preAuth.deviceID, preAuth.displayName)
	raw, _, _, err := v.Audit().ReadTailLine()
	if err != nil {
		t.Fatalf("ReadTailLine: %v", err)
	}
	for _, key := range []string{"device_id", "display_name"} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("tail-less line must omit %q: %s", key, raw)
		}
	}
	var rec2 AuditRecord
	if err := json.Unmarshal(raw, &rec2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rec2.Kind != AuditKindWorkerCallAllowed || rec2.Reason != "preauth" || rec2.Via != "web" {
		t.Fatalf("tail-less worker_call_allowed = %+v", rec2)
	}

	// Mixed attributed + unattributed lines keep the chain verifiable.
	res, err := v.Audit().Verify(v.instanceKey)
	if err != nil || res.IsBroken || res.IsDangling {
		t.Fatalf("Audit.Verify across v18 lines: res=%+v err=%v", res, err)
	}
}

// TestV18_PreAuthDoorScrubsWrittenAuditJSON drives a dirty asserted
// display_name over the wire and proves the ledger line only ever sees
// the server-side scrubbed, capped form (mirrors the v15 scrub gate).
func TestV18_PreAuthDoorScrubsWrittenAuditJSON(t *testing.T) {
	v, _, sockPath, token := startAttributionDoorHarness(t)
	conn, br := dialRawDoor(t, sockPath, token, "v18_scrub")

	dirtyDN := "Dev\x00 user@example.com \u202e 192.0.2.10"
	cmd := "MCP-PREAUTH mail send device dev phone-1 dn " + b64u(dirtyDN)
	if got := sendDoorCmd(t, conn, br, cmd); got != "OK" {
		t.Fatalf("cmd = %q, want OK", got)
	}

	guard := MCPCallGuard{Vault: v, Actor: "door"}
	preAuth, err := guard.gate("mail", "send")
	if err != nil {
		t.Fatalf("gate: %v", err)
	}
	guard.auditAllowedVia("mail", "send", preAuth.via, preAuth.deviceID, preAuth.displayName)

	raw, _, _, err := v.Audit().ReadTailLine()
	if err != nil {
		t.Fatalf("ReadTailLine: %v", err)
	}
	line := string(raw)
	for _, forbidden := range []string{"user@example.com", "192.0.2.10", "\u202e", "\x00"} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("audit JSON leaked %q in %s", forbidden, line)
		}
	}
	var rec AuditRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if rec.DeviceID != "phone-1" || !strings.Contains(rec.DisplayName, "[redacted]") {
		t.Fatalf("unexpected scrubbed record: %+v", rec)
	}
}
