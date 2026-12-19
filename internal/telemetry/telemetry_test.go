package telemetry

import (
	"math"
	"testing"

	"github.com/mtoconno/mise/internal/combustion"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestUnitConversions(t *testing.T) {
	if !near(CtoF(100), 212) || !near(CtoF(-40), -40) || !near(FtoC(32), 0) {
		t.Error("bad conversion")
	}
	for _, c := range []float64{-20, 0, 37.5, 93.3, 400} {
		if !near(FtoC(CtoF(c)), c) {
			t.Errorf("round trip %v", c)
		}
	}
}

func TestFromProbe(t *testing.T) {
	p := &combustion.ProbeData{Serial: 0x10018DD2, Mode: combustion.ModeNormal, ProbeID: 2, CoreC: 50, SurfaceC: 70, AmbientC: 120, CoreIdx: 1, SurfaceIdx: 4, AmbientIdx: 7}
	p.TempsC[0] = 50
	p.Prediction = &combustion.Prediction{State: combustion.PredPredicting, SetPointC: 95, Seconds: 3600, EstCoreC: 51}
	out := FromProbe(p)
	if out.CoreSensor != 2 || out.SurfaceSensor != 5 || out.AmbientSensor != 8 {
		t.Errorf("sensors should be 1-based T numbers: %+v", out)
	}
	if out.Serial != p.SerialString() || out.ProbeID != 2 || out.Mode != "normal" {
		t.Errorf("identity: %+v", out)
	}
	if !near(out.CoreF, 122) || !near(out.AmbientF, 248) || !near(out.TempsF[0], 122) {
		t.Errorf("temps: %+v", out)
	}
	if out.Prediction == nil || out.Prediction.State != "predicting" || out.Prediction.Seconds != 3600 || !near(out.Prediction.SetPointF, 203) {
		t.Errorf("prediction: %+v", out.Prediction)
	}
	p.Prediction = nil
	if FromProbe(p).Prediction != nil {
		t.Error("prediction invented from an advert")
	}
}

func TestFromEngine(t *testing.T) {
	st := &combustion.EngineStatus{Serial: "E1", SetPointC: 121.1, MeasuredPct: 40, ControllerState: 3, FanState: combustion.FanLidOpen}
	e := FromEngineStatus(st)
	if !e.HasStatus || e.FanPct != 40 || e.ControllerState != "observe" || !e.LidOpen {
		t.Errorf("status: %+v", e)
	}
	st.ControllerState = 99
	if FromEngineStatus(st).ControllerState != "unknown" {
		t.Error("out-of-range controller state")
	}
	a := FromEngineAdvert(&combustion.EngineAdvert{Serial: "E1", SetPointC: 100})
	if a.HasStatus || !near(a.SetPointF, 212) {
		t.Errorf("advert: %+v", a)
	}
}
