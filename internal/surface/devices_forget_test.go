package surface

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func registerTestDevice(t *testing.T, e *testDeviceEnv, id, name string) string {
	t.Helper()
	if err := e.door.Register(id, name, []DeclaredRail{{Name: "calendar", ReadOnly: true}}); err != nil {
		t.Fatalf("register %s: %v", id, err)
	}
	tok, err := e.srv.Store.CreateDeviceToken("device:"+id, id, name, "android", "0.0.0-test")
	if err != nil {
		t.Fatalf("device token %s: %v", id, err)
	}
	if !e.srv.Store.Verify(tok) {
		t.Fatalf("fresh device token for %s does not verify", id)
	}
	return tok
}

func auditedActors(e *testDeviceEnv, kind, deviceID string) []string {
	e.door.mu.Lock()
	defer e.door.mu.Unlock()
	var actors []string
	for i, k := range e.door.auditKinds {
		if k == kind && e.door.audited[i].DeviceID == deviceID {
			actors = append(actors, e.door.audited[i].Actor)
		}
	}
	return actors
}

func TestForgetDevice_RemovesRecordRevokesCredentialAndAttributesActor(t *testing.T) {
	e := setupDeviceEnv(t, true)
	tok := registerTestDevice(t, e, "phone-a", "Phone A")

	res, err := e.srv.forgetDevice("phone-a", "cli")
	if err != nil {
		t.Fatalf("forgetDevice: %v", err)
	}
	if res.DisplayName != "Phone A" || res.TokensRevoked != 1 {
		t.Fatalf("result = %+v, want name Phone A and 1 token revoked", res)
	}
	if e.srv.Store.Verify(tok) {
		t.Fatal("the forgotten device's credential still verifies")
	}
	if _, err := e.door.Get("phone-a"); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("device record still present: %v", err)
	}
	if got := auditedActors(e, AuditKindDeviceForgotten, "phone-a"); len(got) != 1 || got[0] != "cli" {
		t.Fatalf("device_forgotten actors = %v, want [cli]", got)
	}
}

// A collision-suffixed id begins with the id it collided with. Forgetting the
// short id must never revoke or remove the longer one.
func TestForgetDevice_MatchesTheIDExactly_notAsAPrefix(t *testing.T) {
	e := setupDeviceEnv(t, true)
	oldTok := registerTestDevice(t, e, "pixel", "Pixel")
	newTok := registerTestDevice(t, e, "pixel-f569", "Pixel")

	if _, err := e.srv.forgetDevice("pixel", "cli"); err != nil {
		t.Fatalf("forgetDevice: %v", err)
	}

	if e.srv.Store.Verify(oldTok) {
		t.Fatal("the forgotten device's credential still verifies")
	}
	if !e.srv.Store.Verify(newTok) {
		t.Fatal("forgetting 'pixel' revoked the credential of 'pixel-f569'")
	}
	if _, err := e.door.Get("pixel-f569"); err != nil {
		t.Fatalf("forgetting 'pixel' removed 'pixel-f569': %v", err)
	}
}

func TestForgetDevice_ErrorKinds(t *testing.T) {
	noDoor := setupDeviceEnv(t, false)
	if _, err := noDoor.srv.forgetDevice("phone-a", "cli"); !errors.Is(err, errDevicesUnavailable) {
		t.Fatalf("no door: err = %v, want errDevicesUnavailable", err)
	}
	e := setupDeviceEnv(t, true)
	if _, err := e.srv.forgetDevice("Not A Slug!", "cli"); !errors.Is(err, errDeviceBadID) {
		t.Fatalf("bad id: err = %v, want errDeviceBadID", err)
	}
}

func TestForgetAllDevices_RemovesEveryDeviceAndSweepsOrphans_butNotPlainTokens(t *testing.T) {
	e := setupDeviceEnv(t, true)
	tokA := registerTestDevice(t, e, "phone-a", "Phone A")
	tokB := registerTestDevice(t, e, "phone-b", "Phone B")

	// A device-bound credential whose device record is already gone.
	orphan, err := e.srv.Store.CreateDeviceToken("device:ghost", "ghost", "Ghost", "android", "0.0.0-test")
	if err != nil {
		t.Fatal(err)
	}
	// An ordinary API/web credential must survive.
	plain, err := e.srv.Store.Create("ops-cli")
	if err != nil {
		t.Fatal(err)
	}

	res, err := e.srv.forgetAllDevices("cli")
	if err != nil {
		t.Fatalf("forgetAllDevices: %v", err)
	}

	if len(res.Devices) != 2 || res.Devices[0].DeviceID != "phone-a" || res.Devices[1].DeviceID != "phone-b" {
		t.Fatalf("forgotten = %+v, want phone-a then phone-b", res.Devices)
	}
	if res.OrphanTokensRevoked != 1 {
		t.Fatalf("orphan tokens revoked = %d, want 1", res.OrphanTokensRevoked)
	}
	for name, tok := range map[string]string{"phone-a": tokA, "phone-b": tokB, "orphan": orphan} {
		if e.srv.Store.Verify(tok) {
			t.Fatalf("%s credential still verifies after forget-all", name)
		}
	}
	if !e.srv.Store.Verify(plain) || !e.srv.Store.Verify(e.tok) {
		t.Fatal("forget-all revoked an ordinary (non-device) credential")
	}
	if got := e.door.List(); len(got) != 0 {
		t.Fatalf("devices left after forget-all: %+v", got)
	}
}

