package surface

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lararium-app/lararium/internal/penatus"
	"github.com/lararium-app/lararium/internal/router"
)

// v19 covers the runtime approval-window setting (issue #371): the
// /v1/settings/approvals pair, persistence and precedence, the closed
// clamp bounds, the new-cards-only law, the turn-ceiling follow rule, and
// credential-binding attribution on the change line.

type settingsTestEnv struct {
	srv      *Server
	store    *TokenStore
	hub      *ApprovalHub
	ts       *httptest.Server
	webTok   string
	settings *SettingsStore
}

func newSettingsTestEnv(t *testing.T) *settingsTestEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := ServeConfig{}
	store, err := OpenTokenStore(filepath.Join(dir, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	webTok, err := store.Create("owner-web")
	if err != nil {
		t.Fatal(err)
	}
	settings := OpenSettingsStore(filepath.Join(dir, settingsFileName))
	hub := NewApprovalHub(EffectiveApprovalTimeout(settings, cfg))
	srv := &Server{Cfg: cfg, Store: store, Settings: settings}
	srv.SetApprovalHub(hub)
	ts := httptest.NewServer(NewServer(srv))
	t.Cleanup(ts.Close)
	return &settingsTestEnv{srv: srv, store: store, hub: hub, ts: ts, webTok: webTok, settings: settings}
}

func approvalsRequest(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	var rdr *strings.Reader
	if body == "" {
		rdr = strings.NewReader("")
	} else {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, buf.String()
}

func parseApprovalsView(t *testing.T, body string) approvalsSettingsView {
	t.Helper()
	var v approvalsSettingsView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode approvals view %q: %v", body, err)
	}
	return v
}

func TestV19_ApprovalsGetPutRoundTripAndPersistence(t *testing.T) {
	env := newSettingsTestEnv(t)
	url := env.ts.URL + "/v1/settings/approvals"

	// Boot state: nothing persisted, nothing configured — the default tier.
	code, body := approvalsRequest(t, http.MethodGet, url, env.webTok, "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", code, body)
	}
	v := parseApprovalsView(t, body)
	if v.ApprovalTimeoutSeconds != 300 || v.Min != 60 || v.Max != 3600 || v.Source != "default" {
		t.Fatalf("default-tier view = %+v", v)
	}

	// PUT moves the live hub and reports the persisted tier.
	code, body = approvalsRequest(t, http.MethodPut, url, env.webTok, `{"approval_timeout_seconds":900}`)
	if code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", code, body)
	}
	v = parseApprovalsView(t, body)
	if v.ApprovalTimeoutSeconds != 900 || v.Source != "persisted" {
		t.Fatalf("PUT view = %+v", v)
	}
	if got := env.hub.ApprovalTimeout(); got != 15*time.Minute {
		t.Fatalf("hub window after PUT = %v, want 15m", got)
	}

	// GET round-trips the new value.
	code, body = approvalsRequest(t, http.MethodGet, url, env.webTok, "")
	if code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", code, body)
	}
	v = parseApprovalsView(t, body)
	if v.ApprovalTimeoutSeconds != 900 || v.Source != "persisted" {
		t.Fatalf("GET-after-PUT view = %+v", v)
	}

	// The file exists, is 0600, and carries the seconds value.
	fi, err := os.Stat(env.settings.Path())
	if err != nil {
		t.Fatalf("settings file: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("settings file mode = %o, want 600", perm)
	}

	// Simulated daemon reload: a fresh store over the same file must seed
	// a fresh hub with the persisted window.
	reloaded := OpenSettingsStore(env.settings.Path())
	d, ok := reloaded.ApprovalTimeout()
	if !ok || d != 15*time.Minute {
		t.Fatalf("reloaded persisted window = %v ok=%v, want 15m", d, ok)
	}
	seed := EffectiveApprovalTimeout(reloaded, ServeConfig{})
	if seed != 15*time.Minute {
		t.Fatalf("reload seed = %v, want 15m (persisted must beat the default)", seed)
	}
	seededHub := NewApprovalHub(seed)
	if seededHub.ApprovalTimeout() != 15*time.Minute {
		t.Fatalf("seeded hub window = %v, want 15m", seededHub.ApprovalTimeout())
	}
}

