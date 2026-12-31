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
	"slices"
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
	// SkipTraining: New leaves a missing or outdated correction model alone,
	// for a caller about to run RetrainAll, which trains it anyway.
	SkipTraining bool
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
	gauges      map[string]*liveGauge
	lastReading time.Time

	active    *store.Cook
	spritzes  []time.Time        // active cook's spritz log
	series    []store.Reading    // active cook, or a rolling recent window
	preds     []store.Prediction // the active cook's estimate history (one a minute)
	lastPoint time.Time
	lastEst   time.Time
	lastPred  time.Time
	estimate  *estimator.Estimate
	// The finish time last shown, which the next estimate eases from
	// (estimator.Steady); a zero shownAt shows the next one as it is.
	shown   estimator.Estimate
	shownAt time.Time
	// The active cook's TargetReachedAt came from the meat being taken off the
	// heat, so it is undone if the meat goes back on. Not kept over a restart.
	reachedByPull bool

	params     map[string]estimator.Params
	animals    map[string]estimator.AnimalFactors
	correction *estimator.Correction
	lastNotify time.Time

	subMu sync.Mutex
	subs  map[chan []byte]struct{}

	retrainMu sync.Mutex
}

type liveProbe struct {
	P          telemetry.Probe
	Seen       time.Time
	StatusSeen time.Time
	// Per-sensor low/high/average since StatsSince (the cook's start, or
	// when the probe was first heard), for the probe detail view.
	Stats      [8]sensorStats
	StatsSince time.Time
}

type sensorStats struct {
	Min, Max, Sum float64
	N             int
}

func (lp *liveProbe) resetStats(now time.Time) {
	lp.Stats, lp.StatsSince = [8]sensorStats{}, now
}

func (lp *liveProbe) addStats() {
	for i, t := range lp.P.TempsF {
		s := &lp.Stats[i]
		if s.N == 0 || t < s.Min {
			s.Min = t
		}
		if s.N == 0 || t > s.Max {
			s.Max = t
		}
		s.Sum += t
		s.N++
	}
}

