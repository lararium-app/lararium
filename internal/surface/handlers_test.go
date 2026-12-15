package surface

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeSessionSource struct {
	sessions  []SessionInfo
	events    []json.RawMessage
	inFlight  bool
	listErr   error
	createErr error
	eventsErr error
	deleteErr error
	deleted   []string
}

func (f *fakeSessionSource) List() ([]SessionInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.sessions, nil
}

func (f *fakeSessionSource) Create(title, modelPin string) (SessionInfo, error) {
	if f.createErr != nil {
		return SessionInfo{}, f.createErr
	}
	return SessionInfo{ID: "s_NEWSESSIONID1234567890", Title: &title, ModelPin: &modelPin}, nil
}

func (f *fakeSessionSource) Delete(id string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeSessionSource) Events(id string, afterSeq int64, limit int) ([]json.RawMessage, bool, error) {
	if f.eventsErr != nil {
		return nil, false, f.eventsErr
	}

	var result []json.RawMessage
	for _, evt := range f.events {
		var e map[string]any
		if err := json.Unmarshal(evt, &e); err != nil {
			continue
		}
		if seq, ok := e["seq"].(float64); ok {
			if int64(seq) <= afterSeq {
				continue
			}
		}
		if len(result) >= limit {
			break
		}
		result = append(result, evt)
	}

	return result, f.inFlight, nil
}

type fakeHub struct {
	inFlight map[string]bool
	cancel   map[string]bool
	// turnIDs seeds the #345 cancel scope test: CancelTurn matches only
	// against the seeded id for that session.
	turnIDs map[string]string
}

func (f *fakeHub) InFlight(id string) bool {
	return f.inFlight[id]
}

func (f *fakeHub) Cancel(id string) bool {
	if f.cancel[id] {
		delete(f.cancel, id)
		return true
	}
	return false
}

// CancelTurn mirrors the real hub's #345 scope rule: a non-empty turnID
// cancels only a matching turn. The fake keys cancellation by session
// only, so it treats any non-empty turnID as "no match" unless the test
// seeds turnIDs[id].
func (f *fakeHub) CancelTurn(id, turnID string, _ CancelOrigin) bool {
	if turnID != "" && f.turnIDs[id] != turnID {
		return false
	}
	return f.Cancel(id)
}

func (f *fakeHub) Shutdown() {}

func TestHealthHandler(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	srv := &Server{Store: store, Sessions: &fakeSessionSource{}, Hub: &fakeHub{}}

	req := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	w := httptest.NewRecorder()
	srv.healthHandler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}

	var resp map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	ok, _ := resp["ok"].(bool)
	if !ok {
		t.Errorf("ok = false, want true")
	}
	if resp["version"] == nil {
		t.Errorf("version missing")
	}
}

func TestListSessionsHandler(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	sessions := &fakeSessionSource{
		sessions: []SessionInfo{
			{ID: "s_AAAAAAAAAAAAAAAAAAAAAAAAAA", Created: "2024-01-01T00:00:00Z", Kind: "side"},
			{ID: "main", Created: "2024-01-01T00:00:00Z", Kind: "main"},
		},
	}
	srv := &Server{Store: store, Sessions: sessions, Hub: &fakeHub{}}

	req := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	w := httptest.NewRecorder()
	srv.listSessionsHandler(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", w.Code, http.StatusOK)
	}

	var resp []SessionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp) != 2 {
		t.Errorf("len = %d, want 2", len(resp))
	}
}

