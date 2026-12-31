// Package web serves the dashboard and its JSON API.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mtoconno/mise/internal/cook"
	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/store"
	"github.com/mtoconno/mise/internal/telemetry"
)

//go:embed static
var static embed.FS

// Server is the HTTP server.
type Server struct {
	M           *cook.Manager
	Store       *store.Store
	IngestToken string // required for POST /api/ingest; empty disables ingest
	Log         *slog.Logger

	closeOnce sync.Once
	closing   chan struct{}
	scores    sync.Map // finished cook id -> *estimator.Accuracy (see summariseScored)
}

// Close ends open event streams so http.Server.Shutdown doesn't wait on them.
// Register it with http.Server.RegisterOnShutdown.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		if s.closing == nil {
			s.closing = make(chan struct{})
		}
		close(s.closing)
	})
}

// Handler builds the HTTP handler.
func (s *Server) Handler() http.Handler {
	if s.closing == nil {
		s.closing = make(chan struct{})
	}
	mux := http.NewServeMux()
	sub, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServerFS(sub))

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.M.State()) })
	mux.HandleFunc("GET /api/series", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.M.Series()) })
	mux.HandleFunc("GET /api/predictions", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, s.M.Predictions()) })
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/meats", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, estimator.Presets()) })
	mux.HandleFunc("POST /api/plan", s.plan)

	mux.HandleFunc("POST /api/cooks", s.startCook)
	mux.HandleFunc("GET /api/cooks", s.listCooks)
	mux.HandleFunc("GET /api/cooks/{id}", s.getCook)
	mux.HandleFunc("GET /api/cooks/{id}/export.csv", s.exportCook)
	mux.HandleFunc("PATCH /api/cooks/{id}", s.patchCook)
	mux.HandleFunc("DELETE /api/cooks/{id}", s.deleteCook)
	mux.HandleFunc("POST /api/cook/wrap", s.wrap)
	mux.HandleFunc("POST /api/cook/carryover", s.carryover)
	mux.HandleFunc("POST /api/cook/spritz", s.spritz)
	mux.HandleFunc("DELETE /api/cook/spritz", s.undoSpritz)
	mux.HandleFunc("POST /api/cook/finish", s.finish)

	mux.HandleFunc("POST /api/ingest", s.ingest)

	cop := http.NewCrossOriginProtection()
	cop.AddInsecureBypassPattern("POST /api/ingest")
	return s.securityHeaders(s.logRequests(cop.Handler(mux)))
}

func (s *Server) securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		h.ServeHTTP(w, r)
	})
}

func (s *Server) logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if s.Log != nil && strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/api/events" && r.URL.Path != "/api/ingest" {
			s.Log.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start))
		}
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	return json.NewDecoder(r.Body).Decode(v)
}

// fail writes err with the status its kind calls for.
func fail(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, cook.ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, store.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, cook.ErrConflict):
		code = http.StatusConflict
	}
	writeErr(w, code, err)
}

func pathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no") // let reverse proxies stream
	ch, cancel := s.M.Subscribe()
	defer cancel()

	b, _ := json.Marshal(s.M.State())
	w.Write([]byte("event: state\ndata: " + string(b) + "\n\n"))
	fl.Flush()
	keep := time.NewTicker(25 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.closing:
			return
		case msg, ok := <-ch:
			if !ok {
				return // too far behind: the browser reconnects and reloads
			}
			if _, err := w.Write(msg); err != nil {
				return
			}
			fl.Flush()
		case <-keep.C:
			w.Write([]byte(": keepalive\n\n"))
			fl.Flush()
		}
	}
}

func (s *Server) plan(w http.ResponseWriter, r *http.Request) {
	var req cook.StartRequest
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	e, err := s.M.Plan(req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, e)
}

func (s *Server) startCook(w http.ResponseWriter, r *http.Request) {
	var req cook.StartRequest
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	c, err := s.M.StartCook(r.Context(), req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, c)
}

// cookSummary is a history row with accuracy figures.
type cookSummary struct {
	store.Cook
	ActualS    *float64 `json:"actual_s,omitempty"`
	PlanErrPct *float64 `json:"plan_err_pct,omitempty"`
	// Accuracy scores mise's and the Combustion probe's live predictions
	// against when the cook actually finished (finished cooks only).
	Accuracy *estimator.Accuracy `json:"accuracy,omitempty"`
}

