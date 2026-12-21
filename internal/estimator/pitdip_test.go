package estimator

import (
	"math"
	"testing"
	"time"
)

func pitBins(pit func(min int) float64, n int) []bin {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	out := make([]bin, n)
	for i := range out {
		out[i] = bin{t: t0.Add(time.Duration(i) * time.Minute), core: 100, pit: pit(i), hasP: true}
	}
	return out
}

// An unlogged lid opening (adjusting the vents, a peek) must not drag the pit
// forecast down: a long one used to fill most of the 15-minute window and
// briefly add hours to the estimate.
func TestPitForecastIgnoresLidDips(t *testing.T) {
	bins := pitBins(func(m int) float64 {
		switch {
		case m >= 52 && m < 60: // a 8-minute opening, then recovery
			return 140 + float64(m-52)*15
		default:
			return 280
		}
	}, 61)
	now := bins[len(bins)-1].t
	if got := recentPit(bins, now, 15*time.Minute, 250); math.Abs(got-280) > 1 {
		t.Errorf("pit forecast during a lid dip = %.0f, want ~280", got)
	}
}

// A deliberate turn-down is not a lid opening: the forecast follows it.
func TestPitForecastFollowsATurnDown(t *testing.T) {
	bins := pitBins(func(m int) float64 {
		if m < 30 {
			return 300
		}
		return math.Max(250, 300-float64(m-30)*4) // 4F a minute, down to 250
	}, 61)
	now := bins[len(bins)-1].t
	if got := recentPit(bins, now, 15*time.Minute, 250); math.Abs(got-250) > 1 {
		t.Errorf("pit forecast after turning down = %.0f, want 250", got)
	}
	for i, d := range pitDips(bins) {
		if d {
			t.Fatalf("minute %d flagged as a lid opening", i)
		}
	}
}

// Once the stall is over, the heating rate since then is measured: meat that
// slows down for the last stretch gets a longer estimate than one that
// keeps the pre-stall pace.
func TestPostStallRateIsMeasuredLive(t *testing.T) {
	const tau, pit = 400.0, 275.0
	p, _ := Lookup("brisket")
	end := time.Date(2026, 1, 1, 18, 0, 0, 0, time.UTC)
	mk := func(slow float64) []bin {
		var out []bin
		core := 170.0
		for m := -120; m <= 90; m++ {
			out = append(out, bin{t: end.Add(time.Duration(m) * time.Minute), core: core, pit: pit, hasP: true})
			f := 1.0
			if m >= 0 {
				f = slow
			}
			if m >= -120 && m < 0 {
				continue // flat: the stall
			}
			core += (pit - core) / (tau * tauScale(0.007, core) * f)
		}
		return out
	}
	now := end.Add(90 * time.Minute)
	same := livePostStall(mk(1), p, 203, 0.007, 1/tau, 1, 0, end, 0.18, nil, nil, now)
	slow := livePostStall(mk(1.6), p, 203, 0.007, 1/tau, 1, 0, end, 0.18, nil, nil, now)
	if math.Abs(same-1) > 0.1 {
		t.Errorf("post-stall factor for unchanged heating = %.2f, want ~1", same)
	}
	if slow < 1.35 {
		t.Errorf("post-stall factor for 1.6x slower heating = %.2f, want well above 1", slow)
	}
	// Just out of the stall there is too little to go on: stay at the prior.
	early := end.Add(5 * time.Minute)
	bins := mk(1.6)
	for len(bins) > 0 && bins[len(bins)-1].t.After(early) {
		bins = bins[:len(bins)-1]
	}
	if got := livePostStall(bins, p, 203, 0.007, 1/tau, 1.2, 0, end, 0.18, nil, nil, early); got != 1.2 {
		t.Errorf("post-stall factor 5 min after the stall = %.2f, want the prior 1.2", got)
	}
}

// A pit that runs off its set point is forecast where it really runs, and a
// change of set point carries that offset along instead of being mistaken
// for one.
func TestPitOffsetFromSetPoint(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	mk := func(mins int, pit, set func(m int) float64) []bin {
		var out []bin
		for m := 0; m < mins; m++ {
			out = append(out, bin{t: t0.Add(time.Duration(m) * time.Minute), core: 100, pit: pit(m), hasP: true, set: set(m)})
		}
		return out
	}
	at := func(v float64) func(int) float64 { return func(int) float64 { return v } }
	step := func(when int, a, b float64) func(int) float64 {
		return func(m int) float64 {
			if m < when {
				return a
			}
			return b
		}
	}
	warming := func(m int) float64 { return math.Min(100+4*float64(m), 250) }
	lid := func(m int) float64 {
		if m >= 100 && m < 106 {
			return 180
		}
		return 260
	}
	for _, c := range []struct {
		name string
		bins []bin
		set  float64
		want float64
	}{
		{"on target", mk(120, at(250), at(250)), 250, 0},
		{"runs 10F hot", mk(120, at(260), at(250)), 250, 10},
		{"still coming up to temperature", mk(40, warming, at(250)), 250, 0},
		{"lid opened", mk(110, lid, at(250)), 250, 10},
		{"set point just raised, pit still climbing", mk(130, at(255), step(120, 250, 275)), 275, 5},
		{"no set point stored, only the live one", mk(120, at(262), at(0)), 250, 12},
		{"fire going out: capped", mk(120, at(150), at(250)), 250, -30},
	} {
		if got := pitOffset(c.bins, c.set); math.Abs(got-c.want) > 0.5 {
			t.Errorf("%s: offset %.1f, want %.1f", c.name, got, c.want)
		}
	}
}