func TestCreateSessionHandler(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	sessions := &fakeSessionSource{}
	// model_pin is validated offline against the catalog (S-MOD-1a), so the
	// server needs a catalog that knows the pinned ref.
	srv := &Server{Store: store, Sessions: sessions, Hub: &fakeHub{}, Models: &fakeCatalog{
		resp: ModelsResponse{Models: []ModelEntry{{Ref: "model-1", Status: "online"}}},
	}}

	body := `{"title":"Test","model_pin":"model-1"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(body))
	w := httptest.NewRecorder()
	srv.createSessionHandler(w, req)

	if w.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", w.Code, http.StatusCreated)
	}

	var resp SessionInfo
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.ID == "" {
		t.Errorf("empty ID")
	}
}

func TestEventsHandler(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	events := []json.RawMessage{
		json.RawMessage(`{"seq":1,"t":"user"}`),
		json.RawMessage(`{"seq":2,"t":"assistant"}`),
	}
	sessions := &fakeSessionSource{events: events, inFlight: true}
	srv := &Server{Store: store, Sessions: sessions, Hub: &fakeHub{}}

	tests := []struct {
		name       string
		query      string
		wantStatus int
		wantEvents int
		wantFlight bool
	}{
		{"default", "", http.StatusOK, 2, true},
		{"after_seq", "?after_seq=1", http.StatusOK, 1, true},
		{"limit clamp", "?limit=5000", http.StatusOK, 2, true}, // capped at 1000, we only have 2
		{"limit zero", "?limit=0", http.StatusBadRequest, 0, false},
		{"limit negative", "?limit=-1", http.StatusBadRequest, 0, false},
		{"limit garbage", "?limit=abc", http.StatusBadRequest, 0, false},
		{"after_seq negative", "?after_seq=-1", http.StatusBadRequest, 0, false},
		{"after_seq garbage", "?after_seq=abc", http.StatusBadRequest, 0, false},
		{"invalid id", "/v1/sessions/invalid/events", http.StatusNotFound, 0, false},
	}

	validSessionID := "s_ABCDEFGHIJKLMNOPQRSTUVWXYZ" // 26 uppercase chars

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := "/v1/sessions/" + validSessionID + "/events" + tc.query
			if tc.name == "invalid id" {
				path = tc.query
			}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			w := httptest.NewRecorder()
			srv.eventsHandler(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusOK {
				var resp map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				evts, _ := resp["events"].([]any)
				if len(evts) != tc.wantEvents {
					t.Errorf("events len = %d, want %d", len(evts), tc.wantEvents)
				}
				if resp["in_flight"] != tc.wantFlight {
					t.Errorf("in_flight = %v, want %v", resp["in_flight"], tc.wantFlight)
				}
			}
		})
	}
}

func TestCancelHandler(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	validSessionID := "s_ABCDEFGHIJKLMNOPQRSTUVWXYZ"

	tests := []struct {
		name       string
		hub        *fakeHub
		wantStatus int
	}{
		{"in flight true", &fakeHub{inFlight: map[string]bool{validSessionID: true}, cancel: map[string]bool{validSessionID: true}}, http.StatusOK},
		{"in flight false", &fakeHub{inFlight: map[string]bool{validSessionID: false}, cancel: map[string]bool{}}, http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{Store: store, Sessions: &fakeSessionSource{}, Hub: tc.hub}
			req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+validSessionID+"/cancel", nil)
			w := httptest.NewRecorder()
			srv.cancelHandler(w, req)

			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusOK {
				var resp map[string]bool
				if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal: %v", err)
				}
				if !resp["cancelled"] {
					t.Errorf("cancelled = false, want true")
				}
			}
		})
	}
}

func TestBodyLimitMiddleware(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	srv := &Server{Store: store, Sessions: &fakeSessionSource{}, Hub: &fakeHub{}}

	mux := http.NewServeMux()
	// Use createSessionHandler which reads the request body
	mux.HandleFunc("/v1/sessions", srv.createSessionHandler)

	// Apply middleware to all routes like the server does
	wrappedMux := bodyLimitMiddleware(mux)

	body := strings.Repeat("x", 1<<20+1) // 1 MiB + 1
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer lar1_valid")
	w := httptest.NewRecorder()
	wrappedMux.ServeHTTP(w, req)

	t.Logf("Response code: %d, body: %s", w.Code, w.Body.String())

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want %d (413)", w.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestDeleteSessionRoute(t *testing.T) {
	const id = "s_AAAAAAAAAAAAAAAAAAAAAAAAAA" // 28 chars total: prefix + 26
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")

	t.Run("success 204", func(t *testing.T) {
		sessions := &fakeSessionSource{}
		srv := &Server{Store: store, Sessions: sessions, Hub: &fakeHub{}}
		req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+id, nil)
		w := httptest.NewRecorder()
		srv.dispatchSession(w, req)
		if w.Code != http.StatusNoContent {
			t.Errorf("status = %d, want %d", w.Code, http.StatusNoContent)
		}
		if len(sessions.deleted) != 1 || sessions.deleted[0] != id {
			t.Errorf("deleted = %v, want [%s]", sessions.deleted, id)
		}
	})

	t.Run("busy 409", func(t *testing.T) {
		sessions := &fakeSessionSource{}
		srv := &Server{Store: store, Sessions: sessions, Hub: &fakeHub{inFlight: map[string]bool{id: true}}}
		req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+id, nil)
		w := httptest.NewRecorder()
		srv.dispatchSession(w, req)
		if w.Code != http.StatusConflict {
			t.Errorf("status = %d, want %d", w.Code, http.StatusConflict)
		}
		if len(sessions.deleted) != 0 {
			t.Errorf("busy session must not be deleted: %v", sessions.deleted)
		}
	})

	t.Run("unknown 404", func(t *testing.T) {
		srv := &Server{Store: store, Sessions: &fakeSessionSource{deleteErr: ErrNoSession}, Hub: &fakeHub{}}
		req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+id, nil)
		w := httptest.NewRecorder()
		srv.dispatchSession(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
		}
	})

	t.Run("protected 403", func(t *testing.T) {
		srv := &Server{Store: store, Sessions: &fakeSessionSource{deleteErr: ErrProtectedSession}, Hub: &fakeHub{}}
		req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/"+id, nil)
		w := httptest.NewRecorder()
		srv.dispatchSession(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("status = %d, want %d", w.Code, http.StatusForbidden)
		}
	})

	t.Run("malformed id 404", func(t *testing.T) {
		srv := &Server{Store: store, Sessions: &fakeSessionSource{}, Hub: &fakeHub{}}
		req := httptest.NewRequest(http.MethodDelete, "/v1/sessions/not-an-id", nil)
		w := httptest.NewRecorder()
		srv.dispatchSession(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want %d", w.Code, http.StatusNotFound)
		}
	})
}

// TestCancelHandlerTurnScope (#345): POST /cancel accepts an optional
// {"turn_id"}. A mismatch answers the same 404 as "nothing running" and
// leaves the running turn untouched; an absent/empty turn_id (old
// clients) keeps the legacy session-scoped cancel.
func TestCancelHandlerTurnScope(t *testing.T) {
	store, _ := OpenTokenStore(t.TempDir() + "/tokens.json")
	newSrv := func() *Server {
		return &Server{Store: store, Sessions: &fakeSessionSource{}, Hub: &fakeHub{
			inFlight: map[string]bool{"main": true},
			cancel:   map[string]bool{"main": true},
			turnIDs:  map[string]string{"main": "t_real"},
		}}
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/main/cancel", strings.NewReader(`{"turn_id":"t_stale"}`))
	w := httptest.NewRecorder()
	newSrv().cancelHandler(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("mismatched turn_id: code = %d, want 404", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/sessions/main/cancel", strings.NewReader(`{"turn_id":"t_real"}`))
	w = httptest.NewRecorder()
	newSrv().cancelHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("matching turn_id: code = %d, want 200", w.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/sessions/main/cancel", strings.NewReader(`{}`))
	w = httptest.NewRecorder()
	newSrv().cancelHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy empty body: code = %d, want 200", w.Code)
	}
}

func TestHealthHandler_Name(t *testing.T) {
	tests := []struct {
		name     string
		hearth   string
		hostname func() (string, error)
		want     string
	}{
		{"configured", "workshop", nil, "workshop"},
		{"hostname label", "", func() (string, error) { return "MyHost.local", nil }, "MyHost"},
		{"hostname error", "", func() (string, error) { return "", errors.New("boom") }, "hearth"},
		{"escaped", "Rig \"7\"\nline", nil, "Rig \"7\"\nline"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.hostname != nil {
				orig := osHostname
				defer func() { osHostname = orig }()
				osHostname = tc.hostname
			}
			srv := &Server{HearthName: tc.hearth}
			w := httptest.NewRecorder()
			srv.healthHandler(w, httptest.NewRequest(http.MethodGet, "/v1/health", nil))

			var resp map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal %q: %v", w.Body.String(), err)
			}
			if ok, _ := resp["ok"].(bool); !ok {
				t.Errorf("ok = false, want true")
			}
			if resp["version"] != "1.0.0-beta12" {
				t.Errorf("version = %v, want 1.0.0-beta12", resp["version"])
			}
			if resp["name"] != tc.want {
				t.Errorf("name = %q, want %q", resp["name"], tc.want)
			}
		})
	}
}