func TestV19_ApprovalsPrecedencePersistedConfigDefault(t *testing.T) {
	dir := t.TempDir()
	settings := OpenSettingsStore(filepath.Join(dir, settingsFileName))

	// Default tier: nothing persisted, nothing configured.
	srv := &Server{Settings: settings}
	if secs, src := srv.approvalWindowView(); secs != 300 || src != "default" {
		t.Fatalf("empty view = %d/%s, want 300/default", secs, src)
	}

	// Config tier: a normalized serve block carrying an explicit seed.
	cfg := ServeConfig{ApprovalTimeout: 7 * time.Minute}
	if err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	srvCfg := &Server{Cfg: cfg, Settings: settings}
	if secs, src := srvCfg.approvalWindowView(); secs != 420 || src != "config" {
		t.Fatalf("config-tier view = %d/%s, want 420/config", secs, src)
	}

	// A re-normalized copy must not forge the config tier.
	var norm ServeConfig
	if err := norm.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := norm.Normalize(); err != nil {
		t.Fatal(err)
	}
	srvNorm := &Server{Cfg: norm, Settings: settings}
	if secs, src := srvNorm.approvalWindowView(); secs != 300 || src != "default" {
		t.Fatalf("double-normalized view = %d/%s, want 300/default", secs, src)
	}

	// Persisted tier beats the config seed everywhere it is consulted.
	if err := settings.SetApprovalTimeout(10 * time.Minute); err != nil {
		t.Fatal(err)
	}
	if secs, src := srvCfg.approvalWindowView(); secs != 600 || src != "persisted" {
		t.Fatalf("persisted-tier view = %d/%s, want 600/persisted", secs, src)
	}
	if got := EffectiveApprovalTimeout(settings, cfg); got != 10*time.Minute {
		t.Fatalf("effective seed = %v, want 10m (persisted must beat yaml)", got)
	}
}

func TestV19_ApprovalsClampBoundaries(t *testing.T) {
	env := newSettingsTestEnv(t)
	url := env.ts.URL + "/v1/settings/approvals"

	for _, rejected := range []string{
		`{"approval_timeout_seconds":0}`, `{"approval_timeout_seconds":59}`,
		`{"approval_timeout_seconds":3601}`, `{"approval_timeout_seconds":-5}`,
		`{"approval_timeout_seconds":120.5}`, `{"approval_timeout_seconds":"900"}`,
		`{"approval_timeout_seconds":null}`, `{}`, `not json`,
	} {
		code, body := approvalsRequest(t, http.MethodPut, url, env.webTok, rejected)
		if code != http.StatusBadRequest {
			t.Fatalf("PUT %s status = %d body=%s, want 400", rejected, code, body)
		}
	}
	// The out-of-range refusal echoes the closed clamp.
	code, body := approvalsRequest(t, http.MethodPut, url, env.webTok, `{"approval_timeout_seconds":3601}`)
	if code != http.StatusBadRequest {
		t.Fatalf("clamp status = %d", code)
	}
	var clamp struct {
		Error string `json:"error"`
		Min   int    `json:"min"`
		Max   int    `json:"max"`
	}
	if err := json.Unmarshal([]byte(body), &clamp); err != nil {
		t.Fatalf("clamp body %q: %v", body, err)
	}
	if clamp.Min != 60 || clamp.Max != 3600 {
		t.Fatalf("clamp echo = %+v, want min 60 max 3600", clamp)
	}
	// Nothing landed: still the default tier, hub unmoved.
	if got := env.hub.ApprovalTimeout(); got != 5*time.Minute {
		t.Fatalf("hub window after refusals = %v, want 5m", got)
	}
	if _, src := env.srv.approvalWindowView(); src != "default" {
		t.Fatalf("source after refusals = %s, want default", src)
	}

	// Closed bounds are inclusive.
	for _, accepted := range []struct {
		body string
		want int64
	}{
		{`{"approval_timeout_seconds":60}`, 60},
		{`{"approval_timeout_seconds":3600}`, 3600},
	} {
		code, body := approvalsRequest(t, http.MethodPut, url, env.webTok, accepted.body)
		if code != http.StatusOK {
			t.Fatalf("PUT %s status = %d body=%s, want 200", accepted.body, code, body)
		}
		v := parseApprovalsView(t, body)
		if v.ApprovalTimeoutSeconds != accepted.want || v.Source != "persisted" {
			t.Fatalf("PUT %s view = %+v", accepted.body, v)
		}
	}
	if got := env.hub.ApprovalTimeout(); got != time.Hour {
		t.Fatalf("hub window after boundary PUTs = %v, want 1h", got)
	}

	// Methods other than GET/PUT get the house 405.
	if code, _ := approvalsRequest(t, http.MethodPost, url, env.webTok, `{}`); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", code)
	}
}

