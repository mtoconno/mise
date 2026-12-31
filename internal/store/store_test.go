package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/estimator"
)

func TestRoundTripAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sub", "mise.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.UnixMilli(time.Now().UnixMilli())
	est := 3600.0
	c := &Cook{Name: "test", Meat: "brisket", WeightLb: 12, TargetF: 203, PitF: 250, Source: "ble", StartedAt: start, InitialEstimateS: &est}
	if err := s.CreateCook(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateCook(ctx, &Cook{Meat: "brisket", WeightLb: 1, TargetF: 1, PitF: 1, StartedAt: start}); err == nil {
		t.Fatal("second active cook should be rejected")
	}
	core, pit := 120.5, 251.0
	for i := 0; i < 3; i++ {
		if err := s.AddReading(ctx, c.ID, Reading{T: start.Add(time.Duration(i) * time.Minute), CoreF: &core, PitF: &pit}); err != nil {
			t.Fatal(err)
		}
	}
	reached := start.Add(2 * time.Hour)
	c.TargetReachedAt, c.EndedAt, c.Status = &reached, &reached, StatusCompleted
	c.Analysis = &estimator.CookAnalysis{KMinutes: 80, ActualMinutes: 120}
	c.ThicknessIn = 1.5
	if corr, err := s.Correction(ctx); err != nil || corr != nil {
		t.Fatalf("correction before any was saved: %+v, %v", corr, err)
	}
	for _, n := range []int{3, 14} { // the second replaces the first
		if err := s.SaveCorrection(ctx, estimator.Correction{Version: 1, On: n > 12, NCooks: n, Coef: []float64{0.1}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpdateCook(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveModel(ctx, "beef", estimator.AnimalFactors{}, map[string]estimator.Params{"brisket": {KMinutes: 80, NCooks: 1}}, nil); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Everything must survive closing and reopening the file.
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetCook(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusCompleted || !got.StartedAt.Equal(start) || got.Analysis == nil || got.Analysis.KMinutes != 80 || *got.InitialEstimateS != est || got.ThicknessIn != 1.5 {
		t.Fatalf("cook did not round-trip: %+v", got)
	}
	if corr, err := s.Correction(ctx); err != nil || corr == nil || !corr.On || corr.NCooks != 14 || len(corr.Coef) != 1 {
		t.Fatalf("correction did not round-trip: %+v, %v", corr, err)
	}
	rs, _ := s.Readings(ctx, c.ID)
	if len(rs) != 3 || *rs[2].CoreF != core {
		t.Fatalf("readings: %+v", rs)
	}
	learnable, _ := s.LearnableCooks(ctx, "brisket", false)
	if len(learnable) != 1 {
		t.Fatalf("learnable = %d", len(learnable))
	}
	params, _ := s.ModelParams(ctx)
	if params["brisket"].KMinutes != 80 {
		t.Fatalf("params: %+v", params)
	}
	if err := s.DeleteCook(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if rs, _ := s.Readings(ctx, c.ID); len(rs) != 0 {
		t.Fatal("readings should cascade-delete")
	}
}

func TestOddPathAndAtomicModelSave(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bbq #1 ?50% off", "mise.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database not at the requested path: %v", err)
	}
	af := estimator.AnimalFactors{KLog: -0.1, NCooks: 2}
	p := estimator.Params{KMinutes: 90, NCooks: 2}
	if err := s.SaveModel(ctx, "beef", af, map[string]estimator.Params{"chuck_roast": p}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveModel(ctx, "beef", af, map[string]estimator.Params{"brisket": p}, []string{"chuck_roast"}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(ctx, path) // reopen: migrations already applied
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	params, err := s.ModelParams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := params["chuck_roast"]; ok {
		t.Error("dropped cut still has params")
	}
	if params["brisket"].KMinutes != 90 {
		t.Errorf("brisket params not saved: %+v", params["brisket"])
	}
	afs, err := s.AnimalFactors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if afs["beef"].NCooks != 2 {
		t.Errorf("animal factors not saved: %+v", afs)
	}
}

func TestPerProbeTemps(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := &Cook{Name: "two probes", Meat: "brisket", WeightLb: 12, TargetF: 203, PitF: 250, Source: "ble", StartedAt: time.UnixMilli(1_700_000_000_000)}
	if err := s.CreateCook(ctx, c); err != nil {
		t.Fatal(err)
	}
	core := 171.0
	t0 := c.StartedAt.Add(time.Minute)
	if err := s.AddReading(ctx, c.ID, Reading{T: t0, CoreF: &core, Probes: map[string]float64{"A": 171, "B": 178}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddReading(ctx, c.ID, Reading{T: t0.Add(time.Minute), CoreF: &core, Probes: map[string]float64{"A": 171}}); err != nil {
		t.Fatal(err)
	}
	rs, err := s.Readings(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[0].Probes["B"] != 178 || rs[0].Probes["A"] != 171 {
		t.Fatalf("per-probe temps not round-tripped: %+v", rs)
	}
	if len(rs[1].Probes) != 1 || rs[1].Probes["A"] != 171 {
		t.Errorf("a one-entry probe map should round-trip: %+v", rs[1].Probes)
	}
}

// An imported cook's analysis is saved with it, and a second active cook is
// refused with an error callers can recognise.
func TestImportKeepsAnalysisAndOneActiveCook(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "mise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Now().Add(-10 * time.Hour)
	ic := &ImportedCook{Cook: Cook{Meat: "brisket", WeightLb: 12, TargetF: 203, PitF: 250, StartedAt: start, Analysis: &estimator.CookAnalysis{KMinutes: 80}}}
	if err := st.ImportCook(ctx, ic); err != nil {
		t.Fatal(err)
	}
	if c, err := st.GetCook(ctx, ic.Cook.ID); err != nil || c.Analysis == nil || c.Analysis.KMinutes != 80 {
		t.Errorf("imported cook %+v, %v", c, err)
	}
	mk := func() error {
		return st.CreateCook(ctx, &Cook{Meat: "brisket", WeightLb: 12, TargetF: 203, PitF: 250, StartedAt: time.Now()})
	}
	if err := mk(); err != nil {
		t.Fatal(err)
	}
	if err := mk(); !errors.Is(err, ErrCookActive) {
		t.Errorf("second active cook: %v", err)
	}
}
