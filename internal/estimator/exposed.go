package estimator

import (
	"math"
	"time"
)

// The probe can stop reading the meat mid-cook: it is pulled out to be moved,
// slips, or is left exposed as the meat shrinks. The core reading then jumps
// toward the temperature of the air around it. Taken at face value that says
// the meat is done, so such readings are dropped: the estimate carries on
// from the last good one and asks for the probe to be checked.
const (
	jumpF      = 8.0              // a step this size on top of real heating is not meat
	maxFallF   = 1.0              // per minute: the fastest a core cools
	nearAirF   = 25.0             // this close to the air temperature, the probe is in air
	slowCheck  = 10 * time.Minute // compare this far back too, for a gradual rise
	moveSettle = 10 * time.Minute // a new steady level away from it: the probe was moved
	staleAfter = 3 * time.Minute  // no core reading for this long: carry on without
)

// nearAir reports whether the core reading is about the temperature of the
// air around the probe.
func (b bin) nearAir() bool {
	air := b.amb
	if air <= 0 && b.hasP {
		air = b.pit
	}
	return air > 0 && math.Abs(b.core-air) < nearAirF
}

// notMeat flags the bins whose core reading can't be the meat's: ones that
// jump up faster than this cut could heat, or fall faster than it could
// cool. They stay flagged for as long as the reading stays off, unless it
// settles at a new level away from the air temperature (the probe was moved
// to another spot). A probe exposed little by little, as the meat shrinks,
// can rise a few degrees a minute, so each reading is also compared with the
// one slowCheck earlier. tau is the cut's expected heating time constant.
func notMeat(bins []bin, tau float64) []bool {
	out := make([]bool, len(bins))
	if len(bins) == 0 {
		return out
	}
	good := 0   // last reading taken from the meat
	back := 0   // one taken about slowCheck before it
	moved := -1 // start of a possible new level
	for i := 1; i < len(bins); i++ {
		b, ref := bins[i], bins[good]
		step := func(from bin) (rise, fall float64) {
			dt := b.t.Sub(from.t).Minutes()
			// The hotter of the two: a pit read from the probe itself drops
			// as soon as the meat comes off.
			pit := math.Max(b.pit, from.pit)
			return math.Max(pit-from.core, 0) / tau * dt, maxFallF * dt
		}
		rise, fall := step(ref)
		ok := b.core <= ref.core+jumpF+3*rise && b.core >= ref.core-jumpF-fall
		if i-good > 1 && b.nearAir() && b.core > ref.core+jumpF/2+rise {
			ok = false // still in the air: time alone doesn't make it the meat
		}
		for n := back + 1; n <= good && b.t.Sub(bins[n].t) >= slowCheck; n++ {
			if !out[n] {
				back = n
			}
		}
		if old := bins[back]; ok && b.core > ref.core {
			r, _ := step(old)
			if b.core > old.core+jumpF+3*r {
				// The readings on the way up weren't the meat's either.
				ok = false
				for n := back + 1; n < i; n++ {
					out[n] = true
				}
				good = back
			}
		}
		if ok {
			good, moved = i, -1
			continue
		}
		out[i] = true
		switch {
		case b.nearAir():
			moved = -1
		case moved < 0:
			moved = i
		default:
			level := bins[moved]
			if r, f := step(level); b.core > level.core+jumpF/2+3*r || b.core < level.core-jumpF/2-f {
				moved = i // still on the move, not a new level
			} else if b.t.Sub(bins[moved].t) >= moveSettle {
				out[i] = false
				good, back, moved = i, i, -1
			}
		}
	}
	return out
}

// meatSamples drops the samples whose core reading isn't the meat's (see
// notMeat). exposed says whether the latest reading is one of them.
func meatSamples(ss []Sample, tau, fallbackPit float64) (kept []Sample, exposed bool) {
	bins := trimWarmup(toBins(ss, fallbackPit))
	bad := map[int64]bool{}
	for i, x := range notMeat(bins, tau) {
		if x {
			bad[bins[i].t.Unix()/60] = true
			exposed = i == len(bins)-1
		}
	}
	if len(bad) == 0 {
		return ss, false
	}
	kept = make([]Sample, 0, len(ss))
	for _, s := range ss {
		if !bad[s.T.Unix()/60] {
			kept = append(kept, s)
		}
	}
	return kept, exposed
}

// carryOn is the estimate while there is no usable core reading: the one
// from the last good reading, with the time since then counted off.
func carryOn(in Input, exposed bool) Estimate {
	now := in.Now
	in.Now = in.Samples[len(in.Samples)-1].T
	e := runOn(in)
	if e.Phase != PhaseDone && e.Phase != PhaseResting {
		gone := math.Max(now.Sub(in.Now).Seconds(), 0) // 0 if the clock was set back
		left := func(s float64) float64 { return math.Max(s-gone, 0.05*s) }
		e.RemainingS, e.ModelRemainingS = left(e.RemainingS), left(e.ModelRemainingS)
		e.P10S, e.P90S = left(e.P10S), left(e.P90S)
		e.CheckProbe = true
		e.Confidence = "low"
		if exposed {
			e.Warnings = append(e.Warnings, "The core reading jumped in a way meat can't: the probe may have come out or be exposed. Check it. The estimate is running on the last good reading.")
		} else {
			e.Warnings = append(e.Warnings, "No core reading from the meat in the last few minutes. Check the probe. The estimate is running on the last good reading.")
		}
	}
	e.setETAs(now)
	return e
}
