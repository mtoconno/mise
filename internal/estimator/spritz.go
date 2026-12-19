package estimator

import (
	"math"
	"sort"
	"time"
)

// Spritzing (spraying or mopping the meat) opens the lid and wets the
// surface. The evaporating liquid cools the surface, so the probe's core
// reading dips briefly and each spritz costs a few minutes of heating.
//
// How a logged spritz is used:
//   - The dip is not heating behaviour: the fit replaces readings from the
//     spritz until the core is back to its pre-spritz temperature with a
//     straight line (bridgeDips), which keeps the time the spritz cost but
//     drops the false fall. Stall detection won't start a stall right after
//     one.
//   - The time a spritz costs is NOT taken out. If you spritz regularly, that
//     is part of how fast meat cooks on your pit, so the live fit and the
//     learned heating coefficient and stall length include it. In simulation,
//     adding a separate forecast of future spritzes on top made estimates
//     worse.
//   - The measured cost per spritz and your interval are kept for display.

const (
	defaultSpritzMinutes = 5.0
	// Stall detection won't begin a stall this soon after a spritz.
	spritzSkip = 15 * time.Minute
	// Longest a spritz dip is assumed to last.
	maxDip = 20 * time.Minute
	// Window over which a spritz's cost is measured after a cook.
	spritzMeasure = 30 * time.Minute
)

// spritzInterval is the median gap between spritzes, in minutes (0 if fewer
// than two).
func spritzInterval(sp []time.Time) float64 {
	if len(sp) < 2 {
		return 0
	}
	gaps := make([]float64, 0, len(sp)-1)
	for i := 1; i < len(sp); i++ {
		gaps = append(gaps, sp[i].Sub(sp[i-1]).Minutes())
	}
	sort.Float64s(gaps)
	return gaps[len(gaps)/2]
}

// heatForward integrates the heating model forward for minutes, returning
// the core temperature reached.
func heatForward(T, pit, tau140, gamma, minutes float64) float64 {
	for m := 0.0; m < minutes; m++ {
		T += (pit - T) / (tau140 * tauScale(gamma, T))
	}
	return T
}

// coreAt returns the bin nearest t (within 3 minutes).
func coreAt(bins []bin, t time.Time) (bin, bool) {
	i := sort.Search(len(bins), func(i int) bool { return !bins[i].t.Before(t) })
	best, ok := bin{}, false
	for _, j := range []int{i - 1, i} {
		if j < 0 || j >= len(bins) {
			continue
		}
		d := bins[j].t.Sub(t)
		if d < 0 {
			d = -d
		}
		if d <= 3*time.Minute && (!ok || d < absDur(best.t.Sub(t))) {
			best, ok = bins[j], true
		}
	}
	return best, ok
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// measureSpritzCosts estimates, for each spritz outside the stall, how many
// minutes of heating it cost: the shortfall of the actual rise over the
// following window against the fitted model's prediction.
func measureSpritzCosts(bins []bin, spritzes []time.Time, tau140, gamma, target float64, lagEnd time.Time, stallStart, stallEnd *time.Time) []float64 {
	var out []float64
	for i, s := range spritzes {
		window := spritzMeasure
		if i+1 < len(spritzes) && spritzes[i+1].Sub(s) < window {
			window = spritzes[i+1].Sub(s)
		}
		if window < 15*time.Minute || s.Before(lagEnd) {
			continue
		}
		end := s.Add(window)
		if stallStart != nil && end.After(stallStart.Add(-10*time.Minute)) && (stallEnd == nil || s.Before(*stallEnd)) {
			continue // inside (or running into) the stall: not separable
		}
		a, ok1 := coreAt(bins, s)
		b, ok2 := coreAt(bins, end)
		if !ok1 || !ok2 || b.core >= target {
			continue
		}
		var pit float64
		var n int
		for _, x := range bins {
			if !x.t.Before(s) && !x.t.After(end) && x.hasP {
				pit += x.pit
				n++
			}
		}
		if n == 0 {
			continue
		}
		pit /= float64(n)
		mins := b.t.Sub(a.t).Minutes()
		pred := heatForward(a.core, pit, tau140, gamma, mins) - a.core
		if pred <= 0.5 {
			continue
		}
		actual := b.core - a.core
		cost := mins * (1 - actual/pred)
		out = append(out, clamp(cost, -10, 30))
	}
	return out
}

type window struct{ from, to time.Time }

// dipWindows returns, for each spritz, the span from just before it until the
// core reading is back to its pre-spritz temperature (at most maxDip).
func dipWindows(bins []bin, spritzes []time.Time) []window {
	var out []window
	for _, sp := range spritzes {
		w := window{from: sp.Add(-time.Minute), to: sp.Add(5 * time.Minute)}
		i := sort.Search(len(bins), func(i int) bool { return !bins[i].t.Before(sp) })
		if i > 0 && sp.Sub(bins[i-1].t) <= 3*time.Minute {
			pre := bins[i-1].core
			w.to = sp.Add(maxDip)
			for j := i; j < len(bins) && bins[j].t.Before(sp.Add(maxDip)); j++ {
				if bins[j].core >= pre {
					w.to = bins[j].t
					break
				}
			}
		}
		out = append(out, w)
	}
	return out
}

// bridgeDips returns a copy of bins with each spritz dip replaced by a
// straight line from the last reading before the spritz to the first reading
// after the core recovered.
func bridgeDips(bins []bin, spritzes []time.Time) []bin {
	if len(spritzes) == 0 {
		return bins
	}
	out := append([]bin(nil), bins...)
	for _, w := range dipWindows(bins, spritzes) {
		i := sort.Search(len(out), func(i int) bool { return out[i].t.After(w.from) })
		j := sort.Search(len(out), func(i int) bool { return !out[i].t.Before(w.to) })
		if i == 0 || i >= len(out) {
			continue
		}
		if j >= len(out) {
			// Still recovering (a spritz in the last few minutes): hold the
			// readings at the pre-spritz temperature rather than let the dip
			// read as cooling.
			for k := i; k < len(out); k++ {
				out[k].core = math.Max(out[k].core, out[i-1].core)
			}
			continue
		}
		if j <= i {
			continue
		}
		a, b := out[i-1], out[j]
		span := b.t.Sub(a.t).Minutes()
		for k := i; k < j; k++ {
			f := out[k].t.Sub(a.t).Minutes() / span
			out[k].core = a.core + f*(b.core-a.core)
		}
	}
	return out
}
