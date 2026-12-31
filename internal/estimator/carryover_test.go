package estimator

import (
	"math"
	"testing"
	"time"
)

func TestPullTemp(t *testing.T) {
	cases := []struct {
		name             string
		c, target, pit   float64
		wantPull, wantUp float64
	}{
		{"no carryover", 0, 203, 250, 203, 0},
		{"pit below target", 0.04, 165, 150, 165, 0},
		{"prime rib low and slow", 0.045, 135, 225, 130.76, 4.24},
		{"prime rib hot oven", 0.045, 135, 450, 120.16, 14.84},
		{"capped", 0.15, 135, 600, 115, 20},
	}
	for _, tc := range cases {
		pull, up := PullTemp(tc.c, tc.target, tc.pit)
		if math.Abs(pull-tc.wantPull) > 0.01 || math.Abs(up-tc.wantUp) > 0.01 {
			t.Errorf("%s: pull %.2f up %.2f, want %.2f up %.2f", tc.name, pull, up, tc.wantPull, tc.wantUp)
		}
		if tc.c > 0 && up > 0 && up < maxCarryoverF {
			// The rise is the promised share of the pit-core gap at the pull.
			if got := tc.c * (tc.pit - pull); math.Abs(got-up) > 1e-9 {
				t.Errorf("%s: rise %.3f is not c*(pit-pull) = %.3f", tc.name, up, got)
			}
		}
	}
}

// Every cut gets a pull temperature: a degree or two below target for
// low-and-slow cuts (they finish close to the pit temperature), a few
// degrees for cuts cooked to a doneness, more for a hotter cook.
func TestPresetCarryover(t *testing.T) {
	for _, p := range Presets() {
		e := Plan(Profile{Meat: p.ID, WeightLb: p.DefaultWeight, TargetF: p.TargetF, PitF: p.PitF, Carryover: true}, DefaultParams(p), 38, time.Time{})
		lo, hi := 2.0, 8.0
		if p.Stall || p.Alpha == 0 {
			lo, hi = 0.5, 3.5 // low and slow, or small pieces
		}
		if p.CarryoverC <= 0 || e.FinalF != p.TargetF || e.PullF >= p.TargetF || e.CarryoverF < lo || e.CarryoverF > hi {
			t.Errorf("%s: target %.0f -> pull %.1f (+%.1f) at a %.0fF pit", p.ID, e.FinalF, e.PullF, e.CarryoverF, p.PitF)
		}
		hot := Plan(Profile{Meat: p.ID, WeightLb: p.DefaultWeight, TargetF: p.TargetF, PitF: 425, Carryover: true}, DefaultParams(p), 38, time.Time{})
		// Off (the default), the cook ends at the target.
		if off := Plan(Profile{Meat: p.ID, WeightLb: p.DefaultWeight, TargetF: p.TargetF, PitF: p.PitF}, DefaultParams(p), 38, time.Time{}); off.PullF != 0 || off.RemainingS <= e.RemainingS {
			t.Errorf("%s: with carryover off: pull %.1f, %.0f min vs %.0f min to the pull", p.ID, off.PullF, off.RemainingS/60, e.RemainingS/60)
		}
		if hot.CarryoverF <= e.CarryoverF {
			t.Errorf("%s: a 425F cook should coast further than a %.0fF one", p.ID, p.PitF)
		}
	}
	if pull, _ := PullTemp(0, 203, 250); pull != 203 {
		t.Error("with no carryover the pull is the target")
	}
}

