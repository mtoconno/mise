package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
