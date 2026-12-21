package estimator

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// plantedRows is a set of cooks whose misses follow truth (applied to the
// features) plus a random offset per cook and noise per checkpoint.
func plantedRows(rng *rand.Rand, n int, truth func(x []float64) float64) [][]correctionRow {
	var out [][]correctionRow
	for range n {
		off := rng.NormFloat64() * 0.1
		weight, pit := rng.NormFloat64()*0.5, rng.NormFloat64()*0.3
		var rows []correctionRow
		for j := range 10 {
			x := make([]float64, 11)
			x[j/4] = 1 // heating, then stall, then post-stall
			x[3] = -1 + 0.2*float64(j)
			x[4], x[6] = weight, pit
			x[10] = 1 - 0.2*float64(j)
			rows = append(rows, correctionRow{x, truth(x) + off + rng.NormFloat64()*0.05})
		}
		out = append(out, rows)
	}
	return out
}

func TestCorrectionTurnsOnOnlyWhenItHelps(t *testing.T) {
	falseOn, trueOn := 0, 0
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, 3))
		if c := fitCorrection(plantedRows(rng, 15, func([]float64) float64 { return 0 })); c.On {
			falseOn++
		}
		// Bigger cuts run long, by 30% at a feature value of 1.
		c := fitCorrection(plantedRows(rng, 15, func(x []float64) float64 { return 0.3 * x[4] }))
		if c.On {
			trueOn++
		}
	}
	if trueOn < 34 {
		t.Errorf("a clear pattern was picked up in only %d of 40 histories", trueOn)
	}
	if falseOn > 2 {
		t.Errorf("turned on for %d of 40 histories with nothing to learn", falseOn)
	}
	// However clear the pattern, not before there are enough cooks.
	rng := rand.New(rand.NewPCG(1, 3))
	if c := fitCorrection(plantedRows(rng, correctionMinCooks-1, func(x []float64) float64 { return 0.3 * x[4] })); c.On {
		t.Error("turned on with too few cooks")
	}
}

func TestTrainCorrectionFromCooks(t *testing.T) {
	var in []LearnInput
	for i := range 14 {
		meat, w := "tri_tip", 2.5
		if i%2 == 1 {
			meat, w = "pork_loin", 4
		}
		p, _ := Lookup(meat)
		c, _ := synthCook(meat, w, p.PitF, p.KMinutes*1.1, 0, uint64(i+1))
		a, ok := Analyze(c)
		if !ok {
			t.Fatalf("cook %d: not analysed", i)
		}
		in = append(in, LearnInput{a, c})
	}
	if c := TrainCorrection(in[:5]); c.On || c.NCooks != 5 || c.Need != correctionMinCooks {
		t.Errorf("5 cooks: %+v", c)
	}
	c := TrainCorrection(in)
	if c.NCooks != 14 || len(c.Coef) == 0 || c.ErrBefore <= 0 {
		t.Errorf("14 cooks: %+v", c)
	}
	// These cooks follow the estimator's own equations: nothing to correct.
	if c.On {
		t.Errorf("turned on with nothing to correct: %.1f%% -> %.1f%%", c.ErrBefore, c.ErrAfter)
	}
}

func TestCorrectionIsAppliedOnTopOfTheModel(t *testing.T) {
	p, _ := Lookup("pork_loin")
	c, total := synthCook(p.ID, 4, p.PitF, p.KMinutes, 0, 5)
	at := func(frac float64, corr *Correction) Estimate {
		now := c.StartedAt.Add(time.Duration(frac * total * float64(time.Minute)))
		n := 0
		for n < len(c.Samples) && !c.Samples[n].T.After(now) {
			n++
		}
		return Run(Input{Profile: Profile{Meat: p.ID, WeightLb: 4, TargetF: p.TargetF, PitF: p.PitF, StartedAt: c.StartedAt},
			Samples: c.Samples[:n:n], Now: now, Params: DefaultParams(p), Correction: corr})
	}
	coef := make([]float64, 11)
	coef[0] = 0.2 // heating runs 22% long
	on := &Correction{Version: CorrectionVersion, On: true, Coef: coef}
	plain, got := at(0.6, nil), at(0.6, on)
	if want := plain.RemainingS * math.Exp(0.2); math.Abs(got.RemainingS-want) > 1 || math.Abs(got.Correction-math.Exp(0.2)) > 1e-9 {
		t.Errorf("remaining %.0f s, want %.0f (factor %.3f)", got.RemainingS, want, got.Correction)
	}
	if got.ModelRemainingS != plain.ModelRemainingS {
		t.Error("the correction changed the figure learning is scored on")
	}
	if early := at(0.1, on); early.Correction != 0 {
		t.Errorf("applied before the live fit is in charge: %.3f", early.Correction)
	}
	coef[0] = 5
	if wild := at(0.6, on); wild.Correction > math.Exp(correctionMaxLog)+1e-9 {
		t.Errorf("factor %.2f is over the limit", wild.Correction)
	}
	coef[0] = 0.2
	for name, off := range map[string]*Correction{
		"off":           {Version: CorrectionVersion, Coef: coef},
		"other version": {Version: CorrectionVersion + 1, On: true, Coef: coef},
	} {
		if e := at(0.6, off); e.RemainingS != plain.RemainingS || e.Correction != 0 {
			t.Errorf("%s: still applied", name)
		}
	}
}

func TestThickness(t *testing.T) {
	plan := func(meat string, thick float64) float64 {
		p, _ := Lookup(meat)
		return Plan(Profile{Meat: meat, WeightLb: p.DefaultWeight, ThicknessIn: thick, TargetF: p.TargetF, PitF: p.PitF}, DefaultParams(p), 38, time.Time{}).RemainingS / 60
	}
	for _, meat := range []string{"steak", "ribeye", "ribeye_bone_in", "salmon"} {
		p, _ := Lookup(meat)
		thin, usual, thick := plan(meat, 1), plan(meat, p.ThicknessIn), plan(meat, 2.5)
		if !(thin < usual && usual < thick) {
			t.Errorf("%s: 1 in %.0f min, usual %.0f, 2.5 in %.0f", meat, thin, usual, thick)
		}
		if none := plan(meat, 0); math.Abs(none-usual) > 1 {
			t.Errorf("%s: not measured %.0f min, usual thickness %.0f", meat, none, usual)
		}
	}
	if a, b := plan("brisket", 0), plan("brisket", 5); a != b {
		t.Errorf("brisket: thickness changed the plan (%.0f to %.0f min)", a, b)
	}

	// Steaks of different thickness teach the same coefficient, so a thick
	// one doesn't make the next thin one look slow.
	p, _ := Lookup("ribeye")
	for _, thick := range []float64{1, 1.5, 2, 2.5} {
		c, _ := synthCook(p.ID, 1.25, p.PitF, p.KMinutes*p.ThicknessFactor(1.25, thick), 0, 9)
		c.ThicknessIn = thick
		a, ok := Analyze(c)
		if !ok {
			t.Errorf("%.2f in: not analysed", thick)
			continue
		}
		if r := a.KMinutes / p.KMinutes; r < 0.85 || r > 1.15 {
			t.Errorf("%.2f in: learned k is %.2f of the true one", thick, r)
		}
	}
}