// restCook is a doneness cook: heating at pitF until the core reaches pullAt,
// then off the heat. The probe's ambient sensor reads near the pit inside
// and falls toward the room outside; the core coasts up by rise and then
// slowly cools. lidAt (if not zero) adds a two-minute lid opening.
func restCook(pitF, pullAt, rise float64, restFor time.Duration, lidAt float64) []Sample {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var ss []Sample
	T, tau := 40.0, 150.0
	dt := 15 * time.Second
	now := start
	lidUntil := time.Time{}
	for T < pullAt {
		if lidAt > 0 && T >= lidAt && lidUntil.IsZero() {
			lidUntil = now.Add(2 * time.Minute)
		}
		amb := pitF - 12
		if now.Before(lidUntil) {
			amb -= 60
		}
		ss = append(ss, Sample{T: now, CoreF: T, PitF: pitF, AmbientF: amb})
		T += (pitF - T) / tau * dt.Minutes()
		now = now.Add(dt)
	}
	pulled, core0 := now, T
	for d := time.Duration(0); d <= restFor; d += dt {
		m := d.Minutes()
		// Rises with a ~6 minute time constant, then cools slowly.
		core := core0 + rise*(1-math.Exp(-m/6)) - 0.08*m
		amb := 75 + (pitF-12-75)*math.Exp(-m/1.5)
		ss = append(ss, Sample{T: pulled.Add(d), CoreF: core, PitF: pitF, AmbientF: amb})
	}
	return ss
}

func TestDetectRest(t *testing.T) {
	ss := restCook(250, 127, 5, 40*time.Minute, 110)
	r, ok := detectRest(ss, 105)
	if !ok {
		t.Fatal("pull not detected")
	}
	if math.Abs(r.coreAtPull-127) > 1 || r.pitAtPull != 250 || !r.peaked {
		t.Errorf("pulled at %.1f from a %.0f pit, peaked %v", r.coreAtPull, r.pitAtPull, r.peaked)
	}
	if r.rise() < 2.5 || r.rise() > 5 {
		t.Errorf("rise %.1f, want most of 5 (less the slow cooling)", r.rise())
	}
	if c := measuredCarryover(r); math.Abs(c-r.rise()/(250-r.coreAtPull)) > 1e-9 {
		t.Errorf("measured c %.4f", c)
	}

	// A lid opening is not a pull, and a rest isn't measured until it peaks.
	if _, ok := detectRest(restCook(250, 127, 5, 0, 110), 105); ok {
		t.Error("a lid opening was taken for a pull")
	}
	early, ok := detectRest(restCook(250, 127, 5, 5*time.Minute, 0), 105)
	if !ok || early.peaked || measuredCarryover(early) != 0 {
		t.Errorf("five minutes into a rest: detected %v, peaked %v", ok, early.peaked)
	}
}

// The live estimate counts down to the pull temperature, says so, and once
// the meat is off the heat follows the rest.
func TestRunPullAndRest(t *testing.T) {
	p, _ := Lookup("whole_chicken")
	prm := DefaultParams(p)
	pull, _ := PullTemp(prm.Carry(p), 165, 300)
	ss := restCook(300, pull+0.3, 6, 40*time.Minute, 0)
	prof := Profile{Meat: p.ID, WeightLb: 5, TargetF: 165, PitF: 300, StartedAt: ss[0].T, Carryover: true}

	upTo := func(core float64) []Sample {
		for i, s := range ss {
			if s.CoreF >= core {
				return ss[:i+1]
			}
		}
		return ss
	}
	run := func(part []Sample) Estimate {
		return Run(Input{Profile: prof, Samples: part, Now: part[len(part)-1].T, Params: prm, PitSetpointF: 300})
	}

	e := run(upTo(140))
	if e.Phase == PhaseDone || e.FinalF != 165 || math.Abs(e.PullF-pull) > 0.01 {
		t.Fatalf("heating: phase %s final %.0f pull %.1f (want %.1f)", e.Phase, e.FinalF, e.PullF, pull)
	}
	if e.Progress >= 1 || e.RemainingS <= 0 {
		t.Errorf("heating: progress %.2f remaining %.0fs", e.Progress, e.RemainingS)
	}

	if e := run(upTo(pull + 0.1)); e.Phase != PhaseDone {
		t.Errorf("at the pull temperature: phase %s, want done", e.Phase)
	}

	e = run(ss)
	if e.Phase != PhaseResting || e.PulledAt == nil {
		t.Fatalf("after the pull: phase %s", e.Phase)
	}
	if !e.RestPeaked || e.RestPeakF <= e.PulledCoreF || e.RestCoreF >= e.RestPeakF {
		t.Errorf("rest: pulled %.1f peak %.1f now %.1f peaked %v", e.PulledCoreF, e.RestPeakF, e.RestCoreF, e.RestPeaked)
	}
	want := prm.Carry(p) * (300 - e.PulledCoreF)
	if math.Abs(e.CarryoverF-want) > 0.01 {
		t.Errorf("expected rise %.2f, want %.2f", e.CarryoverF, want)
	}
}

