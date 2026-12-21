package estimator

import (
	"math"
	"testing"
	"time"
)

// A stall that runs long should be expected to run longer, not to end any
// minute now: the old fixed floor said "12% left" however long it went on.
func TestLongStallKeepsItsUncertainty(t *testing.T) {
	const total, sd = 200.0, 0.4
	atStart := stallLeft(total, sd, 0, 0)
	if math.Abs(atStart-total) > 1 {
		t.Errorf("median stall from the start should be the expected %v, got %.0f", total, atStart)
	}
	half := stallLeft(total, sd, total/2, 0)
	over := stallLeft(total, sd, 1.5*total, 0)
	way := stallLeft(total, sd, 2*total, 0)
	t.Logf("median minutes left: at start %.0f, half-way %.0f, 1.5x %.0f, 2x %.0f", atStart, half, over, way)
	if half >= atStart || half < 0.3*total {
		t.Errorf("half-way through, about half should be left: %.0f", half)
	}
	if over < 0.25*total || way < 0.9*over {
		t.Errorf("an overlong stall should keep a real remaining time: 1.5x %.0f, 2x %.0f", over, way)
	}
	// The spread of what's left stays wide rather than collapsing.
	lo, hi := stallLeft(total, sd, 1.5*total, -1.28), stallLeft(total, sd, 1.5*total, 1.28)
	if hi-lo < 0.3*total {
		t.Errorf("P10-P90 of an overlong stall's remainder is too narrow: %.0f-%.0f", lo, hi)
	}
}

// A lid opening or pit dip inside a fitting stretch, not just at its ends,
// keeps that stretch out of the heating fit.
func TestLidOpeningInsideAStretchIsSkipped(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	mk := func(pits []float64, lid int) []bin {
		var out []bin
		for i, p := range pits {
			out = append(out, bin{t: t0.Add(time.Duration(i) * time.Minute), core: 100 + float64(i), pit: p, hasP: true, lid: i == lid})
		}
		return out
	}
	steady := []float64{250, 251, 249, 250, 252, 250}
	dipped := []float64{250, 251, 190, 205, 240, 250}
	if disturbed(mk(steady, -1)) {
		t.Error("a steady pit was treated as disturbed")
	}
	if !disturbed(mk(dipped, -1)) {
		t.Error("a mid-stretch pit dip (no lid flag, as on a kamado) wasn't caught")
	}
	if !disturbed(mk(steady, 3)) {
		t.Error("an Engine lid-open flag mid-stretch wasn't caught")
	}
	ramp := []float64{150, 170, 190, 210, 230, 250} // pit still coming up to temperature
	if disturbed(mk(ramp, -1)) {
		t.Error("a pit coming up to temperature was treated as a dip")
	}
}

// The post-stall factor comes out near 1 for cooks whose heating doesn't
// change after the stall, and below 1 for slab cooks, whose dried surface
// heats faster afterwards.
func TestPostStallFactorIsMeasured(t *testing.T) {
	p, _ := Lookup("brisket")
	c, _ := synthCook("brisket", 12, 250, p.KMinutes, p.StallMinutes, 4)
	a, ok := Analyze(c)
	if !ok || a.PostStallFactor == 0 || a.PostStallFactor < 0.75 || a.PostStallFactor > 1.33 {
		t.Errorf("unchanged heating should give a factor near 1, got %.2f (ok=%v)", a.PostStallFactor, ok)
	}
	slab := slabBriskets()[0]
	a, ok = Analyze(slab.CookHistory)
	if !ok || a.PostStallFactor == 0 || a.PostStallFactor > 0.85 {
		t.Errorf("slab cook heats faster after the stall; factor should be well below 1, got %.2f", a.PostStallFactor)
	}
	// Params saved before the factor existed read as 1.
	if (Params{}).PostStall() != 1 {
		t.Error("unset post-stall factor should mean 1")
	}
}

