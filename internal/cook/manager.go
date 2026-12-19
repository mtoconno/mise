// Package cook manages live device state, the active cook, estimation,
// persistence and learning.
package cook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/source"
	"github.com/mtoconno/mise/internal/store"
	"github.com/mtoconno/mise/internal/telemetry"
)

// Config configures a Manager.
type Config struct {
	Store        *store.Store
	SourceName   string
	CookAware    source.CookAware // optional
	Clock        source.Clocked   // optional; defaults to wall time
	LearnFromSim bool
	Log          *slog.Logger

	PointInterval      time.Duration // how often a data point is recorded
	EstimateInterval   time.Duration
	PredictionInterval time.Duration // how often estimates are persisted
}

// Manager is safe for concurrent use.
type Manager struct {
	cfg Config
	st  *store.Store
	log *slog.Logger

	mu          sync.Mutex
	probes      map[string]*liveProbe
	engine      *liveEngine
	lastReading time.Time

	active     *store.Cook
	spritzes   []time.Time     // active cook's spritz log
	series     []store.Reading // active cook, or a rolling recent window
	lastPoint  time.Time
	lastEst    time.Time
	lastPred   time.Time
	estimate   *estimator.Estimate
	params     map[string]estimator.Params
	animals    map[string]estimator.AnimalFactors
	lastNotify time.Time

	subMu sync.Mutex
	subs  map[chan []byte]struct{}

	retrainMu sync.Mutex
}

type liveProbe struct {
	P          telemetry.Probe
	Seen       time.Time
	StatusSeen time.Time
}

type liveEngine struct {
	E       telemetry.Engine
	Seen    time.Time
	FanSeen time.Time
}

const (
	freshFor     = 60 * time.Second
	recentWindow = 3 * time.Hour

	// MaxFutureSkew is how far ahead of the manager's clock a reading timestamp
	// may be before it is rejected (protects live state from skewed clocks).
	MaxFutureSkew = 5 * time.Minute

	persistTimeout = 30 * time.Second

	maxNameLen  = 80
	maxNotesLen = 4000
	// A probe or Engine not heard from for this long is forgotten.
	forgetAfter = time.Hour
)

// Error kinds, so the HTTP layer can pick a status code (400 / 409; a
// missing cook is store.ErrNotFound, 404). Test with errors.Is.
var (
	ErrInvalid  = errors.New("invalid request")
	ErrConflict = errors.New("conflicts with the current cook")
)

type kindErr struct {
	msg  string
	kind error
}

func (e kindErr) Error() string        { return e.msg }
func (e kindErr) Is(target error) bool { return target == e.kind }

func invalid(format string, a ...any) error {
	return kindErr{fmt.Sprintf(format, a...), ErrInvalid}
}
func conflict(msg string) error { return kindErr{msg, ErrConflict} }

// New creates a manager and restores any active cook.
func New(ctx context.Context, cfg Config) (*Manager, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.PointInterval == 0 {
		cfg.PointInterval = 15 * time.Second
	}
	if cfg.EstimateInterval == 0 {
		cfg.EstimateInterval = 15 * time.Second
	}
	if cfg.PredictionInterval == 0 {
		cfg.PredictionInterval = time.Minute
	}
	m := &Manager{
		cfg: cfg, st: cfg.Store, log: cfg.Log,
		probes: map[string]*liveProbe{},
		subs:   map[chan []byte]struct{}{},
	}
	params, err := m.st.ModelParams(ctx)
	if err != nil {
		return nil, err
	}
	m.params = params
	if m.animals, err = m.st.AnimalFactors(ctx); err != nil {
		return nil, err
	}

	c, err := m.st.ActiveCook(ctx)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		rs, err := m.st.Readings(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		m.active, m.series = c, rs
		if m.spritzes, err = m.st.Events(ctx, c.ID, store.EventSpritz); err != nil {
			return nil, err
		}
		if n := len(rs); n > 0 {
			m.lastPoint = rs[n-1].T
		}
		m.log.Info("resumed active cook", "id", c.ID, "meat", c.Meat, "points", len(rs))
		if cfg.CookAware != nil {
			info := source.CookInfo{Meat: c.Meat, WeightLb: c.WeightLb, TargetF: c.TargetF, PitF: c.PitF, ResumeAt: c.StartedAt}
			if n := len(rs); n > 0 {
				info.ResumeAt = rs[n-1].T
				if rs[n-1].CoreF != nil {
					info.LastCoreF = *rs[n-1].CoreF
				}
			}
			cfg.CookAware.CookStarted(info)
		}
	}
	return m, nil
}

