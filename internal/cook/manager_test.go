package cook

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/store"
	"github.com/mtoconno/mise/internal/telemetry"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestManager(t *testing.T, clk *fakeClock) (*Manager, *store.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "mise.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := Config{Store: st, SourceName: "ble"}
	if clk != nil {
		cfg.Clock = clk
	}
	m, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	return m, st
}

func TestFinishCookDoesNotMutateMemoryOnDBError(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)

	c, err := m.StartCook(context.Background(), StartRequest{
		Meat: "brisket", WeightLb: 10, TargetF: 203, PitF: 250,
	})
	if err != nil {
		t.Fatalf("start cook: %v", err)
	}

	// Force persistence failure.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := m.FinishCook(context.Background(), false); err == nil {
		t.Fatal("expected FinishCook error when DB is closed")
	}
	s := m.State()
	if s.Cook == nil || s.Cook.ID != c.ID || s.Cook.Status != store.StatusActive {
		t.Fatalf("active cook should remain intact in memory after DB failure, got %+v", s.Cook)
	}
}

func TestFinishCookPersistsDespiteCancelledRequestContext(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)

	c, err := m.StartCook(context.Background(), StartRequest{
		Meat: "tri_tip", WeightLb: 2.5, TargetF: 135, PitF: 225,
	})
	if err != nil {
		t.Fatalf("start cook: %v", err)
	}
	clk.Advance(time.Hour)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	fin, err := m.FinishCook(cancelled, false)
	if err != nil {
		t.Fatalf("FinishCook should succeed despite cancelled request ctx: %v", err)
	}
	if fin.Status != store.StatusCompleted {
		t.Fatalf("status = %s, want completed", fin.Status)
	}
	if m.State().Cook != nil {
		t.Fatal("active cook should be cleared after FinishCook succeeds")
	}
	got, err := st.GetCook(context.Background(), c.ID)
	if err != nil {
		t.Fatalf("get cook: %v", err)
	}
	if got.Status != store.StatusCompleted || got.EndedAt == nil {
		t.Fatalf("DB cook not persisted as completed: %+v", got)
	}
}

func TestMarkWrappedAndUpdateCookInfoPreserveMemoryOnDBError(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)

	c, err := m.StartCook(context.Background(), StartRequest{
		Name: "Original", Meat: "pork_shoulder", WeightLb: 8, TargetF: 203, PitF: 250,
	})
	if err != nil {
		t.Fatalf("start cook: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	if err := m.MarkWrapped(context.Background()); err == nil {
		t.Fatal("expected MarkWrapped error when DB is closed")
	}
	if m.State().Cook.WrappedAt != nil {
		t.Fatal("WrappedAt should remain nil after DB failure")
	}

	newName := "Renamed"
	if _, err := m.UpdateCookInfo(context.Background(), c.ID, CookEdit{Name: &newName}); err == nil {
		t.Fatal("expected UpdateCookInfo error when DB is closed")
	}
	if m.State().Cook.Name != "Original" {
		t.Fatalf("Name mutated to %q despite DB failure", m.State().Cook.Name)
	}
}

