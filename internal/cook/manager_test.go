package cook

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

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
	if _, err := m.UpdateCookInfo(context.Background(), c.ID, &newName, nil); err == nil {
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