func TestV19_ApprovalsPutWithoutStoreIs503(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenTokenStore(filepath.Join(dir, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := store.Create("owner")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Store: store} // no Settings overlay attached
	ts := httptest.NewServer(NewServer(srv))
	defer ts.Close()
	code, body := approvalsRequest(t, http.MethodPut, ts.URL+"/v1/settings/approvals", tok, `{"approval_timeout_seconds":900}`)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("PUT without store = %d body=%s, want 503", code, body)
	}
}

// cardWindow reads the minted card's creation/expiry stamps under the
// hub's own mutex (white-box, same-package by house rule).
func cardWindow(t *testing.T, h *ApprovalHub, id string) (createdAt, expiresAt time.Time) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	ap, ok := h.findLocked(id)
	if !ok {
		t.Fatalf("card %s not found", id)
	}
	return ap.createdAt, ap.expiresAt
}

func TestV19_ApprovalWindowIsNewCardsOnly(t *testing.T) {
	hub := NewApprovalHub(5 * time.Second)

	idA, _ := hub.RegisterOn("s1", "toolA", "args", true, func(string) {})
	createdA, expiresA := cardWindow(t, hub, idA)

	hub.SetApprovalTimeout(30 * time.Second)

	idB, _ := hub.RegisterOn("s1", "toolB", "args", true, func(string) {})
	createdB, expiresB := cardWindow(t, hub, idB)

	// A keeps the window it was minted with — byte-identical stamps, i.e.
	// no re-arm and no silent extension.
	if createdB0, expiresB0 := cardWindow(t, hub, idA); !createdB0.Equal(createdA) || !expiresB0.Equal(expiresA) {
		t.Fatalf("in-flight card A was re-armed: %v/%v -> %v/%v", createdA, expiresA, createdB0, expiresB0)
	}
	if got := expiresA.Sub(createdA); got != 5*time.Second {
		t.Fatalf("card A window = %v, want 5s", got)
	}
	if got := expiresB.Sub(createdB); got != 30*time.Second {
		t.Fatalf("card B window = %v, want 30s", got)
	}

	// The custody lane's default-timeout cards follow the same rule, and
	// an explicit per-card timeout still wins (bridge/A6 ranks untouched).
	idC, _ := hub.RegisterCustosNamed("", "", "toolC", "dest", "args", 0, nil)
	createdC, expiresC := cardWindow(t, hub, idC)
	if got := expiresC.Sub(createdC); got != 30*time.Second {
		t.Fatalf("custos card C window = %v, want 30s", got)
	}
	idD, _ := hub.RegisterCustosNamed("", "", "toolD", "dest", "args", 2*time.Second, nil)
	createdD, expiresD := cardWindow(t, hub, idD)
	if got := expiresD.Sub(createdD); got != 2*time.Second {
		t.Fatalf("explicit-timeout card D window = %v, want 2s", got)
	}
}

