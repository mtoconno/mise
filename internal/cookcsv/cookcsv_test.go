package cookcsv

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/store"
)

func sampleCook() (*store.Cook, []store.Reading, []store.Prediction, []time.Time) {
	loc := time.FixedZone("PST", -8*3600)
	start := time.Date(2026, 6, 1, 10, 0, 0, 123e6, loc)
	reached, wrapped := start.Add(30*time.Minute), start.Add(20*time.Minute)
	plan := 7200.0
	c := &store.Cook{ID: 7, Name: "Saturday, \"big\" brisket", Meat: "brisket", WeightLb: 12.5, ThicknessIn: 1.75, TargetF: 203, PitF: 250,
		ProbeSerial: "SERIAL01,SERIAL02", Source: "ble", Status: store.StatusCompleted, Notes: "windy\nsecond line",
		StartedAt: start, WrappedAt: &wrapped, TargetReachedAt: &reached, InitialEstimateS: &plan, Carryover: true}
	f := func(v float64) *float64 { return &v }
	var rs []store.Reading
	for i := 0; i <= 120; i++ {
		core := 40 + float64(i)/2
		rs = append(rs, store.Reading{T: start.Add(time.Duration(i) * 15 * time.Second), CoreF: &core, SurfaceF: f(core + 30),
			AmbientF: f(240), PitF: f(251.5), SetpointF: f(250), FanPct: f(35), LidOpen: i == 40,
			Probes: map[string]float64{"SERIAL01": core, "SERIAL02": core + 2.5}})
	}
	var ps []store.Prediction
	for i := 1; i <= 25; i++ {
		p := store.Prediction{T: start.Add(time.Duration(i) * time.Minute), CoreF: 40 + float64(i)*2, Progress: float64(i) / 100,
			Phase: "heating", RemainingS: 6000, P10S: 5400, P90S: 7200, ModelRemainingS: 5700}
		if i > 10 {
			p.DeviceRemainingS, p.DeviceSetPointF, p.DeviceState = f(4200), f(203), "predicting"
		}
		ps = append(ps, p)
	}
	return c, rs, ps, []time.Time{start.Add(10 * time.Minute), start.Add(25 * time.Minute)}
}

func TestRoundTrip(t *testing.T) {
	c, rs, ps, sp := sampleCook()
	var buf bytes.Buffer
	if err := Write(&buf, c, rs, ps, sp, time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "SERIAL0") {
		t.Error("serial numbers were written")
	}
	got, err := Read(&buf)
	if err != nil {
		t.Fatal(err)
	}
	g := got.Cook
	if g.Name != c.Name || g.Meat != c.Meat || g.WeightLb != c.WeightLb || g.ThicknessIn != c.ThicknessIn || g.TargetF != c.TargetF || g.PitF != c.PitF ||
		g.Notes != c.Notes || !g.Carryover || g.Source != "ble" || g.Status != store.StatusCompleted {
		t.Errorf("cook %+v", g)
	}
	if !g.StartedAt.Equal(c.StartedAt) || !g.TargetReachedAt.Equal(*c.TargetReachedAt) || !g.WrappedAt.Equal(*c.WrappedAt) || g.EndedAt != nil {
		t.Errorf("times: started %v reached %v wrapped %v ended %v", g.StartedAt, g.TargetReachedAt, g.WrappedAt, g.EndedAt)
	}
	if g.InitialEstimateS == nil || *g.InitialEstimateS != 7200 {
		t.Errorf("plan %v", g.InitialEstimateS)
	}
	if g.ProbeSerial != "probe-1,probe-2" {
		t.Errorf("probes %q", g.ProbeSerial)
	}
	if len(got.Readings) != len(rs) {
		t.Fatalf("%d readings, want %d", len(got.Readings), len(rs))
	}
	r0, w0 := got.Readings[40], rs[40]
	if !r0.T.Equal(w0.T) || *r0.CoreF != *w0.CoreF || *r0.SurfaceF != *w0.SurfaceF || *r0.PitF != *w0.PitF ||
		*r0.FanPct != *w0.FanPct || !r0.LidOpen || r0.Probes["probe-2"] != w0.Probes["SERIAL02"] {
		t.Errorf("reading %+v, want %+v", r0, w0)
	}
	if len(got.Predictions) != len(ps) {
		t.Fatalf("%d predictions, want %d", len(got.Predictions), len(ps))
	}
	p, w := got.Predictions[20], ps[20]
	if p.Phase != w.Phase || p.RemainingS != w.RemainingS || p.P10S != w.P10S || p.P90S != w.P90S || p.ModelRemainingS != w.ModelRemainingS ||
		p.Progress != w.Progress || *p.DeviceRemainingS != *w.DeviceRemainingS || *p.DeviceSetPointF != 203 || p.DeviceState != "predicting" {
		t.Errorf("prediction %+v, want %+v", p, w)
	}
	if got.Predictions[0].DeviceRemainingS != nil {
		t.Error("a Combustion prediction appeared where there was none")
	}
	if len(got.Spritzes) != 2 || got.Spritzes[0].Sub(sp[0]).Abs() > 8*time.Second {
		t.Errorf("spritzes %v, want near %v", got.Spritzes, sp)
	}
}