// Now returns the manager's current time (wall clock, or the source clock).
func (m *Manager) Now() time.Time { return m.now() }

func (m *Manager) now() time.Time {
	if m.cfg.Clock != nil {
		return m.cfg.Clock.Now()
	}
	return time.Now()
}

// Run consumes readings until ctx is done.
func (m *Manager) Run(ctx context.Context, in <-chan telemetry.Reading) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-in:
			m.Ingest(r)
		case <-tick.C:
			m.mu.Lock()
			m.maybeEstimateLocked(m.now())
			m.mu.Unlock()
			m.notify(true)
		}
	}
}

// Ingest processes one reading (from a local source or a remote bridge).
func (m *Manager) Ingest(r telemetry.Reading) {
	m.mu.Lock()
	refNow := m.now()
	now := r.Time
	if now.IsZero() {
		now = refNow
	}
	if now.After(refNow.Add(MaxFutureSkew)) {
		m.mu.Unlock()
		m.log.Warn("dropping reading with future timestamp", "time", now, "now", refNow)
		return
	}
	if now.After(m.lastReading) {
		m.lastReading = now
	}
	if p := r.Probe; p != nil {
		lp := m.probes[p.Serial]
		if lp == nil {
			lp = &liveProbe{}
			m.probes[p.Serial] = lp
			m.log.Info("probe discovered", "serial", p.Serial)
		}
		if lp.Seen.IsZero() || !now.Before(lp.Seen) {
			prev := lp.P.Prediction
			lp.P, lp.Seen = *p, now
			if p.Prediction != nil {
				lp.StatusSeen = now
			} else if prev != nil && now.Sub(lp.StatusSeen) < 30*time.Second {
				lp.P.Prediction = prev // adverts carry no prediction; keep the last one
			}
		}
	}
	if e := r.Engine; e != nil {
		if m.engine == nil {
			m.engine = &liveEngine{}
			m.log.Info("engine discovered", "serial", e.Serial)
		}
		if m.engine.Seen.IsZero() || !now.Before(m.engine.Seen) {
			if e.HasStatus {
				m.engine.E, m.engine.FanSeen = *e, now
			} else if now.Sub(m.engine.FanSeen) < 30*time.Second {
				m.engine.E.SetPointF, m.engine.E.LidOpen = e.SetPointF, e.LidOpen
			} else {
				m.engine.E = *e
			}
			m.engine.Seen = now
		}
	}

	var point *store.Reading
	if now.Sub(m.lastPoint) >= m.cfg.PointInterval {
		if pt, ok := m.pointLocked(now); ok {
			stored := true
			if m.active != nil {
				if err := m.st.AddReading(context.Background(), m.active.ID, pt); err != nil {
					// Leave lastPoint alone so the next reading retries.
					m.log.Error("store reading", "err", err)
					stored = false
				}
			}
			if stored {
				m.lastPoint = now
				m.series = append(m.series, pt)
				if m.active == nil {
					m.trimRecentLocked(now)
				}
				point = &pt
			}
		}
		m.forgetStaleLocked(now)
	}
	m.maybeEstimateLocked(now)
	m.mu.Unlock()

	if point != nil {
		m.publish("point", point)
	}
	m.notify(false)
}

// forgetStaleLocked drops devices not heard from in forgetAfter (a probe put
// away, a borrowed Engine), so the device lists don't grow forever.
func (m *Manager) forgetStaleLocked(now time.Time) {
	for serial, lp := range m.probes {
		if now.Sub(lp.Seen) > forgetAfter {
			delete(m.probes, serial)
		}
	}
	if m.engine != nil && now.Sub(m.engine.Seen) > forgetAfter {
		m.engine = nil
	}
}