// A cook whose probe stayed in through the rest teaches the carryover.
func TestCarryoverIsLearned(t *testing.T) {
	p, _ := Lookup("whole_chicken")
	def := DefaultParams(p)
	pull, _ := PullTemp(def.Carry(p), 165, 300)
	var cooks []LearnInput
	for i := 0; i < 4; i++ {
		ss := restCook(300, pull, 14, 40*time.Minute, 0) // coasts much further than the default ~5F
		var reached time.Time
		for _, s := range ss {
			if s.CoreF >= pull {
				reached = s.T
				break
			}
		}
		h := CookHistory{Meat: p.ID, WeightLb: 5, TargetF: 165, StartedAt: ss[0].T, TargetReachedAt: reached, Samples: ss}
		a, ok := Analyze(h)
		if !ok {
			t.Fatal("analysis failed")
		}
		if a.CarryoverC <= 1.5*def.Carry(p) || a.CarryoverRiseF < 9 {
			t.Fatalf("measured c %.4f (rise %.1f), default %.4f", a.CarryoverC, a.CarryoverRiseF, def.Carry(p))
		}
		cooks = append(cooks, LearnInput{History: h, Analysis: a})
	}
	got := Learn(p.ID, cooks, def)
	if got.Carry(p) <= def.Carry(p)*1.2 {
		t.Errorf("learned c %.4f, default %.4f", got.Carry(p), def.Carry(p))
	}
	newPull, _ := PullTemp(got.Carry(p), 165, 300)
	if newPull >= pull-1 {
		t.Errorf("after four hotter rests the pull moved only from %.1f to %.1f", pull, newPull)
	}
	af := LearnAnimal(cooks)
	if prior := PriorFor(presetByID["turkey"], af); prior.Carry(presetByID["turkey"]) <= presetByID["turkey"].CarryoverC {
		t.Error("your rests should nudge the other poultry cuts too")
	}
}

// Physics check, not built on the formula: heat a slab of meat by
// conduction (convective pit, no evaporation), pull it into room air at
// the pull temperature, and watch the core coast. The rise should grow
// with the pit-core gap at the pull, roughly in proportion, as the model
// assumes.
func TestCarryoverScalesWithPitGap(t *testing.T) {
	rise := func(pit, halfThick float64) float64 {
		const (
			n     = 40
			alpha = 1.4e-7 // m^2/s
			k     = 0.45   // W/m/K
			hPit  = 18.0   // W/m^2/K, convection + radiation in a cooker
			hRest = 8.0    // resting in still air
			room  = 75.0
			pull  = 128.0
		)
		dx := halfThick / n
		dt := 0.4 * dx * dx / alpha
		T := make([]float64, n+1) // 0 = centre, n = surface
		for i := range T {
			T[i] = 40
		}
		step := func(air, h float64) {
			next := make([]float64, n+1)
			for i := 0; i <= n; i++ {
				var lap float64
				switch i {
				case 0:
					lap = 2 * (T[1] - T[0])
				case n:
					// Ghost node from the convective boundary condition.
					ghost := T[n-1] - 2*dx*h/k*(T[n]-air)
					lap = T[n-1] - 2*T[n] + ghost
				default:
					lap = T[i-1] - 2*T[i] + T[i+1]
				}
				next[i] = T[i] + alpha*dt/(dx*dx)*lap
			}
			copy(T, next)
		}
		for T[0] < pull {
			step(pit, hPit)
		}
		peak := T[0]
		for s := 0.0; s < 3*3600; s += dt {
			step(room, hRest)
			peak = math.Max(peak, T[0])
		}
		return peak - pull
	}
	for _, L := range []float64{0.02, 0.05} { // a thick steak, a roast
		low, hot := rise(225, L), rise(425, L)
		ratio := hot / low
		gapRatio := (425 - 128.0) / (225 - 128.0)
		t.Logf("half-thickness %.0f mm: +%.1fF from a 225F pit, +%.1fF from 425F (ratio %.2f, gap ratio %.2f)", L*1000, low, hot, ratio, gapRatio)
		if low <= 0 || ratio < 0.6*gapRatio || ratio > 1.4*gapRatio {
			t.Errorf("rise doesn't scale with the pit-core gap: %.2f vs %.2f", ratio, gapRatio)
		}
	}
}

