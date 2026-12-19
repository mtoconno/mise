package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/cook"
	"github.com/mtoconno/mise/internal/store"
	"github.com/mtoconno/mise/internal/telemetry"
)

func newTestHandler(t *testing.T, token string) (http.Handler, *cook.Manager) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mise.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	m, err := cook.New(context.Background(), cook.Config{Store: st, SourceName: "bridge"})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	ws := &Server{M: m, Store: st, IngestToken: token}
	return ws.Handler(), m
}

func doReq(t *testing.T, h http.Handler, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, "http://mise.local"+target, r)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSecurityHeadersAndIndexPitStep(t *testing.T) {
	h, _ := newTestHandler(t, "secret")
	rec := doReq(t, h, http.MethodGet, "/", "", nil)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if !strings.Contains(rec.Body.String(), `id="f-pit" name="pit_f" type="number" step="1" required`) {
		t.Errorf("index.html #f-pit should use step=\"1\" so Celsius values validate")
	}
}

func TestCSRFProtectionBlocksCrossOriginMutations(t *testing.T) {
	h, _ := newTestHandler(t, "secret")

	// Cross-origin via Origin header.
	rec := doReq(t, h, http.MethodPost, "/api/cooks",
		`{"meat":"brisket","weight_lb":10,"target_f":203,"pit_f":250}`,
		map[string]string{
			"Content-Type": "text/plain",
			"Origin":       "https://evil.example",
		})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin Origin POST /api/cooks = %d, want 403", rec.Code)
	}

	// Cross-origin via Sec-Fetch-Site header.
	rec = doReq(t, h, http.MethodPost, "/api/cook/wrap", "",
		map[string]string{"Sec-Fetch-Site": "cross-site"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site POST /api/cook/wrap = %d, want 403", rec.Code)
	}

	// Same-origin request is allowed.
	rec = doReq(t, h, http.MethodPost, "/api/cooks",
		`{"meat":"brisket","weight_lb":10,"target_f":203,"pit_f":250}`,
		map[string]string{
			"Content-Type":   "application/json",
			"Sec-Fetch-Site": "same-origin",
		})
	if rec.Code != http.StatusOK {
		t.Fatalf("same-origin POST /api/cooks = %d, want 200", rec.Code)
	}
}

func TestIngestAuthAndTimestampValidation(t *testing.T) {
	// Disabled when token is empty.
	disabledH, _ := newTestHandler(t, "")
	rec := doReq(t, disabledH, http.MethodPost, "/api/ingest", "[]",
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ingest with empty server token = %d, want 403", rec.Code)
	}

	const tok = "test-ingest-token"
	h, m := newTestHandler(t, tok)

	// Raw token without "Bearer " prefix must be rejected.
	rec = doReq(t, h, http.MethodPost, "/api/ingest", "[]",
		map[string]string{"Content-Type": "application/json", "Authorization": tok})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("raw token without Bearer prefix = %d, want 401", rec.Code)
	}

	// Wrong bearer token must be rejected.
	rec = doReq(t, h, http.MethodPost, "/api/ingest", "[]",
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer wrong"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer token = %d, want 401", rec.Code)
	}

	// Batch containing a far-future reading is rejected atomically (first reading not ingested).
	now := time.Now().UTC()
	badBatch, _ := json.Marshal([]telemetry.Reading{
		{Time: now, Probe: &telemetry.Probe{Serial: "P1", CoreF: 145, SurfaceF: 160, AmbientF: 250}},
		{Time: now.Add(time.Hour), Probe: &telemetry.Probe{Serial: "P1", CoreF: 150, SurfaceF: 165, AmbientF: 250}},
	})
	rec = doReq(t, h, http.MethodPost, "/api/ingest", string(badBatch),
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + tok})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("future-timestamp batch = %d, want 400", rec.Code)
	}
	if m.State().Current.MeatF != nil {
		t.Fatalf("rejected batch should not partially ingest, got MeatF=%v", *m.State().Current.MeatF)
	}

	// Valid bearer-authenticated request succeeds (even with Origin header via bypass pattern).
	goodBatch, _ := json.Marshal([]telemetry.Reading{
		{Time: now, Probe: &telemetry.Probe{Serial: "P1", CoreF: 152, SurfaceF: 170, AmbientF: 250}},
	})
	rec = doReq(t, h, http.MethodPost, "/api/ingest", string(goodBatch),
		map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + tok,
			"Origin":        "https://bridge.example",
		})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid ingest = %d, want 204", rec.Code)
	}
	if got := m.State().Current.MeatF; got == nil || *got != 152 {
		t.Fatalf("ingested MeatF = %v, want 152", got)
	}
}

func TestCookLifecycleHTTP(t *testing.T) {
	h, _ := newTestHandler(t, "tok")

	postJSON := func(path string, payload any) *httptest.ResponseRecorder {
		var body string
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = string(b)
		}
		return doReq(t, h, http.MethodPost, path, body, map[string]string{"Content-Type": "application/json"})
	}

	if rec := postJSON("/api/cooks", map[string]any{"meat": "tri_tip", "weight_lb": 2.5, "target_f": 135, "pit_f": 225}); rec.Code != http.StatusOK {
		t.Fatalf("start cook = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/api/cook/wrap", nil); rec.Code != http.StatusOK {
		t.Fatalf("wrap = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/api/cook/spritz", nil); rec.Code != http.StatusOK {
		t.Fatalf("spritz = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, http.MethodDelete, "/api/cook/spritz", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("undo spritz = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := postJSON("/api/cook/finish", map[string]any{"discard": false}); rec.Code != http.StatusOK {
		t.Fatalf("finish = %d: %s", rec.Code, rec.Body.String())
	}

	rec := doReq(t, h, http.MethodGet, "/api/cooks", "", nil)
	var list []cookSummary
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&list); err != nil {
		t.Fatalf("decode cooks: %v", err)
	}
	if len(list) != 1 || list[0].Status != store.StatusCompleted || list[0].WrappedAt == nil {
		t.Fatalf("unexpected history list: %+v", list)
	}
}