func (m *Manager) trimRecentLocked(now time.Time) {
	cut := 0
	for cut < len(m.series) && now.Sub(m.series[cut].T) > recentWindow {
		cut++
	}
	if cut > 0 {
		m.series = append([]store.Reading(nil), m.series[cut:]...)
	}
}

// Current is the dashboard's headline numbers.
type Current struct {
	PitF        *float64 `json:"pit_f"`
	PitSource   string   `json:"pit_source"`
	MeatF       *float64 `json:"meat_f"`
	SurfaceF    *float64 `json:"surface_f"`
	SetpointF   *float64 `json:"setpoint_f"`
	FanPct      *float64 `json:"fan_pct"`
	FanState    string   `json:"fan_state"`
	LidOpen     bool     `json:"lid_open"`
	ProbeSerial string   `json:"probe_serial"`
}

func f64(v float64) *float64 { return &v }

func (m *Manager) selectedProbeLocked(now time.Time) *liveProbe {
	if m.active != nil && m.active.ProbeSerial != "" {
		if lp := m.probes[m.active.ProbeSerial]; lp != nil && now.Sub(lp.Seen) < freshFor {
			return lp
		}
		return nil
	}
	var best *liveProbe
	for _, lp := range m.probes {
		if now.Sub(lp.Seen) < freshFor && (best == nil || lp.P.Serial < best.P.Serial) {
			best = lp
		}
	}
	return best
}

func (m *Manager) currentLocked(now time.Time) Current {
	var c Current
	lp := m.selectedProbeLocked(now)
	if lp != nil {
		c.MeatF, c.SurfaceF = f64(lp.P.CoreF), f64(lp.P.SurfaceF)
		c.ProbeSerial = lp.P.Serial
	}
	if e := m.engine; e != nil && now.Sub(e.Seen) < freshFor {
		c.SetpointF = f64(e.E.SetPointF)
		c.LidOpen = e.E.LidOpen
		if now.Sub(e.FanSeen) < freshFor {
			c.FanPct = f64(e.E.FanPct)
			c.FanState = e.E.FanState
			if e.E.ControlValid {
				c.PitF, c.PitSource = f64(e.E.ControlTempF), "engine"
			}
		}
	}
	if c.PitF == nil && lp != nil {
		c.PitF, c.PitSource = f64(lp.P.AmbientF), "probe_ambient"
	}
	return c
}

func (m *Manager) pointLocked(now time.Time) (store.Reading, bool) {
	c := m.currentLocked(now)
	if c.MeatF == nil && c.PitF == nil {
		return store.Reading{}, false
	}
	r := store.Reading{T: now, PitF: c.PitF, CoreF: c.MeatF, SurfaceF: c.SurfaceF, SetpointF: c.SetpointF, FanPct: c.FanPct, LidOpen: c.LidOpen}
	if lp := m.selectedProbeLocked(now); lp != nil {
		r.AmbientF = f64(lp.P.AmbientF)
	}
	return r, true
}

// paramsFor is the cut's learned model, or, with no cooks of that cut yet,
// its defaults adjusted by what other cuts of the same meat type taught.
func (m *Manager) paramsFor(meat string) estimator.Params {
	if p, ok := m.params[meat]; ok && p.KMinutes > 0 {
		return p
	}
	p, _ := estimator.Lookup(meat)
	return estimator.PriorFor(p, m.animals[p.Animal])
}