type liveGauge struct {
	G    telemetry.Gauge
	Seen time.Time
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
		gauges: map[string]*liveGauge{},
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
	if m.correction, err = m.st.Correction(ctx); err != nil {
		return nil, err
	}
	if !cfg.SkipTraining && (m.correction == nil || m.correction.Version != estimator.CorrectionVersion) {
		// None yet, or made by another version of mise: train it now.
		if err := m.retrainCorrection(ctx); err != nil {
			m.log.Error("train the correction model", "err", err)
		}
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
		if m.preds, err = m.st.Predictions(ctx, c.ID); err != nil {
			return nil, err
		}
		if n := len(m.preds); n > 0 {
			// Carry on easing from the last finish time shown.
			pr := m.preds[n-1]
			m.shown = estimator.Estimate{
				Phase: pr.Phase, RemainingS: pr.RemainingS, P10S: pr.P10S, P90S: pr.P90S,
				ETA:      pr.T.Add(time.Duration(pr.RemainingS * float64(time.Second))),
				ETAEarly: pr.T.Add(time.Duration(pr.P10S * float64(time.Second))),
				ETALate:  pr.T.Add(time.Duration(pr.P90S * float64(time.Second))),
			}
			m.shownAt = pr.T
		}
		if n := len(rs); n > 0 {
			m.lastPoint = rs[n-1].T
		}
		m.log.Info("resumed active cook", "id", c.ID, "meat", c.Meat, "points", len(rs))
		if cfg.CookAware != nil {
			info := source.CookInfo{Meat: c.Meat, WeightLb: c.WeightLb, ThicknessIn: c.ThicknessIn, TargetF: c.TargetF, PitF: c.PitF, Carryover: c.Carryover, ResumeAt: c.StartedAt}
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

// Cooking reports whether a cook is in progress.
func (m *Manager) Cooking() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active != nil
}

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
			lp = &liveProbe{StatsSince: now}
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
			lp.addStats()
			m.joinCookLocked(lp)
		}
	}
	if g := r.Gauge; g != nil {
		lg := m.gauges[g.Serial]
		if lg == nil {
			lg = &liveGauge{}
			m.gauges[g.Serial] = lg
			m.log.Info("gauge discovered", "serial", g.Serial)
		}
		if lg.Seen.IsZero() || !now.Before(lg.Seen) {
			lg.G, lg.Seen = *g, now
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
	for serial, lg := range m.gauges {
		if now.Sub(lg.Seen) > forgetAfter {
			delete(m.gauges, serial)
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
	ProbeSerial string   `json:"probe_serial"`          // the probe driving the estimate (coldest)
	ProbeID     int      `json:"probe_id,omitempty"`    // its 1-8 ID
	CoreSensor  int      `json:"core_sensor,omitempty"` // its core sensor, T1..T6
	// NotInserted: no probe says it's in meat yet, so these are the
	// probes we can hear (out on the counter, say).
	NotInserted bool `json:"not_inserted,omitempty"`
	// Probes lists every probe in the meat when there is more than one.
	Probes []ProbeTemp `json:"probes,omitempty"`
}

// ProbeTemp is one probe's reading, for cooks with several probes.
type ProbeTemp struct {
	Serial     string  `json:"serial"`
	ProbeID    int     `json:"probe_id"` // 1-8, as set on the probe
	CoreF      float64 `json:"core_f"`
	CoreSensor int     `json:"core_sensor,omitempty"` // T1..T6 the probe reads as core
	Driving    bool    `json:"driving"`               // coldest: the one the estimate follows
}

func f64(v float64) *float64 { return &v }

// cookSerials is the set of probes a cook uses (stored comma-separated in
// probe_serial; empty means "any probe", for cooks from older versions).
func cookSerials(c *store.Cook) []string {
	if c == nil || strings.TrimSpace(c.ProbeSerial) == "" {
		return nil
	}
	var out []string
	for _, s := range strings.Split(c.ProbeSerial, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// joinCookLocked adds a probe to the active cook when it reports being in
// meat but isn't one of the cook's probes yet: a second probe pushed into
// the same cut after the cook started. Not once the cook has reached its
// target: by then it is more likely the next thing on the grill.
func (m *Manager) joinCookLocked(lp *liveProbe) {
	want := cookSerials(m.active)
	pr := lp.P.Prediction
	if len(want) == 0 || pr == nil || pr.State == "not_inserted" || slices.Contains(want, lp.P.Serial) {
		return
	}
	if m.active.TargetReachedAt != nil {
		return
	}
	if len(want) >= maxProbes {
		return
	}
	updated := *m.active
	updated.ProbeSerial = strings.Join(append(want, lp.P.Serial), ",")
	if err := m.st.UpdateCook(context.Background(), &updated); err != nil {
		m.log.Warn("adding probe to cook", "serial", lp.P.Serial, "err", err)
		return
	}
	*m.active = updated
	m.log.Info("probe joined the cook", "serial", lp.P.Serial, "id", updated.ID)
}

func notInserted(lp *liveProbe) bool {
	return lp.P.Prediction != nil && lp.P.Prediction.State == "not_inserted"
}

// inUseLocked returns the probes in the meat, coldest first: the active
// cook's probes, or (with no cook) every probe heard recently. Probes not
// heard for freshFor are left out, and so are ones reported as not inserted,
// unless none is inserted: then all the fresh ones are returned, so a probe
// lying on the counter still shows its temperature.
func (m *Manager) inUseLocked(now time.Time) []*liveProbe {
	var out, loose []*liveProbe
	add := func(lp *liveProbe) {
		switch {
		case lp == nil || now.Sub(lp.Seen) >= freshFor:
		case notInserted(lp):
			loose = append(loose, lp)
		default:
			out = append(out, lp)
		}
	}
	if want := cookSerials(m.active); len(want) > 0 {
		for _, s := range want {
			add(m.probes[s])
		}
	} else {
		for _, lp := range m.probes {
			add(lp)
		}
	}
	if len(out) == 0 {
		out = loose
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].P.CoreF != out[j].P.CoreF {
			return out[i].P.CoreF < out[j].P.CoreF
		}
		return out[i].P.Serial < out[j].P.Serial
	})
	return out
}

// drivingProbeLocked is the coldest probe in use: with two probes in one
// cut, the meat is done when its coldest spot is.
func (m *Manager) drivingProbeLocked(now time.Time) *liveProbe {
	if ps := m.inUseLocked(now); len(ps) > 0 {
		return ps[0]
	}
	return nil
}

func (m *Manager) currentLocked(now time.Time) Current {
	var c Current
	ps := m.inUseLocked(now)
	if len(ps) > 0 {
		lp := ps[0]
		c.MeatF, c.SurfaceF = f64(lp.P.CoreF), f64(lp.P.SurfaceF)
		c.ProbeSerial, c.ProbeID = lp.P.Serial, lp.P.ProbeID
		c.CoreSensor = lp.P.CoreSensor
		c.NotInserted = notInserted(lp)
	}
	if len(ps) > 1 {
		for i, lp := range ps {
			c.Probes = append(c.Probes, ProbeTemp{Serial: lp.P.Serial, ProbeID: lp.P.ProbeID, CoreF: lp.P.CoreF, CoreSensor: lp.P.CoreSensor, Driving: i == 0})
		}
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
	// No Engine reading: a Giant Grill Gauge measures the pit directly, so it
	// beats the probes' ambient sensors (which sit close to the meat).
	if c.PitF == nil {
		if gs := m.liveGaugesLocked(now); len(gs) > 0 {
			sum := 0.0
			for _, lg := range gs {
				sum += lg.G.TempF
			}
			c.PitF, c.PitSource = f64(sum/float64(len(gs))), "gauge"
		}
	}
	if c.PitF == nil && len(ps) > 0 {
		c.PitF, c.PitSource = f64(meanAmbient(ps)), "probe_ambient"
	}
	return c
}

// probeDetailsLocked describes every probe heard recently, by probe ID.
func (m *Manager) probeDetailsLocked(now time.Time) []ProbeDetail {
	out := []ProbeDetail{}
	want := cookSerials(m.active)
	driving := m.drivingProbeLocked(now)
	for serial, lp := range m.probes {
		if now.Sub(lp.Seen) >= freshFor {
			continue
		}
		d := ProbeDetail{
			Serial: serial, ProbeID: lp.P.ProbeID, TempsF: lp.P.TempsF, Since: lp.StatsSince,
			CoreSensor: lp.P.CoreSensor, SurfaceSensor: lp.P.SurfaceSensor, AmbientSensor: lp.P.AmbientSensor,
			NotInserted: notInserted(lp), Driving: lp == driving, BatteryLow: lp.P.BatteryLow,
			InCook: m.active != nil && (len(want) == 0 || slices.Contains(want, serial)),
		}
		for i, s := range lp.Stats {
			if s.N > 0 {
				d.MinF[i], d.MaxF[i], d.MeanF[i] = s.Min, s.Max, s.Sum/float64(s.N)
			} else {
				d.MinF[i], d.MaxF[i], d.MeanF[i] = lp.P.TempsF[i], lp.P.TempsF[i], lp.P.TempsF[i]
			}
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ProbeID != out[j].ProbeID {
			return out[i].ProbeID < out[j].ProbeID
		}
		return out[i].Serial < out[j].Serial
	})
	return out
}

// liveGaugesLocked returns the Gauges heard recently whose sensor is plugged
// in and not overheating, in serial order.
func (m *Manager) liveGaugesLocked(now time.Time) []*liveGauge {
	var out []*liveGauge
	for _, lg := range m.gauges {
		if now.Sub(lg.Seen) < freshFor && lg.G.SensorPresent && !lg.G.Overheating {
			out = append(out, lg)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].G.Serial < out[j].G.Serial })
	return out
}

// meanAmbient averages the probes' ambient (handle-end) sensors, which all
// sit in the same pit.
func meanAmbient(ps []*liveProbe) float64 {
	sum := 0.0
	for _, lp := range ps {
		sum += lp.P.AmbientF
	}
	return sum / float64(len(ps))
}

func (m *Manager) pointLocked(now time.Time) (store.Reading, bool) {
	c := m.currentLocked(now)
	if c.MeatF == nil && c.PitF == nil {
		return store.Reading{}, false
	}
	// Mid-cook, a probe that says it is out of the meat isn't reading the
	// meat, nor (on a table, say) the pit. It still shows on the dashboard.
	out := m.active != nil && c.NotInserted
	if out {
		c.MeatF, c.SurfaceF = nil, nil
		if c.PitSource == "probe_ambient" {
			c.PitF = nil
		}
		if c.PitF == nil {
			return store.Reading{}, false
		}
	}
	r := store.Reading{T: now, PitF: c.PitF, CoreF: c.MeatF, SurfaceF: c.SurfaceF, SetpointF: c.SetpointF, FanPct: c.FanPct, LidOpen: c.LidOpen}
	if out {
		return r, true
	}
	ps := m.inUseLocked(now)
	if len(ps) > 0 {
		r.AmbientF = f64(meanAmbient(ps))
	}
	// Per-probe temps whenever the cook has several probes, even if only one
	// is reporting right now, so each probe's chart line stays its own.
	if len(ps) > 1 || len(cookSerials(m.active)) > 1 {
		r.Probes = make(map[string]float64, len(ps))
		for _, lp := range ps {
			r.Probes[lp.P.Serial] = lp.P.CoreF
		}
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

		Correction: m.correction,
	}
	cur := m.currentLocked(now)
	if cur.SetpointF != nil {
		in.PitSetpointF = *cur.SetpointF
	}
	e := estimator.Run(in) // mise's own estimate: the Combustion prediction is not an input
	if !m.shownAt.IsZero() {
		e = estimator.Steady(m.shown, m.shownAt, e, now)
	}
	m.shown, m.shownAt = e, now
	m.estimate = &e

	if m.reachedByPull && c.Carryover && c.TargetReachedAt != nil && e.Phase != estimator.PhaseResting && !e.CheckProbe {
		// It only looked like the pull: the meat is back on the heat.
		updated := *c
		updated.TargetReachedAt = nil
		if err := m.st.UpdateCook(context.Background(), &updated); err != nil {
			m.log.Error("update cook", "err", err)
		} else {
			c.TargetReachedAt, m.reachedByPull = nil, false
			m.log.Info("back on the heat", "cook", c.ID)
		}
	}
	finished := e.Phase == estimator.PhaseDone || e.Phase == estimator.PhaseResting
	if finished && c.TargetReachedAt == nil {
		t := now
		if e.PulledAt != nil && e.PulledAt.Before(t) {
			t = *e.PulledAt // taken off before it reached the pull temperature
		}
		updated := *c
		updated.TargetReachedAt = &t
		if err := m.st.UpdateCook(context.Background(), &updated); err != nil {
			m.log.Error("update cook", "err", err)
		} else {
			c.TargetReachedAt = &t
			m.reachedByPull = e.Phase == estimator.PhaseResting
			m.log.Info("target reached", "cook", c.ID, "elapsed", now.Sub(c.StartedAt).Round(time.Minute))
		}
	}
	if now.Sub(m.lastPred) >= m.cfg.PredictionInterval && !finished && !e.CheckProbe && cur.MeatF != nil {
		pr := store.Prediction{
			T: now, CoreF: *cur.MeatF, Progress: e.Progress, Phase: e.Phase,
			RemainingS: e.RemainingS, P10S: e.P10S, P90S: e.P90S,
			ModelRemainingS: e.ModelRemainingS,
		}
		// Recorded beside mise's, in every phase, for comparison only.
		if d := m.deviceLocked(now); d != nil {
			pr.DeviceState = d.State
			if d.RemainingS != nil {
				rs, sp := *d.RemainingS, d.SetPointF
				pr.DeviceRemainingS, pr.DeviceSetPointF = &rs, &sp
			}
		}
		if err := m.st.AddPrediction(context.Background(), c.ID, pr); err != nil {
			// Leave lastPred alone so the next estimate retries.
			m.log.Error("store prediction", "err", err)
			return
		}
		m.lastPred = now
		m.preds = append(m.preds, pr)
		m.publish("prediction", pr)
	}
}

// ---------------------------------------------------------------------------
// State and events

// DeviceView is the Combustion probe's own prediction for the probe driving
// the cook. It is shown and recorded beside mise's estimate and never used
// in it.
type DeviceView struct {
	State      string     `json:"state"`                 // predicting, warming, ...
	RemainingS *float64   `json:"remaining_s,omitempty"` // while predicting
	ETA        *time.Time `json:"eta,omitempty"`
	SetPointF  float64    `json:"set_point_f"` // the core temperature it counts down to
}

// deviceLocked returns the driving probe's prediction, if it is making one
// (or has a state worth showing) and was heard recently.
func (m *Manager) deviceLocked(now time.Time) *DeviceView {
	lp := m.drivingProbeLocked(now)
	if lp == nil || lp.P.Prediction == nil || now.Sub(lp.Seen) > freshFor {
		return nil
	}
	pr := lp.P.Prediction
	if pr.State == "" || pr.State == "not_inserted" {
		return nil
	}
	d := &DeviceView{State: pr.State, SetPointF: pr.SetPointF}
	if pr.State == "predicting" && pr.Seconds > 0 {
		rs := float64(pr.Seconds)
		eta := now.Add(time.Duration(pr.Seconds) * time.Second)
		d.RemainingS, d.ETA = &rs, &eta
	}
	return d
}

// ProbeOption is a probe the start form can offer.
type ProbeOption struct {
	Serial      string  `json:"serial"`
	ProbeID     int     `json:"probe_id"`
	CoreF       float64 `json:"core_f"`
	Fresh       bool    `json:"fresh"`        // heard in the last minute
	NotInserted bool    `json:"not_inserted"` // per its own status, if known
}

// ProbeView is a probe as shown on the dashboard.
type ProbeView struct {
	telemetry.Probe
	SeenAgoS float64 `json:"seen_ago_s"`
}

// ProbeDetail is everything a probe reports, for the expanded Meat tile:
// all eight sensors with their low, high and average since Since.
type ProbeDetail struct {
	Serial        string     `json:"serial"`
	ProbeID       int        `json:"probe_id"`
	TempsF        [8]float64 `json:"temps_f"`
	MinF          [8]float64 `json:"min_f"`
	MaxF          [8]float64 `json:"max_f"`
	MeanF         [8]float64 `json:"mean_f"`
	Since         time.Time  `json:"since"`
	CoreSensor    int        `json:"core_sensor"`
	SurfaceSensor int        `json:"surface_sensor"`
	AmbientSensor int        `json:"ambient_sensor"`
	NotInserted   bool       `json:"not_inserted"`
	InCook        bool       `json:"in_cook"`
	Driving       bool       `json:"driving"`
	BatteryLow    bool       `json:"battery_low"`
}

// GaugeView is a Gauge heard in the last few minutes.
type GaugeView struct {
	telemetry.Gauge
	Fresh bool `json:"fresh"`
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
	Probes      []ProbeOption       `json:"probes"`
	Engine      *EngineView         `json:"engine,omitempty"`
	Gauges      []GaugeView         `json:"gauges"`
	Details     []ProbeDetail       `json:"probe_details"`
	Cook        *store.Cook         `json:"cook,omitempty"`
	ElapsedS    float64             `json:"elapsed_s"`
	Estimate    *estimator.Estimate `json:"estimate,omitempty"`
	Device      *DeviceView         `json:"combustion,omitempty"` // the probe's own prediction
	Spritzes    []time.Time         `json:"spritzes"`
	Correction  *CorrectionView     `json:"correction,omitempty"`
}

// CorrectionView is how the correction model is doing.
type CorrectionView struct {
	On     bool `json:"on"`
	NCooks int  `json:"n_cooks"`
	Need   int  `json:"need"`
}

// State returns the current snapshot.
func (m *Manager) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	s := State{Now: now, Source: m.cfg.SourceName, Current: m.currentLocked(now), Probes: []ProbeOption{}, Spritzes: append([]time.Time{}, m.spritzes...)}
	if c := m.correction; c != nil {
		s.Correction = &CorrectionView{On: c.On, NCooks: c.NCooks, Need: c.Need}
	}
	if !m.lastReading.IsZero() {
		t := m.lastReading
		s.LastReading = &t
		s.Connected = now.Sub(t) < 30*time.Second
	}
	if lp := m.drivingProbeLocked(now); lp != nil {
		s.Probe = &ProbeView{Probe: lp.P, SeenAgoS: now.Sub(lp.Seen).Seconds()}
	}
	for serial, lp := range m.probes {
		if now.Sub(lp.Seen) < 5*time.Minute {
			s.Probes = append(s.Probes, ProbeOption{
				Serial: serial, ProbeID: lp.P.ProbeID, CoreF: lp.P.CoreF,
				Fresh: now.Sub(lp.Seen) < freshFor, NotInserted: notInserted(lp),
			})
		}
	}
	sort.Slice(s.Probes, func(i, j int) bool {
		if s.Probes[i].ProbeID != s.Probes[j].ProbeID {
			return s.Probes[i].ProbeID < s.Probes[j].ProbeID
		}
		return s.Probes[i].Serial < s.Probes[j].Serial
	})
	if e := m.engine; e != nil && now.Sub(e.Seen) < 5*time.Minute {
		v := &EngineView{Engine: e.E, SeenAgoS: now.Sub(e.Seen).Seconds()}
		if !e.FanSeen.IsZero() {
			v.FanSeenAgoS = f64(now.Sub(e.FanSeen).Seconds())
		}
		s.Engine = v
	}
	s.Details = m.probeDetailsLocked(now)
	s.Gauges = []GaugeView{}
	for _, lg := range m.gauges {
		if now.Sub(lg.Seen) < 5*time.Minute {
			s.Gauges = append(s.Gauges, GaugeView{Gauge: lg.G, Fresh: now.Sub(lg.Seen) < freshFor})
		}
	}
	sort.Slice(s.Gauges, func(i, j int) bool { return s.Gauges[i].Serial < s.Gauges[j].Serial })
	if m.active != nil {
		c := *m.active
		s.Cook = &c
		s.ElapsedS = now.Sub(c.StartedAt).Seconds()
		if m.estimate != nil {
			e := *m.estimate
			s.Estimate = &e
		}
		s.Device = m.deviceLocked(now)
	}
	return s
}

// Series returns the active cook's data points (or the recent window).
func (m *Manager) Series() []store.Reading {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Reading{}, m.series...) // [] not null when empty
}

// Predictions returns the active cook's estimate history: one snapshot a
// minute, as stored for calibration.
func (m *Manager) Predictions() []store.Prediction {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Prediction{}, m.preds...)
}

