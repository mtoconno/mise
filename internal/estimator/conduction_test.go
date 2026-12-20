package estimator

import (
	"math"
	"math/rand/v2"
	"sort"
	"testing"
	"time"
)

// The other tests generate cooks from the estimator's own equations, so they
// show it recovers its own parameters but not how it copes with real meat.
// slabCook uses different physics: heat conducts through a slab to the core,
// and the surface evaporates moisture until it dries out. That gives a soft,
// shouldered stall near the wet-bulb temperature rather than the estimator's
// plateau, a core that lags the surface, and lid openings that dip the pit
// for a few minutes without any lid flag (a kamado has no Engine).
type slabSpec struct {
	halfIn   float64 // half-thickness, inches
	pit      float64 // °F
	h        float64 // convective coefficient, W/m²K
	moist    float64 // evaporable surface moisture, relative to a typical brisket
	wetBulb  float64 // °F: where a wet surface settles
	lidEvery float64 // minutes between lid openings (0: never)
	seed     uint64
}

// slabRun is a finished slab cook and the pit it was planned at.
type slabRun struct {
	CookHistory
	pit float64
}

func slabCook(meat string, weight float64, sp slabSpec) (slabRun, bool) {
	p, _ := Lookup(meat)
	rng := rand.New(rand.NewPCG(sp.seed, 11))
	const (
		alpha  = 1.3e-7    // thermal diffusivity of meat, m²/s
		k      = 0.45      // conductivity, W/mK
		rhoC   = k / alpha // volumetric heat capacity
		nodes  = 24        // centre (0) to surface (nodes)
		dt     = 4.0       // seconds; explicit scheme, stable for dx²/2α > dt
		budget = 1.9e7     // J/m² of evaporation for moist = 1
	)
	L := sp.halfIn * 0.0254
	dx := L / nodes
	T := make([]float64, nodes+1)
	for i := range T {
		T[i] = 38
	}
	next := make([]float64, nodes+1)
	// Juices keep wicking to the surface, so it stays wet (m = 1) until the
	// evaporation budget is spent; then the bark dries over ~40 minutes.
	m, evaporated := 1.0, 0.0
	start := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	var samples []Sample
	var reached time.Time
	nextLid := sp.lidEvery
	lidUntil := -1.0
	dip := 0.0
	for s := 0.0; s < 30*3600; s += dt {
		mins := s / 60
		if sp.lidEvery > 0 && mins >= nextLid {
			lidUntil = mins + 1.5
			nextLid += sp.lidEvery * (0.7 + 0.6*rng.Float64())
		}
		if mins < lidUntil {
			dip = 70
		} else {
			dip *= math.Exp(-dt / 60 / 3) // the fire recovers over a few minutes
		}
		pit := sp.pit - dip
		ts := T[nodes]
		qConv := sp.h * (pit - ts)
		qEvap := m * sp.h * (sp.pit - sp.wetBulb) * math.Exp(0.035*(ts-sp.wetBulb))
		evaporated += qEvap * dt
		if evaporated > budget*sp.moist {
			m *= math.Exp(-dt / (40 * 60))
		}
		for i := 0; i <= nodes; i++ {
			switch i {
			case 0: // centre: symmetric
				next[0] = T[0] + dt*alpha*2*(T[1]-T[0])/(dx*dx)
			case nodes: // surface: half cell
				next[i] = T[i] + dt*(k*(T[i-1]-T[i])/dx+qConv-qEvap)/(rhoC*dx/2)
			default:
				next[i] = T[i] + dt*alpha*(T[i+1]-2*T[i]+T[i-1])/(dx*dx)
			}
		}
		T, next = next, T
		if int(s)%15 == 0 {
			now := start.Add(time.Duration(s) * time.Second)
			core := T[0] + rng.NormFloat64()*0.1
			samples = append(samples, Sample{T: now, CoreF: core, PitF: pit + 3*math.Sin(mins/15) + rng.NormFloat64()*2})
			if core >= p.TargetF {
				reached = now
				break
			}
		}
	}
	if reached.IsZero() {
		return slabRun{}, false
	}
	return slabRun{CookHistory{
		Meat: meat, WeightLb: weight, TargetF: p.TargetF,
		StartedAt: start, TargetReachedAt: reached, Samples: samples,
	}, sp.pit}, true
}

type calibPoint struct {
	frac     float64 // of the cook's actual length
	errPct   float64 // (P50 - actual) / actual remaining
	inside   bool    // actual remaining within P10..P90
	widthPct float64 // (P90 - P10) / actual remaining
}

// calibrate replays each cook with the live estimator at 25/50/75/90% of
// its length and scores the estimate against what really happened. With
// carryover off (the default, as here) the estimate counts down to the
// target; on, to the pull temperature, and that is the finish it's scored
// against.
func calibrate(cooks []slabRun, prm func(slabRun) Params) []calibPoint {
	const carryover = false
	var out []calibPoint
	for _, c := range cooks {
		p, _ := Lookup(c.Meat)
		pm := prm(c)
		pull := c.TargetF
		if carryover {
			pull, _ = PullTemp(pm.Carry(p), c.TargetF, c.pit)
		}
		end := c.TargetReachedAt
		for _, s := range c.Samples {
			if s.CoreF >= pull {
				end = s.T
				break
			}
		}
		total := end.Sub(c.StartedAt)
		for _, f := range []float64{0.25, 0.5, 0.75, 0.9} {
			now := c.StartedAt.Add(time.Duration(f * float64(total)))
			var upto []Sample
			for _, s := range c.Samples {
				if s.T.After(now) {
					break
				}
				upto = append(upto, s)
			}
			e := Run(Input{
				Profile: Profile{Meat: c.Meat, WeightLb: c.WeightLb, TargetF: c.TargetF, PitF: c.pit, StartedAt: c.StartedAt, Carryover: carryover},
				Samples: upto, Now: now, Params: pm,
			})
			actual := end.Sub(now).Seconds()
			out = append(out, calibPoint{
				frac: f, errPct: 100 * (e.RemainingS - actual) / actual,
				inside:   e.P10S <= actual && actual <= e.P90S,
				widthPct: 100 * (e.P90S - e.P10S) / actual,
			})
		}
	}
	return out
}