func TestForgetAllDevices_WithNothingPairedIsANoOp(t *testing.T) {
	e := setupDeviceEnv(t, true)
	res, err := e.srv.forgetAllDevices("cli")
	if err != nil || len(res.Devices) != 0 || res.OrphanTokensRevoked != 0 {
		t.Fatalf("empty forget-all = %+v, %v", res, err)
	}
	if !e.srv.Store.Verify(e.tok) {
		t.Fatal("forget-all with no devices revoked the ordinary credential")
	}
}

// --- control socket ---

func devicesSocket(t *testing.T, e *testDeviceEnv) string {
	t.Helper()
	path := tempSocket(t)
	closer, err := e.srv.ServeSocket(path, func() error { return nil })
	if err != nil {
		t.Fatalf("ServeSocket: %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })
	return path
}

func TestDevicesSocket_ListForgetAndForgetAll(t *testing.T) {
	e := setupDeviceEnv(t, true)
	tokA := registerTestDevice(t, e, "phone-a", "Phone A")
	registerTestDevice(t, e, "phone-b", "Phone B")
	path := devicesSocket(t, e)

	raw, err := DevicesViaSocket(path, "list")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var list DeviceListReply
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("list payload %q: %v", raw, err)
	}
	if len(list.Devices) != 2 || list.Devices[0].DeviceID != "phone-a" || list.Devices[1].DisplayName != "Phone B" {
		t.Fatalf("list = %+v", list)
	}

	raw, err = DevicesViaSocket(path, "forget phone-a")
	if err != nil {
		t.Fatalf("forget: %v", err)
	}
	var one DeviceForgetReply
	if err := json.Unmarshal(raw, &one); err != nil {
		t.Fatal(err)
	}
	if len(one.Forgotten) != 1 || one.Forgotten[0].DeviceID != "phone-a" || one.Forgotten[0].TokensRevoked != 1 {
		t.Fatalf("forget reply = %+v", one)
	}
	if e.srv.Store.Verify(tokA) {
		t.Fatal("credential survived DEVICES forget")
	}
	if got := auditedActors(e, AuditKindDeviceForgotten, "phone-a"); len(got) != 1 || got[0] != "cli" {
		t.Fatalf("socket forget attributed to %v, want [cli]", got)
	}

	raw, err = DevicesViaSocket(path, "forget-all")
	if err != nil {
		t.Fatalf("forget-all: %v", err)
	}
	var all DeviceForgetReply
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Forgotten) != 1 || all.Forgotten[0].DeviceID != "phone-b" {
		t.Fatalf("forget-all reply = %+v", all)
	}
	if got := e.door.List(); len(got) != 0 {
		t.Fatalf("devices left: %+v", got)
	}
}

func TestDevicesSocket_RejectsBadInput(t *testing.T) {
	e := setupDeviceEnv(t, true)
	registerTestDevice(t, e, "phone-a", "Phone A")
	path := devicesSocket(t, e)

	for _, tc := range []struct{ args, want string }{
		{"forget does-not-exist", "no such device"},
		{"forget Not-A-Slug!", "no such device"},
		{"forget", "usage"},
		{"forget a b", "usage"},
		{"forget-all now", "usage"},
		{"list extra", "usage"},
		{"explode", "unknown"},
		{"", "usage"},
	} {
		_, err := DevicesViaSocket(path, tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("DEVICES %q: err = %v, want containing %q", tc.args, err, tc.want)
		}
	}
	if got := e.door.List(); len(got) != 1 {
		t.Fatalf("a rejected command changed the device set: %+v", got)
	}
}

func TestDevicesSocket_NoDoorReportsUnavailable(t *testing.T) {
	e := setupDeviceEnv(t, false)
	path := devicesSocket(t, e)
	if _, err := DevicesViaSocket(path, "list"); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("err = %v, want devices door unavailable", err)
	}
}

func TestDevicesViaSocket_NoDaemonIsErrNotListening(t *testing.T) {
	if _, err := DevicesViaSocket(tempSocket(t), "list"); !errors.Is(err, ErrNotListening) {
		t.Fatalf("err = %v, want ErrNotListening", err)
	}
}

func TestRevokeDeviceTokens_LeavesOrdinaryCredentials(t *testing.T) {
	store, err := OpenTokenStore(t.TempDir() + "/tokens.json")
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := store.Create("ops")
	expiring, _ := store.CreateExpiring("temp", 3600e9)
	dev, _ := store.CreateDeviceToken("device:d1", "d1", "D1", "android", "0")
	kindOnly, _ := store.CreateKind("paired:app:x", TokenKindDevice)
	// Bound to a device but with no kind (an entry that predates the kind field):
	// RevokeDevice revokes by binding alone, so the sweep must as well.
	boundOnly, err := store.createEntry("device:legacy", "", 0, "legacy", "Legacy", "android", "0")
	if err != nil {
		t.Fatal(err)
	}

	n, err := store.RevokeDeviceTokens()
	if err != nil || n != 3 {
		t.Fatalf("RevokeDeviceTokens = %d, %v; want 3, nil", n, err)
	}
	if !store.Verify(plain) || !store.Verify(expiring) {
		t.Fatal("an ordinary credential was revoked")
	}
	if store.Verify(dev) || store.Verify(kindOnly) || store.Verify(boundOnly) {
		t.Fatal("a device credential survived")
	}
	if n, err := store.RevokeDeviceTokens(); err != nil || n != 0 {
		t.Fatalf("second sweep = %d, %v; want 0, nil", n, err)
	}
}