func (m *Manager) maybeEstimateLocked(now time.Time) {
	if m.active == nil || now.Sub(m.lastEst) < m.cfg.EstimateInterval {
		return
	}
	m.lastEst = now
	c := m.active
	in := estimator.Input{
		Profile:  c.Profile(),
		Samples:  store.Samples(m.series),
		Now:      now,
		Params:   m.paramsFor(c.Meat),
		Spritzes: append([]time.Time(nil), m.spritzes...),
	}
	cur := m.currentLocked(now)
	if cur.SetpointF != nil {
		in.PitSetpointF = *cur.SetpointF
	}
	if lp := m.selectedProbeLocked(now); lp != nil && lp.P.Prediction != nil {
		pr := lp.P.Prediction
		in.Device = &estimator.DevicePrediction{
			Seconds: pr.Seconds, SetPointF: pr.SetPointF, Predicting: pr.State == "predicting",
		}
	}
	e := estimator.Run(in)
	m.estimate = &e

	if e.Phase == estimator.PhaseDone && c.TargetReachedAt == nil {
		t := now
		updated := *c
		updated.TargetReachedAt = &t
		if err := m.st.UpdateCook(context.Background(), &updated); err != nil {
			m.log.Error("update cook", "err", err)
		} else {
			c.TargetReachedAt = &t
			m.log.Info("target reached", "cook", c.ID, "elapsed", now.Sub(c.StartedAt).Round(time.Minute))
		}
	}
	if now.Sub(m.lastPred) >= m.cfg.PredictionInterval && e.Phase != estimator.PhaseDone && cur.MeatF != nil {
		m.lastPred = now
		err := m.st.AddPrediction(context.Background(), c.ID, store.Prediction{
			T: now, CoreF: *cur.MeatF, Progress: e.Progress, Phase: e.Phase,
			RemainingS: e.RemainingS, P10S: e.P10S, P90S: e.P90S,
			ModelRemainingS: e.ModelRemainingS, DeviceRemainingS: e.DeviceRemainingS,
		})
		if err != nil {
			m.log.Error("store prediction", "err", err)
		}
	}
}

// ---------------------------------------------------------------------------
// State and events

// ProbeView is a probe as shown on the dashboard.
type ProbeView struct {
	telemetry.Probe
	SeenAgoS float64 `json:"seen_ago_s"`
}

// EngineView is the Engine as shown on the dashboard.
type EngineView struct {
	telemetry.Engine
	SeenAgoS    float64  `json:"seen_ago_s"`
	FanSeenAgoS *float64 `json:"fan_seen_ago_s,omitempty"`
}

// State is a full dashboard snapshot.
type State struct {
	Now         time.Time           `json:"now"`
	Source      string              `json:"source"`
	Connected   bool                `json:"connected"`
	LastReading *time.Time          `json:"last_reading,omitempty"`
	Current     Current             `json:"current"`
	Probe       *ProbeView          `json:"probe,omitempty"`
	Probes      []string            `json:"probes"`
	Engine      *EngineView         `json:"engine,omitempty"`
	Cook        *store.Cook         `json:"cook,omitempty"`
	ElapsedS    float64             `json:"elapsed_s"`
	Estimate    *estimator.Estimate `json:"estimate,omitempty"`
	Spritzes    []time.Time         `json:"spritzes"`
	Params      *estimator.Params   `json:"params,omitempty"`
}

// State returns the current snapshot.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	s := State{Now: now, Source: m.cfg.SourceName, Current: m.currentLocked(now), Probes: []string{}, Spritzes: append([]time.Time{}, m.spritzes...)}
	if !m.lastReading.IsZero() {
		t := m.lastReading
		s.LastReading = &t
		s.Connected = now.Sub(t) < 30*time.Second
	}
	if lp := m.selectedProbeLocked(now); lp != nil {
		s.Probe = &ProbeView{Probe: lp.P, SeenAgoS: now.Sub(lp.Seen).Seconds()}
	}
	for serial, lp := range m.probes {
		if now.Sub(lp.Seen) < 5*time.Minute {
			s.Probes = append(s.Probes, serial)
		}
	}
	sort.Strings(s.Probes)
	if e := m.engine; e != nil && now.Sub(e.Seen) < 5*time.Minute {
		v := &EngineView{Engine: e.E, SeenAgoS: now.Sub(e.Seen).Seconds()}
		if !e.FanSeen.IsZero() {
			v.FanSeenAgoS = f64(now.Sub(e.FanSeen).Seconds())
		}
		s.Engine = v
	}
	if m.active != nil {
		c := *m.active
		s.Cook = &c
		s.ElapsedS = now.Sub(c.StartedAt).Seconds()
		if m.estimate != nil {
			e := *m.estimate
			s.Estimate = &e
		}
		p := m.paramsFor(c.Meat)
		s.Params = &p
	}
	return s
}