// How heating changes after the stall is measured from each cook: slab cooks,
// whose surface dries, pick up speed (a negative slope); cooks that slow all
// the way keep a positive one. It is learned, pooled across cuts, and shapes
// the time left without changing what an unset slope means.
func TestPostStallSlopeIsLearned(t *testing.T) {
	p, _ := Lookup("brisket")
	learn := func(cooks []CookHistory) []LearnInput {
		var in []LearnInput
		for _, c := range cooks {
			a, ok := Analyze(c)
			if !ok || a.PostStallSlope == nil {
				t.Fatalf("no post-stall slope measured (ok=%v)", ok)
			}
			in = append(in, LearnInput{Analysis: a, History: c})
		}
		return in
	}
	var slabs, slowing []CookHistory
	for _, c := range slabBriskets()[:4] {
		slabs = append(slabs, c.CookHistory)
	}
	for seed := uint64(0); seed < 4; seed++ {
		c, _ := synthCook("brisket", 12, 250, p.KMinutes, p.StallMinutes, 60+seed)
		slowing = append(slowing, c)
	}
	def := DefaultParams(p)
	fast, slow := Learn("brisket", learn(slabs), def), Learn("brisket", learn(slowing), def)
	t.Logf("learned slope: slab cooks %.4f, slowing cooks %.4f", fast.PostStallSlope, slow.PostStallSlope)
	if fast.PostStallSlope > -0.002 {
		t.Errorf("slab cooks speed up after the stall; learned slope %.4f, want clearly negative", fast.PostStallSlope)
	}
	if slow.PostStallSlope < 0.001 {
		t.Errorf("cooks that keep slowing learned slope %.4f, want positive", slow.PostStallSlope)
	}
	flat, _ := Lookup("brisket_flat")
	if got := PriorFor(flat, LearnAnimal(learn(slabs))).PostStallSlope; got >= 0 || got < fast.PostStallSlope {
		t.Errorf("another beef cut should start with part of the learned slope (%.4f), got %.4f", fast.PostStallSlope, got)
	}

	// The closed form agrees with stepping through it, for either sign.
	for _, s := range []float64{-0.01, 0, 0.005} {
		sum, dT := 0.0, 0.01
		for T := 170.0; T < 203-dT/2; T += dT {
			sum += 400 * postTauScale(p, 0.007, s, T+dT/2) * dT / (250 - T - dT/2)
		}
		if got := postStallMinutes(p, 400, 0.007, s, 250, 170, 203); math.Abs(got-sum) > 0.5 {
			t.Errorf("slope %.3f: %.1f min, stepping gives %.1f", s, got, sum)
		}
	}
}

// The core's climb during the stall belongs to the stall and isn't counted
// again as heating: with the right parameters the estimate has no built-in
// lean, and the climb itself is learned from each cook.
func TestStallClimbIsNotCountedTwice(t *testing.T) {
	p, _ := Lookup("brisket")
	var bias, n float64
	var in []LearnInput
	for seed := uint64(0); seed < 6; seed++ {
		c, total := synthCook("brisket", 12, 250, p.KMinutes, p.StallMinutes, 80+seed) // climbs 6F
		for _, f := range []float64{0.3, 0.4, 0.5, 0.6} {
			now := c.StartedAt.Add(time.Duration(f*total) * time.Minute)
			left := c.TargetReachedAt.Sub(now).Seconds()
			bias += (runAt(c, 250, now).RemainingS - left) / left * 100
			n++
		}
		a, ok := Analyze(c)
		if !ok || !a.HadStall {
			t.Fatal("no stall found")
		}
		if a.StallClimbF < 3 || a.StallClimbF > 10 {
			t.Errorf("measured a climb of %.1fF, the cook had 6F", a.StallClimbF)
		}
		in = append(in, LearnInput{Analysis: a, History: c})
	}
	t.Logf("mean bias %+.1f%%", bias/n)
	if math.Abs(bias/n) > 6 { // 8.6% when the climb is counted twice
		t.Errorf("estimates lean %+.1f%% with exact parameters", bias/n)
	}
	for i := range in {
		in[i].Analysis.StallClimbF = 12
	}
	if got := Learn("brisket", in, DefaultParams(p)).StallClimb(); got < 9 || got > 12 {
		t.Errorf("six cooks climbing 12F should move the 6F default most of the way, got %.1f", got)
	}
	if got := (Params{}).StallClimb(); got != defaultStallClimbF {
		t.Errorf("params saved before the climb existed should use the default, got %.1f", got)
	}
}