// Subscribe registers for server-sent events. Call the returned function to
// unsubscribe. The channel is closed if the client falls too far behind (see
// publish): it should subscribe again and reload.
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
		default: // a client that isn't keeping up (a sleeping phone)
			// The next state replaces a missed one, but a missed point or
			// prediction would leave a hole in the chart: cut the client
			// off, so that it reconnects and loads the whole series.
			if event != "state" {
				delete(m.subs, ch)
				close(ch)
			}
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
	Name     string  `json:"name"`
	Meat     string  `json:"meat"`
	WeightLb float64 `json:"weight_lb"`
	// ThicknessIn is the thickest part, bone not counted; 0 = not measured.
	ThicknessIn float64 `json:"thickness_in"`
	TargetF     float64 `json:"target_f"`
	PitF        float64 `json:"pit_f"`
	// ProbeSerials are the probes in the meat (several = different spots in
	// the same cut; the coldest drives the estimate). Empty: every probe
	// heard at the start. ProbeSerial is the older single-probe form.
	ProbeSerials []string `json:"probe_serials"`
	ProbeSerial  string   `json:"probe_serial"`
	Notes        string   `json:"notes"`
}

const maxProbes = 8 // a MeatNet network carries at most 8 probes

// checkThickness accepts 0 (not measured) or, for a cut that uses it, a
// plausible thickness.
func checkThickness(p estimator.Preset, in float64) error {
	if in != 0 && p.ThicknessIn == 0 {
		return invalid("thickness isn't used for %s", strings.ToLower(p.Name))
	}
	if in == 0 || (in >= estimator.MinThicknessIn && in <= estimator.MaxThicknessIn) {
		return nil
	}
	return invalid("thickness must be between %g and %g inches", estimator.MinThicknessIn, estimator.MaxThicknessIn)
}

