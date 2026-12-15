package surface

// Runtime approval-window setting (CUSTOS-SPEC amendment v19, issue #371):
// the approval window is owner-adjustable over REST, clamped to a closed
// range, persisted atomically under the hearth home, and applies to cards
// minted after the change. In-flight cards keep the deadline they were
// minted with — no re-arming, no silent extension.

import (
	"encoding/json"
	"errors"
	stdlog "log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// approvalWindowMinSeconds and approvalWindowMaxSeconds are the closed
	// clamp bounds of amendment v19: 1 minute to 60 minutes.
	approvalWindowMinSeconds = 60
	approvalWindowMaxSeconds = 3600

	// defaultApprovalWindow is the boot default when neither the persisted
	// setting nor serve.approval_timeout names a window (mirrors the 5 m
	// default ServeConfig.Normalize fills).
	defaultApprovalWindow = 5 * time.Minute

	// settingsFileName is the runtime-settings file inside the hearth home.
	settingsFileName = "settings.json"
)

// AuditKindApprovalTimeoutChanged is the custody audit kind written for
// each accepted approval-window change (CUSTOS-SPEC amendment v19): reason
// carries old→new seconds, actor stays "surface", and via/device_id follow
// the v18 credential-binding rule.
const AuditKindApprovalTimeoutChanged = "approval_timeout_changed"

// SettingsStore is the persisted runtime-setting overlay under the hearth
// home (settings.json): JSON, file mode 0600, written atomically with the
// tokens.go temp-file/fsync/rename pattern, re-read on every read so a
// change is visible immediately and survives restart.
type SettingsStore struct {
	path string
	mu   sync.Mutex
}

// persistedSettings is the on-disk shape. Unknown future keys are ignored
// by the decoder, so additive fields cannot break an older reader.
type persistedSettings struct {
	ApprovalTimeoutSeconds int64  `json:"approval_timeout_seconds,omitempty"`
	UpdatedAt              string `json:"updated_at,omitempty"`
}

// OpenSettingsStore prepares the runtime-settings overlay at path (an
// existing file is honored as-is; absence is not an error — the store
// starts empty and the config/default tiers answer).
func OpenSettingsStore(path string) *SettingsStore {
	return &SettingsStore{path: path}
}

// Path returns the file path the store persists to.
func (st *SettingsStore) Path() string { return st.path }