func TestIngestDropsFutureTimestampAndStaleOutOfOrderUpdates(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := &fakeClock{now: base}
	m, _ := newTestManager(t, clk)

	// Far-future reading must be dropped without advancing lastReading or state.
	m.Ingest(telemetry.Reading{
		Time:  base.Add(24 * time.Hour),
		Probe: &telemetry.Probe{Serial: "P1", CoreF: 199, SurfaceF: 210, AmbientF: 250},
	})
	s := m.State()
	if s.LastReading != nil || s.Current.MeatF != nil || len(m.Series()) != 0 {
		t.Fatalf("future reading polluted state: last=%v meat=%v series=%d", s.LastReading, s.Current.MeatF, len(m.Series()))
	}

	// Normal reading at base is accepted.
	m.Ingest(telemetry.Reading{
		Time: base,
		Probe: &telemetry.Probe{
			Serial: "P1", CoreF: 150, SurfaceF: 170, AmbientF: 250,
			Prediction: &telemetry.Prediction{State: "predicting", Seconds: 3600, SetPointF: 203},
		},
		Engine: &telemetry.Engine{
			Serial: "E1", HasStatus: true, SetPointF: 250, ControlTempF: 251, ControlValid: true, FanPct: 40, FanState: "on",
		},
	})

	// Older out-of-order reading must not overwrite newer probe or engine live values.
	m.Ingest(telemetry.Reading{
		Time:   base.Add(-2 * time.Minute),
		Probe:  &telemetry.Probe{Serial: "P1", CoreF: 90, SurfaceF: 100, AmbientF: 180},
		Engine: &telemetry.Engine{Serial: "E1", HasStatus: true, SetPointF: 225, ControlTempF: 200, ControlValid: true, FanPct: 5, FanState: "off"},
	})

	s = m.State()
	if s.Current.MeatF == nil || *s.Current.MeatF != 150 {
		t.Fatalf("stale probe reading overwrote MeatF: %+v", s.Current.MeatF)
	}
	if s.Current.FanPct == nil || *s.Current.FanPct != 40 {
		t.Fatalf("stale engine reading overwrote FanPct: %+v", s.Current.FanPct)
	}
	if s.Current.PitF == nil || *s.Current.PitF != 251 {
		t.Fatalf("stale engine reading overwrote PitF: %+v", s.Current.PitF)
	}

	// Accelerated clock readings ahead of wall time are allowed as long as they match the manager's clock.
	clk.Advance(48 * time.Hour)
	m.Ingest(telemetry.Reading{
		Time:  clk.Now(),
		Probe: &telemetry.Probe{Serial: "P1", CoreF: 180, SurfaceF: 190, AmbientF: 250},
	})
	s = m.State()
	if s.Current.MeatF == nil || *s.Current.MeatF != 180 {
		t.Fatalf("reading at accelerated clock time was unexpectedly dropped: %+v", s.Current.MeatF)
	}
}

func TestConcurrentRetrainAllSafe(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, _ := newTestManager(t, clk)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.RetrainAll(context.Background()); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent RetrainAll error: %v", err)
	}
}

func probe(serial string, id int, core, ambient float64) telemetry.Reading {
	return telemetry.Reading{Probe: &telemetry.Probe{Serial: serial, ProbeID: id, Mode: "normal", CoreF: core, SurfaceF: core + 20, AmbientF: ambient}}
}