// Series returns the active cook's data points (or the recent window).
func (m *Manager) Series() []store.Reading {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Reading{}, m.series...) // [] not null when empty
}

// Subscribe registers for server-sent events. Call the returned function to
// unsubscribe.
func (m *Manager) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 32)
	m.subMu.Lock()
	m.subs[ch] = struct{}{}
	m.subMu.Unlock()
	return ch, func() {
		m.subMu.Lock()
		delete(m.subs, ch)
		m.subMu.Unlock()
	}
}

func (m *Manager) publish(event string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	msg := []byte("event: " + event + "\ndata: " + string(b) + "\n\n")
	m.subMu.Lock()
	defer m.subMu.Unlock()
	for ch := range m.subs {
		select {
		case ch <- msg:
		default: // slow client; it will catch up on the next state
		}
	}
}

// notify publishes the state, throttled to once a second of wall time.
func (m *Manager) notify(force bool) {
	m.mu.Lock()
	if !force && time.Since(m.lastNotify) < time.Second {
		m.mu.Unlock()
		return
	}
	m.lastNotify = time.Now()
	m.mu.Unlock()
	m.publish("state", m.State())
}

// ---------------------------------------------------------------------------
// Cook lifecycle

// StartRequest starts a cook.
type StartRequest struct {
	Name        string  `json:"name"`
	Meat        string  `json:"meat"`
	WeightLb    float64 `json:"weight_lb"`
	TargetF     float64 `json:"target_f"`
	PitF        float64 `json:"pit_f"`
	ProbeSerial string  `json:"probe_serial"`
	Notes       string  `json:"notes"`
}

func (r *StartRequest) normalise() (estimator.Preset, error) {
	p, ok := estimator.Lookup(r.Meat)
	if !ok {
		return p, invalid("unknown meat type %q", r.Meat)
	}
	if r.WeightLb <= 0 || r.WeightLb > 60 {
		return p, invalid("weight must be between 0 and 60 lb")
	}
	if r.TargetF == 0 {
		r.TargetF = p.TargetF
	}
	if r.PitF == 0 {
		r.PitF = p.PitF
	}
	if r.TargetF < 100 || r.TargetF > 220 {
		return p, invalid("target temperature must be between 100F and 220F")
	}
	if r.PitF < 180 || r.PitF > 500 {
		return p, invalid("pit temperature must be between 180F and 500F")
	}
	r.Name = strings.TrimSpace(r.Name)
	if utf8.RuneCountInString(r.Name) > maxNameLen {
		return p, invalid("name must be at most %d characters", maxNameLen)
	}
	if utf8.RuneCountInString(r.Notes) > maxNotesLen {
		return p, invalid("notes must be at most %d characters", maxNotesLen)
	}
	if r.Name == "" {
		r.Name = fmt.Sprintf("%.1f lb %s", r.WeightLb, strings.ToLower(p.Name))
	}
	return p, nil
}

// Plan previews the estimate for a cook that has not started.
func (m *Manager) Plan(r StartRequest) (estimator.Estimate, error) {
	if _, err := r.normalise(); err != nil {
		return estimator.Estimate{}, err
	}
	m.mu.Lock()
	now := m.now()
	start := 0.0
	prm := m.paramsFor(r.Meat)
	m.mu.Unlock()
	prof := estimator.Profile{Meat: r.Meat, WeightLb: r.WeightLb, TargetF: r.TargetF, PitF: r.PitF, StartedAt: now}
	return estimator.Plan(prof, prm, start, now), nil
}

