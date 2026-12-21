package estimator

import (
	"math"
	"os"
	"testing"
	"time"
)

// shoulderWithProbe is a pork shoulder cook whose core readings are replaced
// from 4 hours in, for as long as f returns true.
func shoulderWithProbe(f func(minsOut, real float64) (float64, bool)) (CookHistory, time.Time) {
	p, _ := Lookup("pork_shoulder")
	c, _ := synthCook(p.ID, 8, 250, p.KMinutes, p.StallMinutes, 3)
	from := c.StartedAt.Add(4 * time.Hour)
	for i, s := range c.Samples {
		if s.T.Before(from) {
			continue
		}
		if v, ok := f(s.T.Sub(from).Minutes(), s.CoreF); ok {
			c.Samples[i].CoreF = v
		}
	}
	return c, from
}

func runAt(c CookHistory, pit float64, now time.Time) Estimate {
	p, _ := Lookup(c.Meat)
	var ss []Sample
	for _, s := range c.Samples {
		if s.T.After(now) {
			break
		}
		ss = append(ss, s)
	}
	return Run(Input{Profile: Profile{Meat: c.Meat, WeightLb: c.WeightLb, TargetF: c.TargetF, PitF: pit, StartedAt: c.StartedAt}, Samples: ss, Now: now, Params: DefaultParams(p)})
}

func TestProbeOutOfTheMeatIsNotDone(t *testing.T) {
	cases := []struct {
		name   string
		read   func(mins, real float64) (float64, bool)
		after  time.Duration
		check  bool // still asking for the probe to be checked
		within float64
	}{
		{"pulled for 2 min, put back", func(m, r float64) (float64, bool) { return 235, m < 2 }, 90 * time.Minute, false, 15},
		{"while it is out", func(m, r float64) (float64, bool) { return 235, true }, 2 * time.Minute, true, 15},
		{"exposed for good", func(m, r float64) (float64, bool) { return 240, true }, 5 * time.Hour, true, 30},
		{"exposed bit by bit", func(m, r float64) (float64, bool) { return math.Min(r+3*m, 240), true }, 3 * time.Hour, true, 30},
		{"on the counter for 20 min", func(m, r float64) (float64, bool) { return 75, m < 20 }, 90 * time.Minute, false, 20},
		{"moved to a warmer spot", func(m, r float64) (float64, bool) { return r + 20, true }, 60 * time.Minute, false, 35},
	}
	for _, tc := range cases {
		c, from := shoulderWithProbe(tc.read)
		if tc.name == "on the counter for 20 min" { // its own ambient sensor is on the counter too
			for i, s := range c.Samples {
				c.Samples[i].AmbientF = 245
				if m := s.T.Sub(from).Minutes(); m >= 0 && m < 20 {
					c.Samples[i].AmbientF = 74
				}
			}
		}
		now := from.Add(tc.after)
		e := runAt(c, 250, now)
		left := c.TargetReachedAt.Sub(now).Minutes()
		t.Logf("%-28s %-10s check probe %-5v %4.0f min left, really %4.0f", tc.name, e.Phase, e.CheckProbe, e.RemainingS/60, left)
		if e.Phase == PhaseDone {
			t.Errorf("%s: says done with %.0f min to go", tc.name, left)
		}
		if e.CheckProbe != tc.check {
			t.Errorf("%s: check probe = %v, want %v", tc.name, e.CheckProbe, tc.check)
		}
		if d := math.Abs(e.RemainingS/60-left) / left * 100; d > tc.within {
			t.Errorf("%s: %.0f%% off, want within %.0f%%", tc.name, d, tc.within)
		}
	}
}

// No core readings at all for a while: count down from the last ones.
func TestLostProbeCarriesOn(t *testing.T) {
	c, from := shoulderWithProbe(func(m, r float64) (float64, bool) { return 0, false })
	before := runAt(c, 250, from)
	k := 0
	for k < len(c.Samples) && !c.Samples[k].T.After(from) {
		k++
	}
	c.Samples = c.Samples[:k]
	e := runAt(c, 250, from.Add(time.Hour))
	if !e.CheckProbe || math.Abs(before.RemainingS-e.RemainingS-3600) > 120 {
		t.Errorf("an hour without readings: check %v, %.0f min left, was %.0f", e.CheckProbe, e.RemainingS/60, before.RemainingS/60)
	}
}

// Real heating is never mistaken for a probe out of the meat, however fast
// the cut, and with spritzes and lid openings.
func TestRealHeatingIsNeverFlagged(t *testing.T) {
	check := func(name string, c CookHistory) {
		p, _ := Lookup(c.Meat)
		bins := trimWarmup(toBins(c.Samples, p.PitF))
		for i, x := range notMeat(bins, tauFor(p, p.KMinutes, c.WeightLb, 0)) {
			if x {
				t.Errorf("%s: %.0fF after %.0f min flagged (before: %.0fF)", name, bins[i].core, bins[i].t.Sub(c.StartedAt).Minutes(), bins[i-1].core)
				return
			}
		}
	}
	for _, p := range Presets() {
		for seed, speed := range []float64{0.5, 0.75, 1, 1.4} {
			c, _ := synthCookSpritz(p.ID, p.DefaultWeight, p.PitF+40*float64(seed%2), p.KMinutes*speed, math.Max(p.StallMinutes, 1), uint64(seed), 45, 6)
			check(p.ID, c)
		}
	}
	for _, c := range slabBriskets() {
		check("slab", c.CookHistory)
	}
	if path := os.Getenv("MISE_REPLAY_CSV"); path != "" {
		c, _, err := readCombustionCSV(path, 203)
		if err != nil {
			t.Fatal(err)
		}
		c.Meat, c.WeightLb = "beef_plate_ribs", 4.5
		check("real cook", c)
	}
}

// A spike left in a stored cook doesn't change what is learned from it.
func TestAnalyzeIgnoresExposedProbe(t *testing.T) {
	clean, _ := shoulderWithProbe(func(m, r float64) (float64, bool) { return 0, false })
	spiked, _ := shoulderWithProbe(func(m, r float64) (float64, bool) { return 238, m < 6 })
	a, ok1 := Analyze(clean)
	b, ok2 := Analyze(spiked)
	if !ok1 || !ok2 || math.Abs(b.KMinutes/a.KMinutes-1) > 0.05 || math.Abs(b.StallMinutes-a.StallMinutes) > 15 {
		t.Errorf("k %.0f / stall %.0f with a spike, %.0f / %.0f without", b.KMinutes, b.StallMinutes, a.KMinutes, a.StallMinutes)
	}
}