// Two probes in one cut: the coldest drives the estimate, the pit is their
// mean ambient, and each probe's temperature is recorded.
func TestTwoProbesColdestDrives(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	feed := func(flat, point float64) {
		for _, r := range []telemetry.Reading{probe("AAAA0001", 1, flat, 250), probe("BBBB0002", 2, point, 246)} {
			r.Time = clk.Now()
			m.Ingest(r)
		}
	}
	feed(60, 58)
	c, err := m.StartCook(context.Background(), StartRequest{Meat: "brisket", WeightLb: 12})
	if err != nil {
		t.Fatal(err)
	}
	if c.ProbeSerial != "AAAA0001,BBBB0002" {
		t.Fatalf("cook should use both probes heard at start, got %q", c.ProbeSerial)
	}
	clk.Advance(30 * time.Second)
	feed(171, 165) // the point (probe 2) is colder
	s := m.State()
	cur := s.Current
	if cur.MeatF == nil || *cur.MeatF != 165 || cur.ProbeSerial != "BBBB0002" {
		t.Errorf("coldest probe should drive: meat=%v probe=%s", cur.MeatF, cur.ProbeSerial)
	}
	if cur.PitF == nil || *cur.PitF != 248 || cur.PitSource != "probe_ambient" {
		t.Errorf("pit should be the mean ambient, got %v (%s)", cur.PitF, cur.PitSource)
	}
	if len(cur.Probes) != 2 || !cur.Probes[0].Driving || cur.Probes[0].ProbeID != 2 {
		t.Errorf("probe list: %+v", cur.Probes)
	}
	clk.Advance(30 * time.Second)
	feed(180, 182) // now the flat is colder
	if cur := m.State().Current; cur.ProbeSerial != "AAAA0001" || *cur.MeatF != 180 {
		t.Errorf("driving probe should follow the coldest: %+v", cur)
	}
	rs, err := st.Readings(context.Background(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs[1:] { // every point after the start has both probes
		if len(r.Probes) != 2 || *r.CoreF != min(r.Probes["AAAA0001"], r.Probes["BBBB0002"]) {
			t.Errorf("stored point: core %v probes %v", *r.CoreF, r.Probes)
		}
	}
}

// Probes out of the meat still show, but one in the meat wins over them.
func TestNotInsertedProbesStillShow(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, _ := newTestManager(t, clk)
	feed := func(serial string, id int, core float64, state string) {
		r := probe(serial, id, core, 70)
		r.Probe.Prediction = &telemetry.Prediction{State: state}
		r.Time = clk.Now()
		m.Ingest(r)
	}
	feed("AAAA0001", 1, 69, "not_inserted")
	feed("BBBB0002", 2, 73, "not_inserted")
	cur := m.State().Current
	if cur.MeatF == nil || *cur.MeatF != 69 || !cur.NotInserted || len(cur.Probes) != 2 {
		t.Fatalf("probes on the counter should still show: %+v", cur)
	}
	feed("BBBB0002", 2, 75, "warming")
	cur = m.State().Current
	if cur.MeatF == nil || *cur.MeatF != 75 || cur.NotInserted || cur.Probes != nil || cur.ProbeID != 2 {
		t.Fatalf("the inserted probe should win: %+v", cur)
	}
}

// One probe stays the simple case: no per-probe list, nothing extra stored,
// and a probe that isn't part of the cook is ignored.
func TestSingleProbeCookIgnoresOtherProbes(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	r := probe("AAAA0001", 1, 60, 250)
	r.Time = clk.Now()
	m.Ingest(r)
	c, err := m.StartCook(context.Background(), StartRequest{Meat: "brisket", WeightLb: 12, ProbeSerials: []string{"aaaa0001"}})
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	for _, r := range []telemetry.Reading{probe("AAAA0001", 1, 150, 250), probe("CCCC0003", 3, 70, 70)} { // probe 3 is in the charger
		r.Time = clk.Now()
		m.Ingest(r)
	}
	cur := m.State().Current
	if *cur.MeatF != 150 || cur.Probes != nil || *cur.PitF != 250 {
		t.Errorf("single-probe cook picked up another probe: %+v", cur)
	}
	rs, _ := st.Readings(context.Background(), c.ID)
	if rs[len(rs)-1].Probes != nil {
		t.Error("single-probe point stored a probe map")
	}
}

// The pit comes from the Engine, else a Gauge, else the probes' ambient
// sensors (which read low: they sit in the meat's evaporative cooling).
func TestGaugeIsThePitWithoutAnEngine(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	feed := func(rs ...telemetry.Reading) {
		for _, r := range rs {
			r.Time = clk.Now()
			m.Ingest(r)
		}
	}
	gauge := func(temp float64, present bool) telemetry.Reading {
		return telemetry.Reading{Gauge: &telemetry.Gauge{Serial: "GG00000001", GaugeID: 1, TempF: temp, SensorPresent: present}}
	}
	feed(probe("AAAA0001", 1, 60, 231), gauge(262, true))
	c, err := m.StartCook(context.Background(), StartRequest{Meat: "brisket", WeightLb: 12})
	if err != nil {
		t.Fatal(err)
	}
	cur := m.State().Current
	if cur.PitF == nil || *cur.PitF != 262 || cur.PitSource != "gauge" {
		t.Fatalf("pit should come from the Gauge: %v %q", cur.PitF, cur.PitSource)
	}
	clk.Advance(20 * time.Second)
	feed(gauge(263, true), probe("AAAA0001", 1, 61, 231))
	rs, _ := st.Readings(context.Background(), c.ID)
	last := rs[len(rs)-1]
	if *last.PitF != 263 || *last.AmbientF != 231 {
		t.Errorf("stored point: pit %v ambient %v", *last.PitF, *last.AmbientF)
	}

	// Sensor unplugged: back to the probes.
	clk.Advance(time.Second)
	feed(gauge(-4, false))
	if s := m.State(); s.Current.PitSource != "probe_ambient" || len(s.Gauges) != 1 || s.Gauges[0].SensorPresent {
		t.Errorf("unplugged Gauge should fall back to probe ambient: %q %+v", s.Current.PitSource, s.Gauges)
	}

	// An Engine with a live control sensor wins.
	feed(gauge(263, true), telemetry.Reading{Engine: &telemetry.Engine{Serial: "E1", HasStatus: true, ControlTempF: 250, ControlValid: true, SetPointF: 250}})
	if cur := m.State().Current; cur.PitSource != "engine" || *cur.PitF != 250 {
		t.Errorf("Engine should win: %v %q", *cur.PitF, cur.PitSource)
	}
}

// The detail view's per-sensor low/high/average cover the current cook, and
// a probe pushed into the meat after the start joins the cook.
func TestProbeDetailsAndLateProbe(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	feed := func(serial string, id int, t1 float64, state string) {
		r := probe(serial, id, t1, 240)
		for i := range r.Probe.TempsF {
			r.Probe.TempsF[i] = t1 + float64(i)*10
		}
		r.Probe.CoreSensor, r.Probe.SurfaceSensor, r.Probe.AmbientSensor = 1, 6, 8
		if state != "" {
			r.Probe.Prediction = &telemetry.Prediction{State: state}
		}
		r.Time = clk.Now()
		m.Ingest(r)
	}
	feed("AAAA0001", 1, 300, "warming") // before the cook: not counted
	c, err := m.StartCook(context.Background(), StartRequest{Meat: "brisket", WeightLb: 12})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{40, 44, 42} {
		clk.Advance(10 * time.Second)
		feed("AAAA0001", 1, v, "warming")
	}
	d := m.State().Details
	if len(d) != 1 || d[0].MinF[0] != 40 || d[0].MaxF[0] != 44 || d[0].MeanF[0] != 42 || d[0].TempsF[7] != 112 || !d[0].InCook || !d[0].Driving {
		t.Fatalf("details: %+v", d)
	}

	// A second probe on the counter doesn't join; once it's in the meat it does.
	feed("BBBB0002", 2, 70, "not_inserted")
	if got, _ := st.GetCook(context.Background(), c.ID); got.ProbeSerial != "AAAA0001" {
		t.Errorf("probe on the counter joined: %q", got.ProbeSerial)
	}
	clk.Advance(10 * time.Second)
	feed("BBBB0002", 2, 41, "warming")
	if got, _ := st.GetCook(context.Background(), c.ID); got.ProbeSerial != "AAAA0001,BBBB0002" {
		t.Errorf("inserted probe didn't join: %q", got.ProbeSerial)
	}
	if cur := m.State().Current; len(cur.Probes) != 2 || *cur.MeatF != 41 {
		t.Errorf("late probe should now count: %+v", cur)
	}
}

// The estimate is redone as readings arrive, and its history (for the
// chart's time-left line) builds up a snapshot a minute, survives a restart
// and is cleared when the cook ends.
func TestEstimateHistoryForTheChart(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	dbPath := filepath.Join(t.TempDir(), "mise.db")
	open := func() (*Manager, *store.Store) {
		st, err := store.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatal(err)
		}
		m, err := New(context.Background(), Config{Store: st, SourceName: "ble", Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		return m, st
	}
	m, st := open()
	core := 40.0
	feed := func(m *Manager, minutes int) {
		for i := 0; i < minutes*4; i++ {
			clk.Advance(15 * time.Second)
			core += (250 - core) / 150 * 0.25
			r := probe("AAAA0001", 1, core, 250)
			r.Time = clk.Now()
			m.Ingest(r)
		}
	}
	feed(m, 1)
	if _, err := m.StartCook(context.Background(), StartRequest{Meat: "prime_rib", WeightLb: 8}); err != nil {
		t.Fatal(err)
	}
	feed(m, 20)
	ps := m.Predictions()
	if len(ps) < 15 {
		t.Fatalf("%d snapshots after 20 minutes", len(ps))
	}
	if ps[len(ps)-1].RemainingS == ps[len(ps)/2].RemainingS {
		t.Error("the estimate isn't being updated")
	}
	// Carryover is off until switched on, then the cook ends at the pull.
	if e := m.State().Estimate; e == nil || e.PullF != 0 {
		t.Errorf("carryover should start off: %+v", e)
	}
	if err := m.SetCarryover(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if e := m.State().Estimate; e == nil || e.PullF == 0 || e.PullF >= e.FinalF {
		t.Errorf("prime rib should carry a pull temperature: %+v", e)
	}
	_ = st.Close()

	m, st = open()
	defer st.Close()
	if got := len(m.Predictions()); got < len(ps) {
		t.Errorf("after a restart: %d snapshots, want at least %d", got, len(ps))
	}
	if c := m.State().Cook; c == nil || !c.Carryover {
		t.Error("carryover should still be on after a restart")
	}
	if err := m.SetCarryover(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if e := m.State().Estimate; e == nil || e.PullF != 0 {
		t.Errorf("carryover off: still a pull temperature: %+v", e)
	}
	if _, err := m.FinishCook(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got := len(m.Predictions()); got != 0 {
		t.Errorf("%d snapshots left after the cook ended", got)
	}
}

// The Combustion prediction is recorded and shown beside mise's estimate
// but has no say in it: the same cook with and without one gives the same
// estimate.
func TestDevicePredictionIsSeparate(t *testing.T) {
	run := func(withDevice bool) (*Manager, func()) {
		clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
		m, st := newTestManager(t, clk)
		core := 40.0
		feed := func(minutes int) {
			for i := 0; i < minutes*4; i++ {
				clk.Advance(15 * time.Second)
				core += (250 - core) / 150 * 0.25
				r := probe("AAAA0001", 1, core, 250)
				if withDevice {
					r.Probe.Prediction = &telemetry.Prediction{State: "predicting", Seconds: 600, SetPointF: 203}
				}
				r.Time = clk.Now()
				m.Ingest(r)
			}
		}
		feed(1)
		if _, err := m.StartCook(context.Background(), StartRequest{Meat: "pork_shoulder", WeightLb: 8, TargetF: 203}); err != nil {
			t.Fatal(err)
		}
		feed(30)
		return m, func() { st.Close() }
	}
	plain, done1 := run(false)
	defer done1()
	dev, done2 := run(true)
	defer done2()

	a, b := plain.State(), dev.State()
	if a.Estimate == nil || b.Estimate == nil || a.Estimate.RemainingS != b.Estimate.RemainingS {
		t.Fatalf("the Combustion prediction changed mise's estimate: %v vs %v", a.Estimate, b.Estimate)
	}
	if a.Device != nil {
		t.Errorf("no Combustion prediction, but got %+v", a.Device)
	}
	if d := b.Device; d == nil || d.RemainingS == nil || *d.RemainingS != 600 || d.SetPointF != 203 || d.State != "predicting" {
		t.Errorf("Combustion prediction in the state: %+v", d)
	}
	ps := dev.Predictions()
	if len(ps) == 0 {
		t.Fatal("no snapshots")
	}
	last := ps[len(ps)-1]
	if last.DeviceRemainingS == nil || *last.DeviceRemainingS != 600 || last.DeviceSetPointF == nil || *last.DeviceSetPointF != 203 {
		t.Errorf("Combustion prediction not recorded: %+v", last)
	}
	// Recorded in every phase, the stall included (it used to be dropped
	// until the stall was over).
	if last.Phase == "" || last.RemainingS == *last.DeviceRemainingS {
		t.Errorf("snapshot %+v", last)
	}
	for _, p := range plain.Predictions() {
		if p.DeviceRemainingS != nil {
			t.Fatalf("a Combustion prediction appeared from nowhere: %+v", p)
		}
	}
}

// Pulling the only probe out mid-cook, whether or not the probe itself
// notices, neither ends the cook nor is stored as the meat's temperature.
func TestProbePulledMidCook(t *testing.T) {
	for _, state := range []string{"not_inserted", "warming"} {
		clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
		m, st := newTestManager(t, clk)
		core := 40.0
		feed := func(minutes int, state string, out bool) {
			for i := 0; i < minutes*4; i++ {
				clk.Advance(15 * time.Second)
				core += (250 - core) / 300 / 4
				r := probe("AAAA0001", 1, core, 250)
				if out {
					r = probe("AAAA0001", 1, 235, 250)
				}
				r.Probe.Prediction = &telemetry.Prediction{State: state}
				r.Time = clk.Now()
				m.Ingest(r)
			}
		}
		feed(1, "warming", false)
		c, err := m.StartCook(context.Background(), StartRequest{Meat: "pork_shoulder", WeightLb: 8})
		if err != nil {
			t.Fatal(err)
		}
		feed(150, "warming", false)
		feed(8, state, true)
		s := m.State()
		if s.Estimate.Phase == estimator.PhaseDone || !s.Estimate.CheckProbe {
			t.Errorf("%s: probe out: phase %s, check probe %v", state, s.Estimate.Phase, s.Estimate.CheckProbe)
		}
		if s.Current.MeatF == nil || *s.Current.MeatF != 235 {
			t.Errorf("%s: the live tile should still show what the probe reads", state)
		}
		feed(20, "warming", false)
		s = m.State()
		if s.Estimate.Phase == estimator.PhaseDone || s.Estimate.CheckProbe || s.Cook.TargetReachedAt != nil {
			t.Errorf("%s: probe back in: phase %s, check probe %v, target reached %v", state, s.Estimate.Phase, s.Estimate.CheckProbe, s.Cook.TargetReachedAt)
		}
		if state == "not_inserted" {
			rs, err := st.Readings(context.Background(), c.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rs {
				if r.CoreF != nil && *r.CoreF > 200 {
					t.Errorf("stored %.0fF as the core while the probe was out", *r.CoreF)
					break
				}
			}
		}
	}
}

func TestThicknessAndCorrection(t *testing.T) {
	ctx := context.Background()
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	if s := m.State(); s.Correction == nil || s.Correction.On || s.Correction.NCooks != 0 || s.Correction.Need == 0 {
		t.Fatalf("correction with no cooks: %+v", s.Correction)
	}

	for _, r := range []StartRequest{
		{Meat: "ribeye", WeightLb: 1.25, ThicknessIn: 0.25},
		{Meat: "ribeye", WeightLb: 1.25, ThicknessIn: 3},
		{Meat: "ribeye", WeightLb: 1.25, ThicknessIn: -1},
		{Meat: "brisket", WeightLb: 12, ThicknessIn: 2}, // not used for brisket
	} {
		if _, err := m.Plan(r); err == nil {
			t.Errorf("%s at %g in was accepted", r.Meat, r.ThicknessIn)
		}
	}

	core := 40.0
	feed := func(minutes int) {
		for range minutes * 4 {
			clk.Advance(15 * time.Second)
			core += (250 - core) / 80 / 4
			r := probe("AAAA0001", 1, core, 250)
			r.Time = clk.Now()
			m.Ingest(r)
		}
	}
	feed(1)
	c, err := m.StartCook(ctx, StartRequest{Meat: "ribeye", WeightLb: 1.25})
	if err != nil {
		t.Fatal(err)
	}
	feed(10)
	before := m.State().Estimate.RemainingS
	thick := 2.25
	if _, err := m.UpdateCookInfo(ctx, c.ID, CookEdit{ThicknessIn: &thick}); err != nil {
		t.Fatal(err)
	}
	if after := m.State().Estimate.RemainingS; after < before*1.2 {
		t.Errorf("remaining %.0f s, then %.0f s once it was measured as a thick one", before, after)
	}
	if got, _ := st.GetCook(ctx, c.ID); got.ThicknessIn != 2.25 {
		t.Errorf("saved thickness %g", got.ThicknessIn)
	}

	feed(60)
	done, err := m.FinishCook(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if done.TargetReachedAt == nil || done.Analysis == nil {
		t.Fatalf("cook not learned from: %+v", done)
	}
	if s := m.State(); s.Correction.NCooks != 1 {
		t.Errorf("correction trained on %d cooks, want 1", s.Correction.NCooks)
	}

	// Correcting the thickness afterwards redoes what the cook taught: the
	// same heating from a thinner steak means a slower one for its size.
	thick = 1.5
	fixed, err := m.UpdateCookInfo(ctx, c.ID, CookEdit{ThicknessIn: &thick})
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Analysis.KMinutes < done.Analysis.KMinutes*1.3 || fixed.Name != done.Name {
		t.Errorf("k %.0f, then %.0f after correcting the thickness", done.Analysis.KMinutes, fixed.Analysis.KMinutes)
	}
}

func TestSlowClientIsCutOffRatherThanMissingPoints(t *testing.T) {
	m, _ := newTestManager(t, nil)
	slow, cancel := m.Subscribe()
	defer cancel()
	for range 100 {
		m.publish("state", 1) // only the latest state matters: these may be dropped
	}
	n := len(slow)
	for range n {
		if _, ok := <-slow; !ok {
			t.Fatal("cut off for missing a state")
		}
	}
	for range 100 {
		m.publish("point", 1)
	}
	got := 0
	for range slow { // ends only because the channel was closed
		got++
	}
	if got == 0 || got >= 100 {
		t.Errorf("read %d points before being cut off", got)
	}
	m.publish("point", 1) // and it is gone, so this doesn't panic
	fresh, cancel2 := m.Subscribe()
	defer cancel2()
	m.publish("point", 1)
	if len(fresh) != 1 {
		t.Error("a new subscriber heard nothing")
	}
}

// A snapshot that couldn't be saved isn't shown as if it had been, and is
// tried again at the next estimate.
func TestPredictionIsRetriedWhenTheSaveFails(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	if _, err := m.StartCook(context.Background(), StartRequest{Meat: "brisket", WeightLb: 12}); err != nil {
		t.Fatal(err)
	}
	heat := func(minutes int) {
		for i := 0; i < minutes*4; i++ {
			clk.Advance(15 * time.Second)
			m.Ingest(telemetry.Reading{Time: clk.Now(), Probe: &telemetry.Probe{Serial: "P1", CoreF: 60, SurfaceF: 90, AmbientF: 240}})
			m.mu.Lock()
			m.maybeEstimateLocked(clk.Now())
			m.mu.Unlock()
		}
	}
	heat(10)
	before, last := len(m.Predictions()), m.lastPred
	if before == 0 {
		t.Fatal("no predictions recorded")
	}
	_ = st.Close()
	heat(2)
	if n := len(m.Predictions()); n != before || !m.lastPred.Equal(last) {
		t.Errorf("failed save: %d predictions (had %d), last at %v (was %v)", n, before, m.lastPred, last)
	}
}

// Once the cook has reached its target, a probe going into something else
// isn't part of it.
func TestProbeDoesNotJoinAFinishedCook(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, _ := newTestManager(t, clk)
	probe := func(sn string, core float64) {
		m.Ingest(telemetry.Reading{Time: clk.Now(), Probe: &telemetry.Probe{Serial: sn, CoreF: core, SurfaceF: core + 10, AmbientF: 240,
			Prediction: &telemetry.Prediction{State: "warming"}}})
	}
	probe("P1", 200)
	if _, err := m.StartCook(context.Background(), StartRequest{Meat: "brisket", WeightLb: 12, ProbeSerials: []string{"P1"}}); err != nil {
		t.Fatal(err)
	}
	reached := clk.Now()
	m.mu.Lock()
	m.active.TargetReachedAt = &reached
	m.mu.Unlock()
	clk.Advance(time.Minute)
	probe("P2", 40)
	if got := m.State().Cook.ProbeSerial; got != "P1" {
		t.Errorf("probes %q, want only P1", got)
	}
}

// Lifting a roast off near the end (to wrap it, say) looks like the pull. When
// it goes back on, the cook is running again and hasn't reached its target.
func TestCookResumesWhenTheMeatGoesBackOn(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	m, st := newTestManager(t, clk)
	ctx := context.Background()
	c, err := m.StartCook(ctx, StartRequest{Meat: "whole_chicken", WeightLb: 5, TargetF: 165, PitF: 300})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetCarryover(ctx, true); err != nil {
		t.Fatal(err)
	}
	core := 40.0
	run := func(minutes, ambient, perMin float64) {
		for i := 0.0; i < minutes*4; i++ {
			clk.Advance(15 * time.Second)
			core += perMin / 4
			m.Ingest(telemetry.Reading{Time: clk.Now(), Probe: &telemetry.Probe{Serial: "P1", CoreF: core, SurfaceF: core + 20, AmbientF: ambient}})
			m.mu.Lock()
			m.maybeEstimateLocked(clk.Now())
			m.mu.Unlock()
		}
	}
	run(105, 290, 1) // to 145F
	run(6, 90, 0.1)
	if s := m.State(); s.Estimate.Phase != estimator.PhaseResting || s.Cook.TargetReachedAt == nil {
		t.Fatalf("six minutes off the heat: phase %s, reached %v", s.Estimate.Phase, s.Cook.TargetReachedAt)
	}
	run(5, 290, 0.5)
	saved, err := st.GetCook(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s := m.State(); s.Estimate.Phase != estimator.PhaseHeating || s.Cook.TargetReachedAt != nil || saved.TargetReachedAt != nil {
		t.Errorf("back on the heat: phase %s, reached %v (saved %v)", s.Estimate.Phase, s.Cook.TargetReachedAt, saved.TargetReachedAt)
	}
	run(25, 290, 1)
	if s := m.State(); s.Estimate.Phase != estimator.PhaseDone || s.Cook.TargetReachedAt == nil || clk.Now().Sub(*s.Cook.TargetReachedAt) > 25*time.Minute {
		t.Errorf("at the pull temperature: phase %s, reached %v", s.Estimate.Phase, s.Cook.TargetReachedAt)
	}
}