// StartCook begins a new cook.
func (m *Manager) StartCook(ctx context.Context, r StartRequest) (*store.Cook, error) {
	if _, err := r.normalise(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.active != nil {
		m.mu.Unlock()
		return nil, conflict("a cook is already in progress")
	}
	now := m.now()
	if r.ProbeSerial == "" {
		if lp := m.selectedProbeLocked(now); lp != nil {
			r.ProbeSerial = lp.P.Serial
		}
	}
	prm := m.paramsFor(r.Meat)
	plan := estimator.Plan(estimator.Profile{Meat: r.Meat, WeightLb: r.WeightLb, TargetF: r.TargetF, PitF: r.PitF, StartedAt: now}, prm, 0, now)
	c := &store.Cook{
		Name: r.Name, Meat: r.Meat, WeightLb: r.WeightLb, TargetF: r.TargetF, PitF: r.PitF,
		ProbeSerial: r.ProbeSerial, Source: m.cfg.SourceName, Notes: r.Notes, StartedAt: now,
		InitialEstimateS: f64(plan.RemainingS),
	}
	if err := m.st.CreateCook(ctx, c); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	m.active = c
	m.series = nil
	m.spritzes = nil
	m.lastPoint, m.lastEst, m.lastPred = time.Time{}, time.Time{}, time.Time{}
	m.estimate = &plan
	m.mu.Unlock()

	if m.cfg.CookAware != nil {
		m.cfg.CookAware.CookStarted(source.CookInfo{Meat: c.Meat, WeightLb: c.WeightLb, TargetF: c.TargetF, PitF: c.PitF})
	}
	m.log.Info("cook started", "id", c.ID, "meat", c.Meat, "weight", c.WeightLb, "plan", time.Duration(plan.RemainingS)*time.Second)
	m.notify(true)
	return c, nil
}

// MarkWrapped records that the meat was wrapped (foil or butcher paper).
func (m *Manager) MarkWrapped(ctx context.Context) error {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return conflict("no cook in progress")
	}
	if m.active.WrappedAt != nil {
		m.mu.Unlock()
		return nil
	}
	t := m.now()
	updated := *m.active
	updated.WrappedAt = &t
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	if err := m.st.UpdateCook(pctx, &updated); err != nil {
		m.mu.Unlock()
		return err
	}
	m.active.WrappedAt = &t
	m.lastEst = time.Time{} // re-estimate now
	m.maybeEstimateLocked(t)
	m.mu.Unlock()
	if m.cfg.CookAware != nil {
		m.cfg.CookAware.Wrapped()
	}
	m.notify(true)
	return nil
}

// Spritz logs that the meat was just spritzed (or mopped).
func (m *Manager) Spritz(ctx context.Context) error {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return conflict("no cook in progress")
	}
	t := m.now()
	// A second tap within two minutes is a double click, not a second spritz.
	if n := len(m.spritzes); n > 0 && t.Sub(m.spritzes[n-1]) < 2*time.Minute {
		m.mu.Unlock()
		return nil
	}
	if err := m.st.AddEvent(ctx, m.active.ID, store.EventSpritz, t); err != nil {
		m.mu.Unlock()
		return err
	}
	m.spritzes = append(m.spritzes, t)
	m.lastEst = time.Time{}
	m.maybeEstimateLocked(t)
	m.mu.Unlock()
	if sp, ok := m.cfg.CookAware.(source.Spritzer); ok {
		sp.Spritzed()
	}
	m.notify(true)
	return nil
}

// UndoSpritz removes the most recent spritz (for a mis-tap).
func (m *Manager) UndoSpritz(ctx context.Context) error {
	m.mu.Lock()
	defer func() { m.mu.Unlock(); m.notify(true) }()
	if m.active == nil || len(m.spritzes) == 0 {
		return conflict("nothing to undo")
	}
	last := m.spritzes[len(m.spritzes)-1]
	if err := m.st.DeleteEvent(ctx, m.active.ID, store.EventSpritz, last); err != nil {
		return err
	}
	m.spritzes = m.spritzes[:len(m.spritzes)-1]
	m.lastEst = time.Time{}
	m.maybeEstimateLocked(m.now())
	return nil
}

