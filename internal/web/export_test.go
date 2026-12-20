package web

import (
	"context"
	"encoding/csv"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/cook"
	"github.com/mtoconno/mise/internal/store"
)

func TestExportCookCSV(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mise.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err := cook.New(ctx, cook.Config{Store: st, SourceName: "ble"})
	if err != nil {
		t.Fatal(err)
	}
	h := (&Server{M: m, Store: st}).Handler()

	start := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	reached := start.Add(30 * time.Minute)
	c := &store.Cook{Name: "Saturday Brisket!", Meat: "brisket", WeightLb: 12, TargetF: 203, PitF: 250,
		ProbeSerial: "SERIAL01,SERIAL02", Source: "ble", Status: "completed", Notes: "windy, with \"quotes\"",
		StartedAt: start, TargetReachedAt: &reached}
	if err := st.CreateCook(ctx, c); err != nil {
		t.Fatal(err)
	}
	f := func(v float64) *float64 { return &v }
	for i := 0; i <= 120; i++ { // a reading every 15 s for 30 minutes
		core := 40 + float64(i)
		r := store.Reading{T: start.Add(time.Duration(i) * 15 * time.Second), CoreF: &core, PitF: f(250), AmbientF: f(242), FanPct: f(30),
			Probes: map[string]float64{"SERIAL01": core, "SERIAL02": core + 3}}
		if err := st.AddReading(ctx, c.ID, r); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 25; i++ { // one prediction snapshot a minute
		p := store.Prediction{T: start.Add(time.Duration(i) * time.Minute), CoreF: 40, Phase: "heating",
			RemainingS: 6000, ModelRemainingS: 5400, P10S: 5000, P90S: 7000}
		if i > 10 {
			p.DeviceRemainingS, p.DeviceSetPointF, p.DeviceState = f(4200), f(203), "predicting"
		}
		if err := st.AddPrediction(ctx, c.ID, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AddEvent(ctx, c.ID, store.EventSpritz, start.Add(20*time.Minute+5*time.Second)); err != nil {
		t.Fatal(err)
	}

	rec := doReq(t, h, http.MethodGet, "/api/cooks/1/export.csv", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("export = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Errorf("Content-Type %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename="mise-2026-06-01-saturday-brisket.csv"` {
		t.Errorf("Content-Disposition %q", cd)
	}
	body := rec.Body.String()
	if strings.Contains(body, "SERIAL0") {
		t.Error("the export should not contain probe serial numbers")
	}

	r := csv.NewReader(strings.NewReader(body))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		t.Fatalf("not valid CSV: %v", err)
	}
	meta := map[string]string{}
	i := 0
	for ; i < len(rows) && len(rows[i]) > 0 && rows[i][0] != "time"; i++ {
		if len(rows[i]) > 1 {
			meta[rows[i][0]] = rows[i][1]
		}
	}
	if meta["Meat"] != "brisket" || meta["Weight (lb)"] != "12.00" || meta["Probes"] != "2" || meta["Notes"] != `windy, with "quotes"` || meta["Spritzes"] != "1" {
		t.Errorf("header block %v", meta)
	}
	if i >= len(rows) {
		t.Fatal("no column header row")
	}
	cols := map[string]int{}
	for j, name := range rows[i] {
		cols[name] = j
	}
	for _, want := range []string{"time", "core_f", "pit_f", "spritz", "probe_1_core_f", "probe_2_core_f", "mise_remaining_min", "combustion_remaining_min", "combustion_set_point_f"} {
		if _, ok := cols[want]; !ok {
			t.Errorf("missing column %s in %v", want, rows[i])
		}
	}
	data := rows[i+1:]
	if len(data) != 121 {
		t.Fatalf("%d data rows, want one per reading (121)", len(data))
	}
	var preds, devs, spritzes int
	for _, d := range data {
		if d[cols["mise_remaining_min"]] != "" {
			preds++
			if d[cols["mise_remaining_min"]] != "100.0" || d[cols["mise_model_remaining_min"]] != "90.0" {
				t.Errorf("prediction row %v", d)
			}
		}
		if d[cols["combustion_remaining_min"]] != "" {
			devs++
			if d[cols["combustion_remaining_min"]] != "70.0" || d[cols["combustion_set_point_f"]] != "203.0" {
				t.Errorf("Combustion row %v", d)
			}
		}
		if d[cols["spritz"]] == "1" {
			spritzes++
		}
	}
	if preds != 25 || devs != 15 || spritzes != 1 {
		t.Errorf("each snapshot and spritz exactly once: %d predictions, %d Combustion, %d spritzes", preds, devs, spritzes)
	}
	if d := data[0]; d[cols["probe_2_core_f"]] != "43.0" {
		t.Errorf("second probe column: %v", d)
	}

	if rec := doReq(t, h, http.MethodGet, "/api/cooks/99/export.csv", "", nil); rec.Code != http.StatusNotFound {
		t.Errorf("missing cook = %d, want 404", rec.Code)
	}
}
