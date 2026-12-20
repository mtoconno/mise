package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/cookcsv"
	"github.com/mtoconno/mise/internal/store"
)

// writeExport writes a small finished pork shoulder cook as an export file.
func writeExport(t *testing.T, dir string) string {
	t.Helper()
	start := time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC)
	reached := start.Add(9 * time.Hour)
	c := &store.Cook{Name: "Friend's shoulder", Meat: "pork_shoulder", WeightLb: 8, TargetF: 203, PitF: 275,
		ProbeSerial: "ABCD1234", Source: "ble", Status: store.StatusCompleted, StartedAt: start, TargetReachedAt: &reached, Notes: "kamado"}
	var rs []store.Reading
	var ps []store.Prediction
	core, pit := 40.0, 275.0
	for m := 0; m <= 9*60; m++ {
		tm := start.Add(time.Duration(m) * time.Minute)
		cf, pf := core, pit
		rs = append(rs, store.Reading{T: tm, CoreF: &cf, PitF: &pf, AmbientF: &pf})
		left := reached.Sub(tm).Seconds()
		ps = append(ps, store.Prediction{T: tm, CoreF: core, Phase: "heating", RemainingS: left, P10S: left, P90S: left, ModelRemainingS: left})
		core += (pit - core) / 420
	}
	path := filepath.Join(dir, cookcsv.FileName(c))
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := cookcsv.Write(f, c, rs, ps, []time.Time{start.Add(time.Hour), start.Add(2 * time.Hour)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportCooks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := writeExport(t, dir)
	db := filepath.Join(dir, "mise.db")

	var out bytes.Buffer
	if err := importCooks(ctx, []string{"-db", db, file}, &out); err != nil {
		t.Fatalf("import: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), `imported "Friend's shoulder"`) || !strings.Contains(out.String(), "view and compare only") {
		t.Errorf("output:\n%s", out.String())
	}
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	cooks, err := st.ListCooks(ctx, 10)
	if err != nil || len(cooks) != 1 {
		t.Fatalf("cooks %v, %v", cooks, err)
	}
	c := cooks[0]
	if c.Source != "import" || !c.SkipLearning || c.Status != store.StatusCompleted || c.ProbeSerial != "probe-1" ||
		!strings.HasPrefix(c.Notes, "Imported from mise-2026-05-02-friend-s-shoulder.csv. kamado") {
		t.Errorf("imported cook %+v", c)
	}
	rs, _ := st.Readings(ctx, c.ID)
	ps, _ := st.Predictions(ctx, c.ID)
	sp, _ := st.Events(ctx, c.ID, store.EventSpritz)
	if len(rs) != 541 || len(ps) != 541 || len(sp) != 2 {
		t.Errorf("%d readings, %d predictions, %d spritzes", len(rs), len(ps), len(sp))
	}
	if c.Analysis == nil || c.Analysis.AvgPitF < 270 {
		t.Errorf("imported cook should be analysed (average pit): %+v", c.Analysis)
	}
	if l, _ := st.LearnableCooks(ctx, "pork_shoulder", false); len(l) != 0 {
		t.Error("imported without -learn, but it would train the model")
	}
	st.Close()

	// The same file again is skipped.
	out.Reset()
	if err := importCooks(ctx, []string{"-db", db, file}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "skipped, already imported") {
		t.Errorf("second import:\n%s", out.String())
	}

	// With -learn (into a fresh database) it trains the model.
	db2 := filepath.Join(dir, "learn.db")
	out.Reset()
	if err := importCooks(ctx, []string{"-db", db2, "-learn", file}, &out); err != nil {
		t.Fatalf("import -learn: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "will train the model") || !strings.Contains(out.String(), "Model retrained") {
		t.Errorf("output:\n%s", out.String())
	}
	st2, err := store.Open(ctx, db2)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if l, _ := st2.LearnableCooks(ctx, "pork_shoulder", false); len(l) != 1 {
		t.Errorf("with -learn: %d learnable cooks, want 1", len(l))
	}

	// mise retrain relearns from the same history and reports it.
	out.Reset()
	if err := retrain(ctx, []string{"-db", db2}, &out, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("retrain: %v", err)
	}
	if !strings.Contains(out.String(), "Shoulder / butt") || !strings.Contains(out.String(), " 1 cook") || !strings.Contains(out.String(), "restart") {
		t.Errorf("retrain output:\n%s", out.String())
	}
	out.Reset()
	if err := retrain(ctx, []string{"-db", filepath.Join(dir, "empty.db")}, &out, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil || !strings.Contains(out.String(), "No finished cooks") {
		t.Errorf("retrain on an empty history: %v\n%s", err, out.String())
	}

	// A file that isn't an export fails clearly, and nothing is half-imported.
	bad := filepath.Join(dir, "bad.csv")
	os.WriteFile(bad, []byte("Combustion Inc. Probe Data\n"), 0o644)
	out.Reset()
	if err := importCooks(ctx, []string{"-db", db2, bad}, &out); err == nil || !strings.Contains(out.String(), "not a mise cook export") {
		t.Errorf("bad file: err %v, output:\n%s", err, out.String())
	}
}