// FinishCook ends the active cook. Completed cooks that reached their target
// are analysed and the model for that meat is retrained; discarded cooks are
// kept but never used for learning.
func (m *Manager) FinishCook(ctx context.Context, discard bool) (*store.Cook, error) {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return nil, conflict("no cook in progress")
	}
	snap := *m.active
	now := m.now()
	series := append([]store.Reading(nil), m.series...)
	spritzes := append([]time.Time(nil), m.spritzes...)
	m.mu.Unlock()

	var analysis *estimator.CookAnalysis
	if !discard && snap.TargetReachedAt != nil {
		if a, ok := estimator.Analyze(estimator.CookHistory{
			Meat: snap.Meat, WeightLb: snap.WeightLb, TargetF: snap.TargetF, StartedAt: snap.StartedAt,
			TargetReachedAt: *snap.TargetReachedAt, WrappedAt: snap.WrappedAt, Samples: store.Samples(series),
			Spritzes: spritzes,
		}); ok {
			analysis = &a
		}
	}

	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()

	m.mu.Lock()
	if m.active == nil || m.active.ID != snap.ID {
		m.mu.Unlock()
		return nil, conflict("no cook in progress")
	}
	updated := *m.active
	updated.EndedAt = &now
	updated.Status = store.StatusCompleted
	if discard {
		updated.Status = store.StatusDiscarded
	}
	updated.Analysis = analysis
	if err := m.st.UpdateCook(pctx, &updated); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	m.active, m.estimate, m.spritzes = nil, nil, nil
	m.series = nil
	m.mu.Unlock()

	if m.cfg.CookAware != nil {
		m.cfg.CookAware.CookEnded()
	}
	if updated.Status == store.StatusCompleted {
		if err := m.Retrain(pctx, updated.Meat); err != nil {
			m.log.Error("retrain", "meat", updated.Meat, "err", err)
		}
	}
	m.log.Info("cook finished", "id", updated.ID, "status", updated.Status)
	m.notify(true)
	return &updated, nil
}

// Retrain re-learns the model after a cut's history changed. Because cuts
// of the same meat type share what they learn, the whole meat type (every
// cut of it) is retrained.
func (m *Manager) Retrain(ctx context.Context, meat string) error {
	p, _ := estimator.Lookup(meat)
	return m.retrainAnimal(ctx, p.Animal)
}

