package estimator

import (
	"math"
	"sort"
	"time"
)

// Carryover: after the meat comes off the heat its outer layers are still
// hotter than the centre, so the core keeps climbing for a while. For cuts
// cooked to a doneness (steak, poultry, roasts) the target is where the core
// should end up after resting, and the estimate counts down to the earlier
// pull temperature instead.
//
// How far it coasts scales with how steep the inside of the meat is at the
// pull, and the core's heating rate there is set by the gap between pit and
// core: rise = C * (pit - core at pull). C (Preset.CarryoverC, learned per
// cut from your rests) folds in the cut's shape and how you rest it; a 225F
// prime rib coasts ~4F, the same roast at 450F ~14F. Low-and-slow cuts finish
// close to the pit temperature, so they coast only a degree or two.

const (
	minCarryoverC = 0.005
	maxCarryoverC = 0.15
	maxCarryoverF = 20 // never recommend pulling more than this below target
	// detectRest looks for the probe's ambient sensor dropping this far below
	// where it was in the last pullLookback, and staying down for pullHold
	// (a lid opening recovers within a minute or two).
	pullDropF    = 35
	pullLookback = 10 * time.Minute
	pullHold     = 4 * time.Minute
	maxRest      = 90 * time.Minute
	// Back in the heat within backWithin of coming off, for backHold: it was
	// lifted off to be wrapped, or the lid was left open. Not a pull.
	backWithin  = 20 * time.Minute
	backHold    = 2 * time.Minute
	minPullGapF = 20 // pit-core gap needed to measure C from a rest
)

// Carry is the carryover coefficient to use for p: the learned one, else the
// preset's. 0 for cuts without a pull temperature.
func (prm Params) Carry(p Preset) float64 {
	if p.CarryoverC <= 0 {
		return 0
	}
	if prm.CarryoverC > 0 {
		return prm.CarryoverC
	}
	return p.CarryoverC
}

// PullTemp is the core temperature to take the meat off at so that it
// coasts to targetF while resting, cooking at pitF, and the rise expected.
func PullTemp(c, targetF, pitF float64) (pullF, riseF float64) {
	if c <= 0 || pitF <= targetF {
		return targetF, 0
	}
	// rise = c*(pit - pull) and pull = target - rise.
	pullF = (targetF - c*pitF) / (1 - c)
	riseF = math.Min(targetF-pullF, maxCarryoverF)
	return targetF - riseF, riseF
}

// restInfo is what the probe saw after the meat came off the heat.
type restInfo struct {
	pulledAt   time.Time
	coreAtPull float64
	pitAtPull  float64 // 0 when unknown
	peakF      float64
	peakAt     time.Time
	// peaked: the core has turned down, so peakF is the whole rise.
	peaked bool
}

// rise is how far the core has climbed since the pull.
func (r restInfo) rise() float64 { return math.Max(r.peakF-r.coreAtPull, 0) }

// detectRest finds the moment the meat came off the heat: the probe's
// ambient sensor (the part outside the meat) falling well below where it
// was and staying there. Only readings with the core at least minCoreF
// count, so a lid opening early in the cook is never taken for a pull. One
// that goes back in the heat soon after was not a pull either, which only
// shows once it is back: until then it counts as one.
func detectRest(ss []Sample, minCoreF float64) (restInfo, bool) {
	var r restInfo
	for i := 0; i < len(ss); i++ {
		s := ss[i]
		if s.AmbientF <= 0 || s.CoreF < minCoreF {
			continue
		}
		ref := 0.0
		for j := i - 1; j >= 0 && s.T.Sub(ss[j].T) <= pullLookback; j-- {
			ref = math.Max(ref, ss[j].AmbientF)
		}
		if ref == 0 || s.AmbientF > ref-pullDropF {
			continue
		}
		held, down := false, true
		for j := i + 1; j < len(ss) && down; j++ {
			if ss[j].AmbientF <= 0 {
				continue
			}
			down = ss[j].AmbientF <= ref-pullDropF
			held = down && ss[j].T.Sub(s.T) >= pullHold
			if held {
				break
			}
		}
		if !held {
			continue
		}
		// The pull is where the fall began.
		k := i
		for k > 0 && ss[k-1].T.After(s.T.Add(-pullLookback)) && (ss[k-1].AmbientF <= 0 || ss[k-1].AmbientF < ref-5) {
			k--
		}
		if b := backOnHeat(ss, i, ss[k].T, ref-pullDropF); b > 0 {
			i = b - 1
			continue
		}
		r.pulledAt, r.coreAtPull = ss[k].T, ss[k].CoreF
		var pits []float64
		for j := k - 1; j >= 0 && r.pulledAt.Sub(ss[j].T) <= 15*time.Minute; j-- {
			if ss[j].PitF > 0 && !ss[j].LidOpen {
				pits = append(pits, ss[j].PitF)
			}
		}
		if len(pits) > 0 {
			sort.Float64s(pits)
			r.pitAtPull = pits[len(pits)/2]
		}
		r.peakF, r.peakAt = r.coreAtPull, r.pulledAt
		for _, q := range ss[k:] {
			if q.T.Sub(r.pulledAt) > maxRest {
				break
			}
			if q.CoreF > r.peakF {
				r.peakF, r.peakAt, r.peaked = q.CoreF, q.T, false
			} else if q.CoreF <= r.peakF-0.5 {
				r.peaked = true
			}
		}
		return r, true
	}
	return r, false
}

// backOnHeat returns where, after ss[from], the ambient comes back above hotF
// and stays there for backHold, if that is within backWithin of off (when the
// meat came off); else 0.
func backOnHeat(ss []Sample, from int, off time.Time, hotF float64) int {
	back := 0
	for j := from + 1; j < len(ss); j++ {
		switch {
		case ss[j].AmbientF <= 0:
		case ss[j].AmbientF <= hotF:
			back = 0
		case back == 0:
			if ss[j].T.Sub(off) > backWithin {
				return 0
			}
			back = j
		}
		if back > 0 && ss[j].T.Sub(ss[back].T) >= backHold {
			return back
		}
	}
	return 0
}

// measuredCarryover is C as one rest showed it, or 0 when it can't tell.
func measuredCarryover(r restInfo) float64 {
	gap := r.pitAtPull - r.coreAtPull
	if !r.peaked || r.pitAtPull <= 0 || gap < minPullGapF {
		return 0
	}
	return clamp(r.rise()/gap, minCarryoverC, maxCarryoverC)
}
