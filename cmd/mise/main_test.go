package main

import (
	"bytes"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/store"
)

func TestBasicAuth(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := basicAuth(ok, "s3cret")
	cases := []struct {
		path, pw string
		set      bool
		want     int
	}{
		{"/", "", false, http.StatusUnauthorized},
		{"/", "wrong", true, http.StatusUnauthorized},
		{"/", "s3cre", true, http.StatusUnauthorized}, // prefix
		{"/", "s3cret", true, http.StatusOK},
		{"/api/state", "s3cret", true, http.StatusOK},
		{"/healthz", "", false, http.StatusOK},    // health checks are exempt
		{"/api/ingest", "", false, http.StatusOK}, // has its own token
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, c.path, nil)
		if c.set {
			r.SetBasicAuth("anyone", c.pw)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s with %q: got %d, want %d", c.path, c.pw, w.Code, c.want)
		}
	}
}

func TestBridgeDropsOnlyPermanentRejections(t *testing.T) {
	for code, want := range map[int]bool{
		http.StatusBadRequest:            true,
		http.StatusUnauthorized:          true,
		http.StatusForbidden:             true,
		http.StatusRequestEntityTooLarge: true,
		http.StatusTooManyRequests:       false,
		http.StatusRequestTimeout:        false,
		http.StatusInternalServerError:   false,
		http.StatusBadGateway:            false,
	} {
		if got := rejectedForGood(code); got != want {
			t.Errorf("status %d: drop=%v, want %v", code, got, want)
		}
	}
}

func TestPortOf(t *testing.T) {
	for in, want := range map[string]string{":8080": ":8080", "127.0.0.1:9000": ":9000", "[::1]:7000": ":7000", "": ""} {
		if got := portOf(in); got != want {
			t.Errorf("portOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCalibrationRows(t *testing.T) {
	start := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC)
	done := start.Add(10 * time.Hour)
	c := store.Cook{ID: 1, Meat: "brisket", StartedAt: start, TargetReachedAt: &done}
	// At 50% (5 h in, 5 h left) the estimate said 6 h, range 4-7 h: +20%, inside.
	// At 75% (2.5 h left) it said 1 h, range 0.5-1.5 h: -60%, outside.
	ps := []store.Prediction{
		{T: start.Add(5*time.Hour + 3*time.Minute), RemainingS: 6 * 3600, P10S: 4 * 3600, P90S: 7 * 3600},
		{T: start.Add(7*time.Hour + 30*time.Minute), RemainingS: 3600, P10S: 1800, P90S: 5400},
	}
	rows := calibrationRows([]store.Cook{c}, map[int64][]store.Prediction{1: ps})
	if len(rows) != 2 {
		t.Fatalf("want rows at 50%% and 75%% only (none near 25%% or 90%%), got %d", len(rows))
	}
	if r := rows[0]; r.frac != 0.5 || math.Abs(r.errPct-20) > 2 || !r.inside {
		t.Errorf("50%%: %+v", r)
	}
	if r := rows[1]; r.frac != 0.75 || math.Abs(r.errPct+60) > 1 || r.inside {
		t.Errorf("75%%: %+v", r)
	}
	var buf bytes.Buffer
	writeCalibration(&buf, []store.Cook{c}, map[int64][]store.Prediction{1: ps})
	if out := buf.String(); !strings.Contains(out, "1 of 1 (100%)") || !strings.Contains(out, "0 of 1 (0%)") {
		t.Errorf("summary missing coverage:\n%s", buf.String())
	}
}