func TestV19_EngineTimeoutFollowsApprovalWindow(t *testing.T) {
	newHub := func(t *testing.T, turnTimeout, window time.Duration) *Hub {
		t.Helper()
		ap := NewApprovalHub(window)
		return NewHub(ServeConfig{TurnTimeout: turnTimeout}, t.TempDir(), 1000, 80, nil, nil, ap)
	}

	// Window 15m with turn_timeout 10m: the ceiling lifts to 15m + 5m.
	if got := newHub(t, 10*time.Minute, 15*time.Minute).engineTimeout(); got != 20*time.Minute {
		t.Fatalf("engineTimeout(10m,15m) = %v, want 20m", got)
	}
	// turn_timeout larger than window+slack still wins unchanged.
	if got := newHub(t, 30*time.Minute, 15*time.Minute).engineTimeout(); got != 30*time.Minute {
		t.Fatalf("engineTimeout(30m,15m) = %v, want 30m", got)
	}
	// A zero serve.turn_timeout keeps its 5m floor (white-box: the floor
	// inside engineTimeout itself; NewHub would have filled 10m), and the
	// window ceiling still applies on top of it.
	bareHub := &Hub{cfg: ServeConfig{}, ap: NewApprovalHub(1 * time.Minute)}
	if got := bareHub.engineTimeout(); got != 6*time.Minute {
		t.Fatalf("bare engineTimeout(0,1m) = %v, want 6m", got)
	}
}

// deadlineCapturingProvider records the deadline of the context its
// completion call ran under — the engine context for a live turn.
type deadlineCapturingProvider struct {
	mu       sync.Mutex
	deadline time.Time
}

func (p *deadlineCapturingProvider) record(ctx context.Context) {
	d, _ := ctx.Deadline()
	p.mu.Lock()
	p.deadline = d
	p.mu.Unlock()
}

func (p *deadlineCapturingProvider) last() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deadline
}

func (p *deadlineCapturingProvider) Name() string { return "stub" }

func (p *deadlineCapturingProvider) Capabilities(context.Context) (router.Caps, error) {
	return router.Caps{ContextLength: 100000, Source: "stub"}, nil
}

func (p *deadlineCapturingProvider) Complete(ctx context.Context, _ []router.Message, _ router.Options) (*router.Completion, error) {
	p.record(ctx)
	return &router.Completion{Text: "v19 reply", Model: "stub"}, nil
}

func (p *deadlineCapturingProvider) CompleteStream(ctx context.Context, msgs []router.Message, opts router.Options, onDelta func(string) error) (*router.Completion, error) {
	return p.Complete(ctx, msgs, opts)
}

func TestV19_HeadlessTurnEngineDeadlineFollowsWindow(t *testing.T) {
	dir := t.TempDir()
	if _, err := penatus.CreateSession(dir, "main", "main"); err != nil {
		t.Fatal(err)
	}
	p := &deadlineCapturingProvider{}
	rt := router.NewRouter(router.Profile{Chain: []router.Target{{Provider: p}}})
	rt.SetProfile("compact", router.Profile{Chain: []router.Target{{Provider: p}}})

	// serve.turn_timeout 10s, approval window 15m: the engine deadline of
	// a real headless turn must reach at least 15m + 5m slack.
	hub := NewHub(ServeConfig{TurnTimeout: 10 * time.Second}, dir, 1000, 80, nil, rt, NewApprovalHub(15*time.Minute))
	if err := hub.RunHeadlessTurn(context.Background(), "main", "v19 turn", "telegram", 0, nil); err != nil {
		t.Fatalf("RunHeadlessTurn: %v", err)
	}
	dl := p.last()
	if dl.IsZero() {
		t.Fatal("provider never observed an engine deadline")
	}
	if left := time.Until(dl); left < 19*time.Minute {
		t.Fatalf("engine deadline slack = %v, want >= 19m (15m window + 5m)", left)
	}
}

type auditWindowCall struct {
	old, new time.Duration
	via      string
	attr     CustosAttribution
}