// summariseScored is summarise plus the live-prediction scorecard, from the
// cook's recorded predictions. A finished cook's predictions don't change and
// its id is never used again, so each is scored once and remembered.
func (s *Server) summariseScored(ctx context.Context, c store.Cook) (cookSummary, error) {
	cs := summarise(c)
	if c.TargetReachedAt == nil {
		return cs, nil
	}
	finished := c.Status != store.StatusActive
	if finished {
		if a, ok := s.scores.Load(c.ID); ok {
			cs.Accuracy = a.(*estimator.Accuracy)
			return cs, nil
		}
	}
	preds, err := s.Store.Predictions(ctx, c.ID)
	if err != nil {
		return cs, err
	}
	cs.Accuracy = estimator.ScoreCook(store.Records(preds), *c.TargetReachedAt)
	if finished {
		s.scores.Store(c.ID, cs.Accuracy)
	}
	return cs, nil
}

func summarise(c store.Cook) cookSummary {
	cs := cookSummary{Cook: c}
	if c.TargetReachedAt != nil {
		a := c.TargetReachedAt.Sub(c.StartedAt).Seconds()
		cs.ActualS = &a
		if c.InitialEstimateS != nil && a > 0 {
			e := (*c.InitialEstimateS - a) / a * 100
			cs.PlanErrPct = &e
		}
	}
	return cs
}

func (s *Server) listCooks(w http.ResponseWriter, r *http.Request) {
	cooks, err := s.Store.ListCooks(r.Context(), 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	out := make([]cookSummary, 0, len(cooks))
	for _, c := range cooks {
		cs, err := s.summariseScored(r.Context(), c)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		out = append(out, cs)
	}
	writeJSON(w, out)
}

func (s *Server) getCook(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	c, err := s.Store.GetCook(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	rs, err := s.Store.Readings(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	ps, err := s.Store.Predictions(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	sp, err := s.Store.Events(r.Context(), id, store.EventSpritz)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Empty lists, not null, so clients can always iterate.
	if rs == nil {
		rs = []store.Reading{}
	}
	if ps == nil {
		ps = []store.Prediction{}
	}
	if sp == nil {
		sp = []time.Time{}
	}
	cs, err := s.summariseScored(r.Context(), *c)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, map[string]any{"cook": cs, "readings": rs, "predictions": ps, "spritzes": sp})
}

func (s *Server) patchCook(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req cook.CookEdit
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	c, err := s.M.UpdateCookInfo(r.Context(), id, req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, c)
}

func (s *Server) deleteCook(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.M.DeleteCook(r.Context(), id); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) wrap(w http.ResponseWriter, r *http.Request) {
	if err := s.M.MarkWrapped(r.Context()); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, s.M.State())
}

func (s *Server) carryover(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On bool `json:"on"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := s.M.SetCarryover(r.Context(), req.On); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, s.M.State())
}

func (s *Server) spritz(w http.ResponseWriter, r *http.Request) {
	if err := s.M.Spritz(r.Context()); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, s.M.State())
}

func (s *Server) undoSpritz(w http.ResponseWriter, r *http.Request) {
	if err := s.M.UndoSpritz(r.Context()); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, s.M.State())
}

func (s *Server) finish(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Discard bool `json:"discard"`
	}
	// An empty body means {"discard": false}; anything else must parse, so a
	// garbled discard request can't silently keep (and learn from) the cook.
	if err := decode(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	c, err := s.M.FinishCook(r.Context(), req.Discard)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, summarise(*c))
}

// ingest accepts readings from a remote Bluetooth bridge (`mise bridge`).
func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	if s.IngestToken == "" {
		writeErr(w, http.StatusForbidden, errors.New("ingest disabled: set MISE_INGEST_TOKEN on the server"))
		return
	}
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(s.IngestToken)) != 1 {
		writeErr(w, http.StatusUnauthorized, errors.New("bad token"))
		return
	}
	var batch []telemetry.Reading
	if err := decode(w, r, &batch); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	maxTime := s.M.Now().Add(cook.MaxFutureSkew)
	for _, rd := range batch {
		if !rd.Time.IsZero() && rd.Time.After(maxTime) {
			writeErr(w, http.StatusBadRequest, errors.New("reading timestamp is too far in the future"))
			return
		}
	}
	for _, rd := range batch {
		s.M.Ingest(rd)
	}
	w.WriteHeader(http.StatusNoContent)
}