// ApprovalTimeout returns the persisted approval window and whether one is
// set. A missing or unreadable file reports unset (the caller falls to the
// config/default tier); a malformed file is logged, never trusted.
func (st *SettingsStore) ApprovalTimeout() (time.Duration, bool) {
	if st == nil {
		return 0, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	ps, ok, err := st.readLocked()
	if err != nil {
		// #nosec G706 -- path is operator-configured, not request data.
		stdlog.Printf("surface: settings file unreadable (%s): %v", filepath.Base(st.path), err)
		return 0, false
	}
	if !ok || ps.ApprovalTimeoutSeconds <= 0 {
		return 0, false
	}
	return time.Duration(ps.ApprovalTimeoutSeconds) * time.Second, true
}

// SetApprovalTimeout persists the window (seconds resolution) atomically:
// temp file in the same directory, fsync, chmod 0600, rename.
func (st *SettingsStore) SetApprovalTimeout(d time.Duration) error {
	if st == nil {
		return errors.New("settings store unavailable")
	}
	if d < approvalWindowMinSeconds*time.Second || d > approvalWindowMaxSeconds*time.Second {
		return errors.New("approval window outside the closed clamp bounds")
	}
	st.mu.Lock()
	defer st.mu.Unlock()

	ps := persistedSettings{
		ApprovalTimeoutSeconds: int64(d / time.Second),
		UpdatedAt:              time.Now().UTC().Format(time.RFC3339),
	}
	data, err := json.Marshal(ps)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(st.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(st.path), "settings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpName, st.path)
}

// readLocked loads the file. ok=false means no settings file exists.
// Callers hold st.mu.
func (st *SettingsStore) readLocked() (persistedSettings, bool, error) {
	var ps persistedSettings
	data, err := os.ReadFile(st.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ps, false, nil
		}
		return ps, false, err
	}
	if len(data) == 0 {
		return ps, false, nil
	}
	if err := json.Unmarshal(data, &ps); err != nil {
		return ps, false, err
	}
	return ps, true, nil
}

// EffectiveApprovalTimeout resolves the boot seed in amendment v19's
// precedence order: persisted runtime value > serve.approval_timeout seed
// > 5-minute default.
func EffectiveApprovalTimeout(st *SettingsStore, cfg ServeConfig) time.Duration {
	if d, ok := st.ApprovalTimeout(); ok {
		return d
	}
	if cfg.ApprovalTimeout > 0 {
		return cfg.ApprovalTimeout
	}
	return defaultApprovalWindow
}

// approvalsSettingsView is the frozen response shape of the
// /v1/settings/approvals pair (issue #371).
type approvalsSettingsView struct {
	ApprovalTimeoutSeconds int64  `json:"approval_timeout_seconds"`
	Min                    int    `json:"min"`
	Max                    int    `json:"max"`
	Source                 string `json:"source"`
}

// settingsSource* are the source labels of the approvals settings view.
const (
	settingsSourcePersisted = "persisted"
	settingsSourceConfig    = "config"
	settingsSourceDefault   = "default"
)

// approvalWindowView reports the effective window in whole seconds and
// which tier of the v19 precedence it came from.
func (s *Server) approvalWindowView() (int64, string) {
	if d, ok := s.Settings.ApprovalTimeout(); ok {
		return int64(d / time.Second), settingsSourcePersisted
	}
	if s.Cfg.ApprovalTimeoutExplicit() {
		return int64(s.Cfg.ApprovalTimeout / time.Second), settingsSourceConfig
	}
	d := s.Cfg.ApprovalTimeout
	if d <= 0 {
		d = defaultApprovalWindow
	}
	return int64(d / time.Second), settingsSourceDefault
}

// settingsApprovalsHandler serves the /v1/settings/approvals pair behind
// BearerAuth (any valid credential; the change line attributes by the
// credential binding, never by caller text).
func (s *Server) settingsApprovalsHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		secs, source := s.approvalWindowView()
		writeJSONAny(w, http.StatusOK, approvalsSettingsView{
			ApprovalTimeoutSeconds: secs,
			Min:                    approvalWindowMinSeconds,
			Max:                    approvalWindowMaxSeconds,
			Source:                 source,
		})
	case http.MethodPut:
		s.putApprovalWindow(w, r)
	default:
		s.error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// putApprovalWindow validates, persists, and applies an approval-window
// change. Out-of-range values are refused with the clamp echoed; the
// effective value only moves once the write has landed.
func (s *Server) putApprovalWindow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ApprovalTimeoutSeconds *int64 `json:"approval_timeout_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.ApprovalTimeoutSeconds == nil {
		s.error(w, "approval_timeout_seconds is required", http.StatusBadRequest)
		return
	}
	n := *req.ApprovalTimeoutSeconds
	if n < approvalWindowMinSeconds || n > approvalWindowMaxSeconds {
		writeJSONAny(w, http.StatusBadRequest, map[string]any{
			"error": "approval_timeout_seconds out of range",
			"min":   approvalWindowMinSeconds,
			"max":   approvalWindowMaxSeconds,
		})
		return
	}
	if s.Settings == nil {
		s.error(w, "settings unavailable", http.StatusServiceUnavailable)
		return
	}

	newWindow := time.Duration(n) * time.Second
	oldSecs, _ := s.approvalWindowView()
	oldWindow := time.Duration(oldSecs) * time.Second

	if err := s.Settings.SetApprovalTimeout(newWindow); err != nil {
		stdlog.Printf("surface: approval window persist failed: %v", err)
		s.error(w, "settings write failed", http.StatusInternalServerError)
		return
	}
	s.custosMu.RLock()
	hub := s.approvals
	s.custosMu.RUnlock()
	if hub != nil {
		hub.SetApprovalTimeout(newWindow)
	}

	// Attribution derives from the credential binding exactly like v18:
	// only a credential the daemon minted for a paired device names a
	// device; everything else is the web channel, and device fields are
	// forbidden on a web line.
	via := viaForKind(callerKindFrom(r.Context()))
	deviceID := ""
	if via == viaDevice {
		deviceID = callerDeviceIDFrom(r.Context())
	}
	attr := s.resolveAttribution(deviceID, "")
	logApprovalWindowChange(oldWindow, newWindow, via, attr)
	if s.ApprovalWindowAudit != nil {
		s.ApprovalWindowAudit(oldWindow, newWindow, via, attr)
	}

	writeJSONAny(w, http.StatusOK, approvalsSettingsView{
		ApprovalTimeoutSeconds: n,
		Min:                    approvalWindowMinSeconds,
		Max:                    approvalWindowMaxSeconds,
		Source:                 settingsSourcePersisted,
	})
}

// logApprovalWindowChange gives every accepted approval-window change one
// journal line in the logResolution house style. Device fields appear only
// when the acting credential is device-bound (v18 rule); plain credentials
// get the bare via=web line. All text fields are sanitized — display_name
// is an asserted label, never trusted raw into the log.
func logApprovalWindowChange(oldWindow, newWindow time.Duration, via string, attr CustosAttribution) {
	if via == "" {
		via = viaWeb
	}
	viaLabel := logSanitize(via)
	if attr.DeviceID != "" {
		// #nosec G706 -- viaLabel and both attribution fields are logSanitize'd here; the windows are formatted integers.
		stdlog.Printf("approval_timeout changed %ds->%ds via=%s device_id=%s display_name=%q",
			int(oldWindow/time.Second), int(newWindow/time.Second), viaLabel,
			logSanitize(attr.DeviceID), logSanitize(attr.DisplayName))
		return
	}
	// #nosec G706 -- viaLabel is logSanitize'd above; the windows are formatted integers.
	stdlog.Printf("approval_timeout changed %ds->%ds via=%s", int(oldWindow/time.Second), int(newWindow/time.Second), viaLabel)
}