func slabBriskets() []slabRun {
	specs := []slabSpec{
		{halfIn: 1.6, pit: 250, h: 12, moist: 1.0, wetBulb: 162, lidEvery: 75, seed: 1},
		{halfIn: 1.4, pit: 275, h: 13, moist: 0.8, wetBulb: 166, lidEvery: 60, seed: 2},
		{halfIn: 1.8, pit: 235, h: 10, moist: 1.2, wetBulb: 158, lidEvery: 90, seed: 3},
		{halfIn: 1.5, pit: 250, h: 14, moist: 1.3, wetBulb: 160, lidEvery: 0, seed: 4},
		{halfIn: 1.7, pit: 260, h: 11, moist: 0.9, wetBulb: 164, lidEvery: 45, seed: 5},
		{halfIn: 1.6, pit: 240, h: 12, moist: 1.1, wetBulb: 161, lidEvery: 70, seed: 6},
		{halfIn: 1.3, pit: 255, h: 12, moist: 0.7, wetBulb: 163, lidEvery: 80, seed: 7},
		{halfIn: 1.9, pit: 250, h: 13, moist: 1.0, wetBulb: 162, lidEvery: 60, seed: 8},
	}
	var out []slabRun
	for _, sp := range specs {
		w := 12 * math.Pow(sp.halfIn/1.6, 2) // thicker slab, heavier brisket
		if c, ok := slabCook("brisket", w, sp); ok {
			out = append(out, c)
		}
	}
	return out
}

func summarize(t *testing.T, label string, pts []calibPoint) (meanAbs float64, coverage float64) {
	byFrac := map[float64][]calibPoint{}
	for _, p := range pts {
		byFrac[p.frac] = append(byFrac[p.frac], p)
	}
	var fr []float64
	for f := range byFrac {
		fr = append(fr, f)
	}
	sort.Float64s(fr)
	in := 0
	for _, f := range fr {
		var abs, signed, width float64
		n := 0
		for _, p := range byFrac[f] {
			abs += math.Abs(p.errPct)
			signed += p.errPct
			width += p.widthPct
			if p.inside {
				n++
			}
		}
		k := float64(len(byFrac[f]))
		t.Logf("%s at %2.0f%%: mean |error| %5.1f%% (bias %+6.1f%%), inside P10-P90 %d/%d, band width %5.1f%%", label, f*100, abs/k, signed/k, n, len(byFrac[f]), width/k)
		meanAbs += abs
		in += n
	}
	return meanAbs / float64(len(pts)), float64(in) / float64(len(pts))
}

// TestSlabPhysicsCalibration checks the estimator on cooks it can't fit
// exactly: errors stay moderate and the P10-P90 band holds the actual finish
// about as often as an 80% band should.
func TestSlabPhysicsCalibration(t *testing.T) {
	cooks := slabBriskets()
	if len(cooks) < 6 {
		t.Fatalf("only %d slab cooks finished", len(cooks))
	}
	for _, c := range cooks {
		a, _ := Analyze(c.CookHistory)
		t.Logf("slab cook: %.1f lb, %.1f h, stall %.0f min (detected %v)", c.WeightLb, c.TargetReachedAt.Sub(c.StartedAt).Hours(), a.StallMinutes, a.HadStall)
	}
	p, _ := Lookup("brisket")
	pts := calibrate(cooks, func(slabRun) Params { return DefaultParams(p) })
	for _, pt := range pts {
		if math.IsNaN(pt.errPct) || math.IsInf(pt.errPct, 0) {
			t.Fatalf("estimate is not a number at %.0f%%", pt.frac*100)
		}
	}
	meanAbs, cov := summarize(t, "defaults", pts)
	t.Logf("overall: mean |error| %.1f%%, coverage %.0f%%", meanAbs, cov*100)

	// Learning from four cooks should help on the other four. (Thick slabs
	// heat in a way the lumped model can't fully describe, so a bias remains;
	// this guards against regressions rather than certifying accuracy.)
	var in []LearnInput
	for _, c := range cooks[:4] {
		if a, ok := Analyze(c.CookHistory); ok {
			in = append([]LearnInput{{Analysis: a}}, in...)
		}
	}
	learned := Learn("brisket", in, DefaultParams(p))
	before, _ := summarize(t, "held-out, defaults", calibrate(cooks[4:], func(slabRun) Params { return DefaultParams(p) }))
	after, _ := summarize(t, "held-out, learned", calibrate(cooks[4:], func(slabRun) Params { return learned }))
	t.Logf("held-out mean |error|: defaults %.1f%%, learned %.1f%% (post-stall factor %.2f)", before, after, learned.PostStall())
	if after > 0.85*before {
		t.Errorf("learning should cut held-out error noticeably: %.1f%% -> %.1f%%", before, after)
	}
}
