package estimator

import (
	"math"
	"testing"
	"time"
)

// snapshots builds one record a minute for a cook that ends at end: phase by
// minute, mise saying miseF x the actual time left (its model saying
// modelF x), and the probe saying devF x (0 = no prediction) towards devSP.
func snapshots(end time.Time, minutes int, phase func(m int) string, miseF, modelF, devF, devSP float64) []PredictionRecord {
	start := end.Add(-time.Duration(minutes) * time.Minute)
	var out []PredictionRecord
	for m := 0; m <= minutes; m++ {
		t := start.Add(time.Duration(m) * time.Minute)
		left := end.Sub(t).Seconds()
		r := PredictionRecord{T: t, Phase: phase(m), Progress: float64(m) / float64(minutes), CoreF: 100 + 103*float64(m)/float64(minutes),
			RemainingS: miseF * left, ModelRemainingS: modelF * left}
		if devF > 0 {
			d, sp := devF*left, devSP
			r.DeviceRemainingS, r.DeviceSetPointF = &d, &sp
		}
		out = append(out, r)
	}
	return out
}

func threePhases(m int) string {
	switch {
	case m < 200:
		return PhaseHeating
	case m < 300:
		return PhaseStall
	default:
		return PhasePostStall
	}
}

func TestScoreCookComparesBothPredictions(t *testing.T) {
	end := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC)
	a := ScoreCook(snapshots(end, 480, threePhases, 1.1, 1.1, 0.8, 203), end)
	if a == nil {
		t.Fatal("nothing scored")
	}
	if got := a.Overall.Mise; math.Abs(got.MeanAbsPct-10) > 0.01 || math.Abs(got.BiasPct-10) > 0.01 {
		t.Errorf("mise overall %+v, want 10%% long", got)
	}
	if got := a.Overall.Device; got == nil || math.Abs(got.BiasPct+20) > 0.01 {
		t.Errorf("Combustion overall %+v, want 20%% short", got)
	}
	if len(a.Phases) != 3 || a.Phases[1].Phase != PhaseStall || a.Phases[1].Mise.N != 100 {
		t.Errorf("phases %+v", a.Phases)
	}
	// The last 10 minutes are not scored.
	if n := a.Overall.Mise.N; n != 471 {
		t.Errorf("scored %d minutes, want 471", n)
	}
}

// Counting down to a different temperature than the cook ended at (say the
// probe was set to 203 but the meat came off at a 199 pull), its prediction
// isn't comparable and is left out.
func TestScoreCookSkipsOtherSetPoints(t *testing.T) {
	end := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC)
	a := ScoreCook(snapshots(end, 300, threePhases, 1, 1, 0.8, 210), end)
	if a.Overall.Device != nil || a.DeviceOtherTargetF != 210 {
		t.Errorf("device should be left out: %+v", a)
	}
}

// mise learns from its own (uncorrected) errors, phase by phase, shrunk
// toward no correction.
func TestSelfCorrectionIsLearned(t *testing.T) {
	end := time.Date(2026, 6, 1, 20, 0, 0, 0, time.UTC)
	// The model ran 30% short in the stall and was right otherwise; what
	// was shown (already corrected) must not matter.
	phaseShort := func(m int) string { return threePhases(m) }
	var cooks []LearnInput
	for i := 0; i < 3; i++ {
		recs := snapshots(end, 480, phaseShort, 5, 1, 0, 0)
		for j := range recs {
			if recs[j].Phase == PhaseStall {
				recs[j].ModelRemainingS *= 0.7
			}
		}
		cooks = append(cooks, LearnInput{History: CookHistory{TargetReachedAt: end, Predictions: recs}})
	}
	cal := learnCalibration(cooks)
	f := cal[PhaseStall]
	if f < 1.1 || f > 1.43 {
		t.Errorf("stall correction %.2f, want between 1 and 1/0.7, shrunk", f)
	}
	if _, ok := cal[PhaseHeating]; ok {
		t.Errorf("no heating correction expected: %v", cal)
	}
	// More cooks, closer to the full 1/0.7.
	for i := 0; i < 9; i++ {
		cooks = append(cooks, cooks[0])
	}
	if g := learnCalibration(cooks)[PhaseStall]; g <= f || g > 1/0.7+1e-9 {
		t.Errorf("12 cooks: %.2f, want above %.2f and at most %.2f", g, f, 1/0.7)
	}
}

// Run applies the correction for the phase the cook is in, and keeps the
// uncorrected model figure for learning.
func TestRunAppliesSelfCorrection(t *testing.T) {
	p, _ := Lookup("prime_rib")
	c, _ := synthCook("prime_rib", 8, 225, p.KMinutes, 0, 3)
	now := c.StartedAt.Add(c.TargetReachedAt.Sub(c.StartedAt) * 2 / 3)
	var upto []Sample
	for _, s := range c.Samples {
		if !s.T.After(now) {
			upto = append(upto, s)
		}
	}
	in := Input{Profile: Profile{Meat: c.Meat, WeightLb: 8, TargetF: c.TargetF, PitF: 225, StartedAt: c.StartedAt}, Samples: upto, Now: now, Params: DefaultParams(p)}
	plain := Run(in)
	in.Params.Calib = map[string]float64{PhaseHeating: 1.25}
	e := Run(in)
	if e.Calibration != 1.25 || math.Abs(e.RemainingS-1.25*plain.RemainingS) > 1 || e.ModelRemainingS != plain.ModelRemainingS {
		t.Errorf("corrected %.0f s (x%.2f), plain %.0f s; model %.0f vs %.0f", e.RemainingS, e.Calibration, plain.RemainingS, e.ModelRemainingS, plain.ModelRemainingS)
	}
}