// Meat lifted off to be wrapped, or a lid left open, near the end of the cook
// looks like a pull until the probe is back in the heat: then it wasn't one.
func TestBackOnTheHeatIsNotAPull(t *testing.T) {
	const pitF = 250.0
	var ss []Sample
	start := time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC)
	core := 50.0
	at := func(m float64) time.Time { return start.Add(time.Duration(m * float64(time.Minute))) }
	add := func(m, amb float64) {
		ss = append(ss, Sample{T: at(m), CoreF: core, PitF: pitF, AmbientF: amb})
	}
	m := 0.0
	for ; core < 118; m += 0.5 {
		add(m, pitF-12)
		core += 0.5
	}
	off := m
	for ; m < off+7; m += 0.5 { // seven minutes on the counter
		add(m, 110)
	}
	if _, ok := detectRest(ss, 105); !ok {
		t.Fatal("seven minutes off the heat should look like a pull at the time")
	}
	for ; m < off+20; m += 0.5 {
		add(m, pitF-12)
	}
	if r, ok := detectRest(ss, 105); ok {
		t.Errorf("back on the heat, still taken for a pull at %v", r.pulledAt.Sub(start))
	}
	// The real pull afterwards is still found.
	pulled := m
	for ; m < pulled+30; m += 0.5 {
		add(m, 100)
	}
	r, ok := detectRest(ss, 105)
	if !ok || r.pulledAt.Before(at(pulled-1)) || r.pulledAt.After(at(pulled+1)) {
		t.Errorf("real pull: found %v at %v, want %v", ok, r.pulledAt.Sub(start), at(pulled).Sub(start))
	}
}

// With no Engine or Gauge the pit is read from the probe, and drops when the
// meat comes off. A fast cut must still be seen to rest, not be taken for a
// probe that has slipped out.
func TestRestWithoutAnEngine(t *testing.T) {
	for _, tc := range []struct {
		meat         string
		target, pitF float64
	}{{"ribeye", 130, 250}, {"steak", 130, 400}, {"chicken_thighs", 185, 325}, {"prime_rib", 135, 225}} {
		const room = 75.0
		p, _ := Lookup(tc.meat)
		prm := DefaultParams(p)
		now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		prof := Profile{Meat: p.ID, WeightLb: p.DefaultWeight, TargetF: tc.target, PitF: tc.pitF, StartedAt: now, Carryover: true}
		tau := tauFor(p, p.KMinutes, prof.WeightLb, 0)
		pull, _ := PullTemp(prm.Carry(p), tc.target, tc.pitF)
		var ss []Sample
		core := 40.0
		add := func(air float64) {
			ss = append(ss, Sample{T: now, CoreF: core, PitF: air, AmbientF: air})
			now = now.Add(15 * time.Second)
		}
		for core < pull-1 {
			add(tc.pitF - 10)
			core += (tc.pitF - core) / tau / 4
		}
		for m := 0.0; m < 6; m += 0.25 {
			core += 0.02
			add(room + (tc.pitF-10-room)*math.Exp(-m/1.5))
		}
		e := Run(Input{Profile: prof, Samples: ss, Now: ss[len(ss)-1].T, Params: prm})
		if e.Phase != PhaseResting || e.CheckProbe {
			t.Errorf("%s six minutes off the heat: phase %s, check probe %v", tc.meat, e.Phase, e.CheckProbe)
		}
	}
}