// While the meat is still cold the finish time is the plan made at the
// start, not whatever the first hour of readings suggests; the live
// estimate takes over as the meat warms.
func TestEarlyEstimateHoldsThePlan(t *testing.T) {
	p, _ := Lookup("pork_shoulder")
	prm := DefaultParams(p)
	c, _ := synthCook(p.ID, 8, 250, p.KMinutes*1.3, p.StallMinutes, 5) // a slow one
	prof := Profile{Meat: p.ID, WeightLb: 8, TargetF: c.TargetF, PitF: 250, StartedAt: c.StartedAt}
	plan := Plan(prof, prm, c.Samples[0].CoreF, c.StartedAt)
	at := func(core float64) Estimate {
		var upto []Sample
		for _, s := range c.Samples {
			upto = append(upto, s)
			if s.CoreF >= core && s.T.Sub(c.StartedAt) > 20*time.Minute {
				break
			}
		}
		now := upto[len(upto)-1].T
		return Run(Input{Profile: prof, Samples: upto, Now: now, Params: prm, PitSetpointF: 250})
	}
	early := at(80)
	elapsed := early.ETA.Sub(c.StartedAt).Seconds() - early.RemainingS
	if !early.Settling || math.Abs(early.RemainingS-(plan.RemainingS-elapsed)) > 0.01*plan.RemainingS {
		t.Errorf("at 80F: settling %v, %.0f min left; the plan says %.0f", early.Settling, early.RemainingS/60, (plan.RemainingS-elapsed)/60)
	}
	if late := at(140); late.Settling {
		t.Error("at 140F the live estimate should have taken over")
	}
}

// The finish time shown moves only part of the way toward each new
// estimate: one jump of an hour shows as well under a minute at the next
// 15-second update, and most of the way after 40 minutes of it.
func TestSteadyEasesTheFinishTime(t *testing.T) {
	now := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	mk := func(left time.Duration, phase string) Estimate {
		e := Estimate{Phase: phase, RemainingS: left.Seconds(), P10S: left.Seconds() * 0.8, P90S: left.Seconds() * 1.3}
		e.setETAs(now)
		return e
	}
	shown := mk(6*time.Hour, PhaseHeating)
	at := now
	for i := 0; i < 160; i++ { // 40 minutes of updates
		at = at.Add(15 * time.Second)
		raw := mk(7*time.Hour-at.Sub(now), PhaseHeating) // finish moved an hour later
		raw.setETAs(at)
		shown = Steady(shown, at.Add(-15*time.Second), raw, at)
		if i == 0 {
			if moved := shown.ETA.Sub(now.Add(6 * time.Hour)); moved <= 0 || moved > time.Minute {
				t.Errorf("first update moved the finish by %v", moved)
			}
		}
	}
	if moved := shown.ETA.Sub(now.Add(6 * time.Hour)); moved < 45*time.Minute || moved > 55*time.Minute {
		t.Errorf("after 40 minutes the finish moved %v of the hour", moved)
	}
	if shown.P10S > shown.RemainingS || shown.P90S < shown.RemainingS {
		t.Error("range no longer brackets the estimate")
	}
	// A re-estimate with no time since the last (on a spritz) doesn't jump.
	raw := mk(9*time.Hour, PhaseHeating)
	raw.setETAs(at)
	if got := Steady(shown, at, raw, at); !got.ETA.Equal(shown.ETA) {
		t.Errorf("a same-instant re-estimate moved the finish from %v to %v", shown.ETA, got.ETA)
	}
	// Done is shown as soon as it happens.
	done := mk(0, PhaseDone)
	if got := Steady(shown, at, done, at.Add(15*time.Second)); got.Phase != PhaseDone || got.RemainingS != 0 {
		t.Errorf("done was steadied: %+v", got)
	}
}