func (r *StartRequest) normalise() (estimator.Preset, error) {
	p, ok := estimator.Lookup(r.Meat)
	if !ok {
		return p, invalid("unknown meat type %q", r.Meat)
	}
	if r.WeightLb <= 0 || r.WeightLb > 60 {
		return p, invalid("weight must be between 0 and 60 lb")
	}
	if err := checkThickness(p, r.ThicknessIn); err != nil {
		return p, err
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
	if r.ProbeSerial != "" {
		r.ProbeSerials = append(r.ProbeSerials, r.ProbeSerial)
	}
	seen := map[string]bool{}
	var serials []string
	for _, s := range r.ProbeSerials {
		s = strings.ToUpper(strings.TrimSpace(s))
		if s == "" || seen[s] {
			continue
		}
		if len(s) > 16 || strings.ContainsAny(s, ", ") {
			return p, invalid("invalid probe serial %q", s)
		}
		seen[s] = true
		serials = append(serials, s)
	}
	if len(serials) > maxProbes {
		return p, invalid("at most %d probes", maxProbes)
	}
	r.ProbeSerials, r.ProbeSerial = serials, ""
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
	prof := estimator.Profile{Meat: r.Meat, WeightLb: r.WeightLb, ThicknessIn: r.ThicknessIn, TargetF: r.TargetF, PitF: r.PitF, StartedAt: now}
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
	if len(r.ProbeSerials) == 0 {
		// Every probe in the meat right now (usually just the one).
		for _, lp := range m.inUseLocked(now) {
			r.ProbeSerials = append(r.ProbeSerials, lp.P.Serial)
		}
		sort.Strings(r.ProbeSerials)
	}
	prm := m.paramsFor(r.Meat)
	plan := estimator.Plan(estimator.Profile{Meat: r.Meat, WeightLb: r.WeightLb, ThicknessIn: r.ThicknessIn, TargetF: r.TargetF, PitF: r.PitF, StartedAt: now}, prm, 0, now)
	c := &store.Cook{
		Name: r.Name, Meat: r.Meat, WeightLb: r.WeightLb, ThicknessIn: r.ThicknessIn, TargetF: r.TargetF, PitF: r.PitF,
		ProbeSerial: strings.Join(r.ProbeSerials, ","), Source: m.cfg.SourceName, Notes: r.Notes, StartedAt: now,
		InitialEstimateS: f64(plan.RemainingS),
	}
	if err := m.st.CreateCook(ctx, c); err != nil {
		m.mu.Unlock()
		if errors.Is(err, store.ErrCookActive) { // started by another mise on this database
			return nil, conflict("a cook is already in progress")
		}
		return nil, err
	}
	m.active = c
	for _, lp := range m.probes {
		lp.resetStats(now) // the detail view's low/high/average: this cook only
	}
	m.series = nil
	m.spritzes = nil
	m.preds = nil
	m.lastPoint, m.lastEst, m.lastPred = time.Time{}, time.Time{}, time.Time{}
	m.shown, m.shownAt, m.reachedByPull = estimator.Estimate{}, time.Time{}, false
	m.estimate = &plan
	m.mu.Unlock()

	if m.cfg.CookAware != nil {
		m.cfg.CookAware.CookStarted(source.CookInfo{Meat: c.Meat, WeightLb: c.WeightLb, ThicknessIn: c.ThicknessIn, TargetF: c.TargetF, PitF: c.PitF, Carryover: c.Carryover})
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
	m.shownAt = time.Time{} // and show the change at once
	m.maybeEstimateLocked(t)
	m.mu.Unlock()
	if m.cfg.CookAware != nil {
		m.cfg.CookAware.Wrapped()
	}
	m.notify(true)
	return nil
}

// SetCarryover switches carryover on or off for the active cook: on, the
// cook ends at the pull temperature and the core coasts to the target while
// resting; off, it ends at the target.
func (m *Manager) SetCarryover(ctx context.Context, on bool) error {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return conflict("no cook in progress")
	}
	if m.active.Carryover == on {
		m.mu.Unlock()
		return nil
	}
	updated := *m.active
	updated.Carryover = on
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	if err := m.st.UpdateCook(pctx, &updated); err != nil {
		m.mu.Unlock()
		return err
	}
	m.active.Carryover = on
	m.lastEst, m.shownAt = time.Time{}, time.Time{} // re-estimate and show it at once
	m.maybeEstimateLocked(m.now())
	m.mu.Unlock()
	if ca, ok := m.cfg.CookAware.(source.CarryoverAware); ok {
		ca.CarryoverSet(on)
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
		if a, ok := estimator.Analyze(history(&snap, series, spritzes, nil)); ok {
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
	m.series, m.preds = nil, nil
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
	m.retrainMu.Lock()
	defer m.retrainMu.Unlock()
	if err := m.retrainAnimal(ctx, p.Animal); err != nil {
		return err
	}
	return m.retrainCorrection(ctx)
}

// history is a finished cook as the estimator learns from it.
func history(c *store.Cook, rs []store.Reading, spritzes []time.Time, preds []store.Prediction) estimator.CookHistory {
	return estimator.CookHistory{
		Meat: c.Meat, WeightLb: c.WeightLb, ThicknessIn: c.ThicknessIn, TargetF: c.TargetF, PitF: c.PitF,
		Carryover: c.Carryover, StartedAt: c.StartedAt, TargetReachedAt: *c.TargetReachedAt, WrappedAt: c.WrappedAt,
		Samples: store.Samples(rs), Spritzes: spritzes, Predictions: store.Records(preds),
	}
}

// loadHistory reads a finished cook's readings, spritzes and predictions.
func (m *Manager) loadHistory(ctx context.Context, c *store.Cook) (estimator.CookHistory, error) {
	var none estimator.CookHistory
	rs, err := m.st.Readings(ctx, c.ID)
	if err != nil {
		return none, err
	}
	sp, err := m.st.Events(ctx, c.ID, store.EventSpritz)
	if err != nil {
		return none, err
	}
	preds, err := m.st.Predictions(ctx, c.ID)
	if err != nil {
		return none, err
	}
	return history(c, rs, sp, preds), nil
}

// learnInputs pairs cooks with their analyses, redoing the ones an older
// version made. Only withReadings do the histories carry the readings.
func (m *Manager) learnInputs(ctx context.Context, cooks []store.Cook, withReadings bool) ([]estimator.LearnInput, error) {
	var inputs []estimator.LearnInput
	for i := range cooks {
		c := &cooks[i]
		stale := c.Analysis == nil || c.Analysis.Version < estimator.AnalysisVersion
		var h estimator.CookHistory
		if stale || withReadings {
			var err error
			if h, err = m.loadHistory(ctx, c); err != nil {
				return nil, err
			}
		} else {
			preds, err := m.st.Predictions(ctx, c.ID)
			if err != nil {
				return nil, err
			}
			h = history(c, nil, nil, preds)
		}
		if stale {
			a, ok := estimator.Analyze(h)
			if !ok {
				continue
			}
			c.Analysis = &a
			if err := m.st.UpdateCook(ctx, c); err != nil {
				return nil, err
			}
		}
		if !withReadings {
			h.Samples = nil
		}
		inputs = append(inputs, estimator.LearnInput{Analysis: *c.Analysis, History: h})
	}
	return inputs, nil
}

// retrainAnimal re-learns one meat type. The caller holds retrainMu.
func (m *Manager) retrainAnimal(ctx context.Context, animal string) error {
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
	inputs, err := m.learnInputs(ctx, cooks, false) // newest first
	if err != nil {
		return err
	}
	// The shared factors (all cuts) are the prior for cuts with no cooks of
	// their own.
	af := estimator.LearnAnimal(inputs)
	learned := map[string]estimator.Params{}
	var drop []string
	for _, cut := range cuts {
		if !slices.ContainsFunc(inputs, func(in estimator.LearnInput) bool { return in.History.Meat == cut }) {
			drop = append(drop, cut)
			continue
		}
		learned[cut] = estimator.ParamsFrom(cut, inputs)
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

// retrainCorrection retrains the correction model on the latest cooks of
// every cut. The caller holds retrainMu.
func (m *Manager) retrainCorrection(ctx context.Context) error {
	cooks, err := m.st.LearnableCooksIn(ctx, estimator.PresetIDs(), m.cfg.LearnFromSim)
	if err != nil {
		return err
	}
	if len(cooks) > estimator.MaxCorrectionCooks {
		cooks = cooks[:estimator.MaxCorrectionCooks]
	}
	inputs, err := m.learnInputs(ctx, cooks, true)
	if err != nil {
		return err
	}
	c := estimator.TrainCorrection(inputs)
	if err := m.st.SaveCorrection(ctx, c); err != nil {
		return err
	}
	m.mu.Lock()
	m.correction = &c
	m.mu.Unlock()
	m.log.Info("correction model trained", "cooks", c.NCooks, "on", c.On,
		"error_before_pct", math.Round(c.ErrBefore*10)/10, "error_after_pct", math.Round(c.ErrAfter*10)/10)
	return nil
}

// RetrainAll re-learns every meat type and the correction model.
func (m *Manager) RetrainAll(ctx context.Context) error {
	m.retrainMu.Lock()
	defer m.retrainMu.Unlock()
	for _, a := range estimator.Animals {
		if err := m.retrainAnimal(ctx, a); err != nil {
			return err
		}
	}
	return m.retrainCorrection(ctx)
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

// CookEdit is a change to a cook's details; nil fields stay as they are.
type CookEdit struct {
	Name        *string  `json:"name"`
	Notes       *string  `json:"notes"`
	ThicknessIn *float64 `json:"thickness_in"` // 0: not measured
}

// UpdateCookInfo edits a cook. A new thickness re-estimates a cook in
// progress, and for a finished one redoes what was learned from it.
func (m *Manager) UpdateCookInfo(ctx context.Context, id int64, ed CookEdit) (*store.Cook, error) {
	c, relearn, err := m.editCook(ctx, id, ed)
	if err != nil {
		return nil, err
	}
	if relearn {
		return m.reanalyse(ctx, id)
	}
	if ed.ThicknessIn != nil {
		m.notify(true)
	}
	return c, nil
}

// reanalyse redoes a finished cook's analysis and retrains.
func (m *Manager) reanalyse(ctx context.Context, id int64) (*store.Cook, error) {
	c, err := m.st.GetCook(ctx, id)
	if err != nil {
		return nil, err
	}
	h, err := m.loadHistory(ctx, c)
	if err != nil {
		return nil, err
	}
	if a, ok := estimator.Analyze(h); ok {
		m.mu.Lock()
		if c, err = m.st.GetCook(ctx, id); err == nil {
			c.Analysis = &a
			err = m.st.UpdateCook(ctx, c)
		}
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	return c, m.Retrain(ctx, c.Meat)
}

// editCook saves the edit, and says whether the cook has to be learned from
// again.
func (m *Manager) editCook(ctx context.Context, id int64, ed CookEdit) (_ *store.Cook, relearn bool, _ error) {
	name, notes := ed.Name, ed.Notes
	m.mu.Lock()
	defer m.mu.Unlock()
	var updated store.Cook
	isActive := m.active != nil && m.active.ID == id
	if isActive {
		updated = *m.active
	} else {
		c, err := m.st.GetCook(ctx, id)
		if err != nil {
			return nil, false, err
		}
		updated = *c
	}
	if name != nil {
		n := strings.TrimSpace(*name)
		if n == "" || utf8.RuneCountInString(n) > maxNameLen {
			return nil, false, invalid("name must be 1 to %d characters", maxNameLen)
		}
		updated.Name = n
	}
	if notes != nil {
		if utf8.RuneCountInString(*notes) > maxNotesLen {
			return nil, false, invalid("notes must be at most %d characters", maxNotesLen)
		}
		updated.Notes = *notes
	}
	resized := ed.ThicknessIn != nil && *ed.ThicknessIn != updated.ThicknessIn
	if resized {
		p, _ := estimator.Lookup(updated.Meat)
		if err := checkThickness(p, *ed.ThicknessIn); err != nil {
			return nil, false, err
		}
		updated.ThicknessIn = *ed.ThicknessIn
	}
	if err := m.st.UpdateCook(ctx, &updated); err != nil {
		return nil, false, err
	}
	if isActive {
		*m.active = updated
		if resized {
			m.lastEst, m.shownAt = time.Time{}, time.Time{} // re-estimate and show it at once
			m.maybeEstimateLocked(m.now())
		}
	}
	return &updated, resized && !isActive && updated.TargetReachedAt != nil, nil
}