func (m *Manager) learnInputs(ctx context.Context, cooks []store.Cook) ([]estimator.LearnInput, error) {
	var inputs []estimator.LearnInput
	for i := range cooks {
		c := &cooks[i]
		if c.Analysis == nil {
			rs, err := m.st.Readings(ctx, c.ID)
			if err != nil {
				return nil, err
			}
			sp, err := m.st.Events(ctx, c.ID, store.EventSpritz)
			if err != nil {
				return nil, err
			}
			a, ok := estimator.Analyze(estimator.CookHistory{
				Meat: c.Meat, WeightLb: c.WeightLb, TargetF: c.TargetF, StartedAt: c.StartedAt,
				TargetReachedAt: *c.TargetReachedAt, WrappedAt: c.WrappedAt, Samples: store.Samples(rs),
				Spritzes: sp,
			})
			if !ok {
				continue
			}
			c.Analysis = &a
			if err := m.st.UpdateCook(ctx, c); err != nil {
				return nil, err
			}
		}
		preds, err := m.st.Predictions(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		h := estimator.CookHistory{Meat: c.Meat, WeightLb: c.WeightLb, TargetReachedAt: *c.TargetReachedAt}
		for _, p := range preds {
			h.Predictions = append(h.Predictions, estimator.PredictionRecord{
				T: p.T, ModelRemainingS: p.ModelRemainingS, DeviceRemainingS: p.DeviceRemainingS,
			})
		}
		inputs = append(inputs, estimator.LearnInput{Analysis: *c.Analysis, History: h})
	}
	return inputs, nil
}

func (m *Manager) retrainAnimal(ctx context.Context, animal string) error {
	m.retrainMu.Lock()
	defer m.retrainMu.Unlock()

	var cuts []string
	for _, p := range estimator.Presets() {
		if p.Animal == animal {
			cuts = append(cuts, p.ID)
		}
	}
	cooks, err := m.st.LearnableCooksIn(ctx, cuts, m.cfg.LearnFromSim)
	if err != nil {
		return err
	}
	inputs, err := m.learnInputs(ctx, cooks) // newest first
	if err != nil {
		return err
	}
	// The shared factors (all cuts) are the prior for cuts with no cooks of
	// their own. A cut that has cooks is learned from a prior built from the
	// *other* cuts only, so its own cooks aren't counted twice.
	af := estimator.LearnAnimal(inputs)
	learned := map[string]estimator.Params{}
	var drop []string
	for _, cut := range cuts {
		var own, others []estimator.LearnInput
		for _, in := range inputs {
			if in.History.Meat == cut {
				own = append(own, in)
			} else {
				others = append(others, in)
			}
		}
		if len(own) == 0 {
			drop = append(drop, cut)
			continue
		}
		preset, _ := estimator.Lookup(cut)
		learned[cut] = estimator.Learn(cut, own, estimator.PriorFor(preset, estimator.LearnAnimal(others)))
	}
	if err := m.st.SaveModel(ctx, animal, af, learned, drop); err != nil {
		return err
	}
	m.mu.Lock()
	m.animals[animal] = af
	for _, cut := range drop {
		delete(m.params, cut)
	}
	for cut, p := range learned {
		m.params[cut] = p
	}
	m.mu.Unlock()
	for cut, p := range learned {
		m.log.Info("model retrained", "cut", cut, "cooks", p.NCooks, "k", math.Round(p.KMinutes*10)/10, "stall_min", math.Round(p.StallMinutes))
	}
	m.log.Info("meat type retrained", "animal", animal, "cooks", af.NCooks)
	return nil
}

// RetrainAll re-learns every meat type.
func (m *Manager) RetrainAll(ctx context.Context) error {
	for _, a := range estimator.Animals {
		if err := m.retrainAnimal(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

// DeleteCook removes a past cook and retrains its meat type.
func (m *Manager) DeleteCook(ctx context.Context, id int64) error {
	c, err := m.st.GetCook(ctx, id)
	if err != nil {
		return err
	}
	if c.Status == store.StatusActive {
		return conflict("finish the cook before deleting it")
	}
	if err := m.st.DeleteCook(ctx, id); err != nil {
		return err
	}
	return m.Retrain(ctx, c.Meat)
}

// UpdateCookInfo edits a cook's name and notes.
func (m *Manager) UpdateCookInfo(ctx context.Context, id int64, name, notes *string) (*store.Cook, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var updated store.Cook
	isActive := m.active != nil && m.active.ID == id
	if isActive {
		updated = *m.active
	} else {
		c, err := m.st.GetCook(ctx, id)
		if err != nil {
			return nil, err
		}
		updated = *c
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" || utf8.RuneCountInString(n) > maxNameLen {
			return nil, invalid("name must be 1 to %d characters", maxNameLen)
		}
		updated.Name = n
	}
	if notes != nil {
		if utf8.RuneCountInString(*notes) > maxNotesLen {
			return nil, invalid("notes must be at most %d characters", maxNotesLen)
		}
		updated.Notes = *notes
	}
	if err := m.st.UpdateCook(ctx, &updated); err != nil {
		return nil, err
	}
	if isActive {
		*m.active = updated
	}
	return &updated, nil
}

// MeatInfo describes a meat type with its current model.
type MeatInfo struct {
	estimator.Preset
	Params  estimator.Params `json:"params"`
	Learned bool             `json:"learned"`      // from this cut's own cooks
	Shared  int              `json:"shared_cooks"` // cooks of this meat type informing it
}

// Meats lists the presets with their current (possibly learned) params.
func (m *Manager) Meats() []MeatInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []MeatInfo
	for _, p := range estimator.Presets() {
		lp, ok := m.params[p.ID]
		out = append(out, MeatInfo{Preset: p, Params: m.paramsFor(p.ID), Learned: ok && lp.NCooks > 0, Shared: m.animals[p.Animal].NCooks})
	}
	return out
}