func TestReadRejectsOtherFiles(t *testing.T) {
	c, rs, ps, sp := sampleCook()
	var buf bytes.Buffer
	if err := Write(&buf, c, rs, ps, sp, time.Now()); err != nil {
		t.Fatal(err)
	}
	good := buf.String()
	for name, in := range map[string]string{
		"not an export":   "Combustion Inc. Probe Data\nApp: iOS\n",
		"newer version":   strings.Replace(good, "Export version,1", "Export version,99", 1),
		"unknown meat":    strings.Replace(good, "Meat,brisket", "Meat,dragon", 1),
		"no readings":     good[:strings.Index(good, "time,")+len(strings.SplitN(good[strings.Index(good, "time,"):], "\n", 2)[0])+1],
		"bad start time":  strings.Replace(good, "Started,2026", "Started,yesterday-2026", 1),
		"weight NaN":      replaceField(good, "Weight (lb)", "NaN"),
		"weight Inf":      replaceField(good, "Weight (lb)", "Inf"),
		"target Inf":      replaceField(good, "Target (F)", "+Inf"),
		"pit -Inf":        replaceField(good, "Pit plan (F)", "-Inf"),
		"too many probes": replaceField(good, "Probes", "2000000000"),
		"reading NaN":     "mise cook export\nMeat,brisket\nWeight (lb),12\nTarget (F),203\nStarted,2026-05-02T09:00:00Z\n\ntime,core_f\n2026-05-02T09:00:00Z,NaN\n",
		"probe Inf":       "mise cook export\nMeat,brisket\nWeight (lb),12\nTarget (F),203\nStarted,2026-05-02T09:00:00Z\n\ntime,core_f,probe_1_core_f\n2026-05-02T09:00:00Z,40,Inf\n",
	} {
		if _, err := Read(strings.NewReader(in)); err == nil {
			t.Errorf("%s: read without an error", name)
		}
	}
}

// replaceField sets one value in an export's header block.
func replaceField(file, name, value string) string {
	i := strings.Index(file, "\n"+name+",") + 1
	end := i + strings.Index(file[i:], "\n")
	return file[:i] + name + "," + value + file[end:]
}

// A probe with its own column belongs to the cook even if the header counts
// fewer.
func TestReadCountsProbeColumns(t *testing.T) {
	in := "mise cook export\nMeat,brisket\nWeight (lb),12\nTarget (F),203\nStarted,2026-05-02T09:00:00Z\nProbes,1\n\n" +
		"time,core_f,probe_1_core_f,probe_3_core_f\n2026-05-02T09:00:00Z,40,40,45\n"
	got, err := Read(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if got.Cook.ProbeSerial != "probe-1,probe-2,probe-3" || got.Readings[0].Probes["probe-3"] != 45 {
		t.Errorf("probes %q, reading %v", got.Cook.ProbeSerial, got.Readings[0].Probes)
	}
}