func TestV19_ApprovalWindowAttributionControlPair(t *testing.T) {
	env := newSettingsTestEnv(t)
	url := env.ts.URL + "/v1/settings/approvals"

	door := &fakeAttrDeviceDoor{
		devices: map[string]DeviceCard{
			"phone-alpha": {DeviceID: "phone-alpha", DisplayName: "Alpha Phone"},
		},
		errByID: map[string]error{},
	}
	env.srv.SetDeviceDoor(door)

	calls := make(chan auditWindowCall, 4)
	env.srv.ApprovalWindowAudit = func(oldWindow, newWindow time.Duration, via string, attr CustosAttribution) {
		calls <- auditWindowCall{oldWindow, newWindow, via, attr}
	}

	devTok, err := env.store.CreateDeviceToken("dev-alpha", "phone-alpha", "Alpha Phone", "android", "1.0")
	if err != nil {
		t.Fatal(err)
	}

	// Device-bound credential: the change line names the device, from the
	// binding — the caller sends nothing but the number.
	out := captureStdlog(t, func() {
		code, body := approvalsRequest(t, http.MethodPut, url, devTok, `{"approval_timeout_seconds":900}`)
		if code != http.StatusOK {
			t.Fatalf("device PUT status = %d body=%s", code, body)
		}
	})
	if !strings.Contains(out, `approval_timeout changed 300s->900s via=device device_id=phone-alpha display_name="Alpha Phone"`) {
		t.Fatalf("device-bound journal line = %q", out)
	}
	select {
	case call := <-calls:
		if call.old != 5*time.Minute || call.new != 15*time.Minute || call.via != "device" {
			t.Fatalf("device audit call = %+v, want 5m/15m/device", call)
		}
		if call.attr.DeviceID != "phone-alpha" || call.attr.DisplayName != "Alpha Phone" {
			t.Fatalf("device audit attribution = %+v", call.attr)
		}
	default:
		t.Fatal("approval-window audit hook never fired")
	}

	// Plain credential: the same route yields a bare via=web line with no
	// device fields at all — the control half of the pair.
	out2 := captureStdlog(t, func() {
		code, body := approvalsRequest(t, http.MethodPut, url, env.webTok, `{"approval_timeout_seconds":600}`)
		if code != http.StatusOK {
			t.Fatalf("web PUT status = %d body=%s", code, body)
		}
	})
	if !strings.Contains(out2, "approval_timeout changed 900s->600s via=web") {
		t.Fatalf("web journal line = %q", out2)
	}
	if strings.Contains(out2, "device_id=") {
		t.Fatalf("web line must not carry device fields: %q", out2)
	}
	select {
	case call := <-calls:
		if call.via != "web" || call.attr.DeviceID != "" || call.attr.DisplayName != "" {
			t.Fatalf("web audit call = %+v, want via=web with empty device fields", call)
		}
	default:
		t.Fatal("approval-window audit hook never fired for web")
	}
}

// A credential with a device binding whose device row is gone keeps the
// id with an empty display name (v18 empty-not-fabricated doctrine).
func TestV19_ApprovalWindowAttributionForgottenDevice(t *testing.T) {
	env := newSettingsTestEnv(t)
	door := &fakeAttrDeviceDoor{
		devices: map[string]DeviceCard{
			"phone-gone": {DeviceID: "phone-gone", DisplayName: "Ghost Phone"},
		},
		errByID: map[string]error{},
	}
	env.srv.SetDeviceDoor(door)
	tok, err := env.store.CreateDeviceToken("dev-gone", "phone-gone", "Ghost Phone", "android", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := door.Forget("phone-gone"); err != nil {
		t.Fatal(err)
	}

	out := captureStdlog(t, func() {
		code, body := approvalsRequest(t, http.MethodPut, env.ts.URL+"/v1/settings/approvals", tok, `{"approval_timeout_seconds":120}`)
		if code != http.StatusOK {
			t.Fatalf("PUT status = %d body=%s", code, body)
		}
	})
	if !strings.Contains(out, `approval_timeout changed 300s->120s via=device device_id=phone-gone display_name=""`) {
		t.Fatalf("forgotten-device journal line = %q", out)
	}
}
