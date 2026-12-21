package estimator

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// synthCook generates a cook with a hidden "true" k and stall length, using
// the same physical picture the estimator assumes plus sensor noise.
func synthCook(meat string, weight, pit, kTrue, stallTrue float64, seed uint64) (CookHistory, float64) {
	return synthCookSpritz(meat, weight, pit, kTrue, stallTrue, seed, 0, 0)
}

// synthCookSpritz also spritzes every spritzEvery minutes (from 90 minutes
// in), each costing spritzCost minutes of heating (or of extra stall).
func synthCookSpritz(meat string, weight, pit, kTrue, stallTrue float64, seed uint64, spritzEvery, spritzCost float64) (CookHistory, float64) {
	p, _ := Lookup(meat)
	rng := rand.New(rand.NewPCG(seed, 7))
	tau := kTrue * math.Pow(weight, p.Alpha)
	gTrue := DefaultParams(p).Gamma
	start := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	T := 38.0
	var samples []Sample
	var reached time.Time
	stallLeft := stallTrue * math.Sqrt(weight/p.RefWeightLb) * clamp((250-(p.StallStartF+p.StallEndF)/2)/(pit-(p.StallStartF+p.StallEndF)/2), 0.4, 3)
	stallTotal := stallLeft
	var spritzes []time.Time
	pause := 0.0
	dip := 0.0 // probe reading pulled down by a spritz
	nextSpritz := 90.0
	onset := (p.StallStartF + p.StallEndF) / 2
	inStall := false
	stallDone := false
	for s := 0; s < 36*3600; s += 15 {
		now := start.Add(time.Duration(s) * time.Second)
		pitNow := pit + 4*math.Sin(float64(s)/900) + rng.NormFloat64()*2
		dt := 15.0 / 60
		if spritzEvery > 0 && float64(s)/60 >= nextSpritz && T < p.TargetF-5 {
			spritzes = append(spritzes, now)
			nextSpritz += spritzEvery
			dip = 2.5
			if inStall {
				stallLeft += spritzCost
				stallTotal += spritzCost
			} else {
				pause += spritzCost
			}
		}
		if p.Stall && !stallDone && !inStall && T >= onset {
			inStall = true
		}
		if pause > 0 && !inStall {
			pause -= dt
		} else if inStall {
			// Plateau: creep ~6F over the stall, then heating resumes.
			T += 6 / math.Max(stallTotal, 1) * dt
			stallLeft -= dt
			if stallLeft <= 0 {
				inStall, stallDone = false, true
			}
		} else {
			T += (pitNow - T) / (tau * tauScale(gTrue, T)) * dt
		}
		samples = append(samples, Sample{T: now, CoreF: T - dip + rng.NormFloat64()*0.2, PitF: pitNow})
		dip = math.Max(dip-2.5/32, 0) // recovers over ~8 minutes
		if T >= p.TargetF && reached.IsZero() {
			reached = now
			break
		}
	}
	return CookHistory{
		Meat: meat, WeightLb: weight, TargetF: p.TargetF,
		StartedAt: start, TargetReachedAt: reached, Samples: samples, Spritzes: spritzes,
	}, reached.Sub(start).Minutes()
}

func TestPlanIsRealistic(t *testing.T) {
	now := time.Now()
	cases := []struct {
		meat           string
		weight, pit    float64
		minHrs, maxHrs float64
	}{
		{"brisket", 12, 250, 10, 16},
		{"brisket", 12, 225, 13, 21}, // 1.1-1.75 h/lb
		{"pork_shoulder", 8, 250, 9, 15},
		{"pork_spare_ribs", 3, 250, 4, 7.5},
		{"beef_plate_ribs", 5, 250, 7, 10}, // 6-10 h at 250-275F
		{"beef_plate_ribs", 5, 275, 6, 8},
		{"whole_chicken", 5, 275, 2, 4},
		{"tri_tip", 2.5, 225, 1.2, 2.8},
	}
	for _, c := range cases {
		p, _ := Lookup(c.meat)
		e := Plan(Profile{Meat: c.meat, WeightLb: c.weight, TargetF: p.TargetF, PitF: c.pit}, DefaultParams(p), 38, now)
		h := e.RemainingS / 3600
		if h < c.minHrs || h > c.maxHrs {
			t.Errorf("%s %.1flb @%.0f: planned %.1fh, want %.1f-%.1fh", c.meat, c.weight, c.pit, h, c.minHrs, c.maxHrs)
		}
		if !(e.P10S < e.RemainingS && e.RemainingS < e.P90S) {
			t.Errorf("%s: band not ordered: %v %v %v", c.meat, e.P10S, e.RemainingS, e.P90S)
		}
	}
}

func TestLiveEstimateConvergesOnHiddenTruth(t *testing.T) {
	// The real brisket heats 25% slower and stalls 40% longer than the prior.
	p, _ := Lookup("brisket")
	cook, actualMin := synthCook("brisket", 12, 250, p.KMinutes*1.25, p.StallMinutes*1.4, 1)
	prior := Plan(Profile{Meat: "brisket", WeightLb: 12, TargetF: p.TargetF, PitF: 250}, DefaultParams(p), 38, cook.StartedAt)
	priorErr := math.Abs(prior.RemainingS/60-actualMin) / actualMin

	checkpoints := []float64{0.3, 0.5, 0.7, 0.9}
	var lastErr float64
	for _, frac := range checkpoints {
		cut := cook.StartedAt.Add(time.Duration(frac*actualMin) * time.Minute)
		var ss []Sample
		for _, s := range cook.Samples {
			if s.T.After(cut) {
				break
			}
			ss = append(ss, s)
		}
		e := Run(Input{
			Profile: Profile{Meat: "brisket", WeightLb: 12, TargetF: p.TargetF, PitF: 250, StartedAt: cook.StartedAt},
			Samples: ss, Now: cut, PitSetpointF: 250, Params: DefaultParams(p),
		})
		actualRem := actualMin * (1 - frac)
		err := math.Abs(e.RemainingS/60-actualRem) / actualMin // as a share of the whole cook
		t.Logf("at %2.0f%%: phase=%-10s est=%5.0fmin actual=%5.0fmin (err %.1f%% of cook) tau=%.0f fit=%d",
			frac*100, e.Phase, e.RemainingS/60, actualRem, err*100, e.TauMinutes, e.FitPoints)
		lastErr = err
	}
	t.Logf("prior plan error: %.1f%% of cook", priorErr*100)
	if lastErr > 0.05 {
		t.Errorf("late-cook error %.1f%% too large", lastErr*100)
	}
}

func TestStallDetected(t *testing.T) {
	p, _ := Lookup("pork_shoulder")
	cook, actualMin := synthCook("pork_shoulder", 8, 250, p.KMinutes, p.StallMinutes, 2)
	// Find a moment mid-stall: halfway up the ~6F plateau.
	var cut time.Time
	var ss []Sample
	for _, s := range cook.Samples {
		ss = append(ss, s)
		if s.CoreF > (p.StallStartF+p.StallEndF)/2+3 {
			cut = s.T
			break
		}
	}
	e := Run(Input{
		Profile: Profile{Meat: "pork_shoulder", WeightLb: 8, TargetF: p.TargetF, PitF: 250, StartedAt: cook.StartedAt},
		Samples: ss, Now: cut, PitSetpointF: 250, Params: DefaultParams(p),
	})
	if e.Phase != PhaseStall {
		t.Fatalf("phase = %s, want stall (rate %.1fF/h)", e.Phase, e.RateFPerHour)
	}
	actualRem := cook.TargetReachedAt.Sub(cut).Minutes()
	if math.Abs(e.RemainingS/60-actualRem) > 0.12*actualMin {
		t.Errorf("mid-stall remaining %.0fmin vs actual %.0fmin", e.RemainingS/60, actualRem)
	}
}

func TestLearningImprovesPlan(t *testing.T) {
	p, _ := Lookup("pork_shoulder")
	kTrue, stallTrue := p.KMinutes*0.8, p.StallMinutes*1.5 // this pit runs differently
	var inputs []LearnInput
	for i := 0; i < 6; i++ {
		c, _ := synthCook("pork_shoulder", 7+float64(i%3), 250, kTrue, stallTrue, uint64(10+i))
		a, ok := Analyze(c)
		if !ok {
			t.Fatalf("cook %d not analysable", i)
		}
		t.Logf("cook %d: k=%.1f (true %.1f) stallRef=%.0f (true %.0f)", i, a.KMinutes, kTrue, a.StallRefMinutes, stallTrue)
		inputs = append([]LearnInput{{Analysis: a, History: c}}, inputs...)
	}
	learned := Learn("pork_shoulder", inputs, DefaultParams(p))
	t.Logf("learned: %+v", learned)

	test, actual := synthCook("pork_shoulder", 9, 250, kTrue, stallTrue, 99)
	prof := Profile{Meat: "pork_shoulder", WeightLb: 9, TargetF: p.TargetF, PitF: 250}
	before := Plan(prof, DefaultParams(p), 38, test.StartedAt).RemainingS / 60
	after := Plan(prof, learned, 38, test.StartedAt).RemainingS / 60
	t.Logf("actual %.0fmin, default plan %.0fmin, learned plan %.0fmin", actual, before, after)
	if math.Abs(after-actual) >= math.Abs(before-actual) {
		t.Errorf("learning did not improve the plan")
	}
	if math.Abs(after-actual)/actual > 0.1 {
		t.Errorf("learned plan still %.0f%% off", 100*math.Abs(after-actual)/actual)
	}
}

// Spritzing dips the probe reading and costs heating time. Logging spritzes
// should make the live estimate at least as good as not logging them, and
// learning should pick up the habit.
func TestSpritzLogging(t *testing.T) {
	const every, cost = 45.0, 7.0
	var logged, unlogged, n float64
	for _, meat := range []string{"pork_shoulder", "brisket", "beef_plate_ribs", "pork_spare_ribs"} {
		p, _ := Lookup(meat)
		w := map[string]float64{"pork_shoulder": 8, "brisket": 12, "beef_plate_ribs": 4.5, "pork_spare_ribs": 3}[meat]
		for seed := uint64(100); seed < 106; seed++ {
			kT := p.KMinutes * math.Exp(float64(int(seed%5)-2)*0.08)
			c, actual := synthCookSpritz(meat, w, 250, kT, p.StallMinutes, seed, every, cost)
			for _, frac := range []float64{0.25, 0.5, 0.75} {
				cut := c.StartedAt.Add(time.Duration(actual*frac) * time.Minute)
				var ss []Sample
				var sp []time.Time
				for _, s := range c.Samples {
					if s.T.After(cut) {
						break
					}
					ss = append(ss, s)
				}
				for _, x := range c.Spritzes {
					if !x.After(cut) {
						sp = append(sp, x)
					}
				}
				rem := c.TargetReachedAt.Sub(cut).Minutes()
				prof := Profile{Meat: meat, WeightLb: w, TargetF: p.TargetF, PitF: 250, StartedAt: c.StartedAt}
				a := Run(Input{Profile: prof, Samples: ss, Now: cut, PitSetpointF: 250, Params: DefaultParams(p)})
				b := Run(Input{Profile: prof, Samples: ss, Now: cut, PitSetpointF: 250, Params: DefaultParams(p), Spritzes: sp})
				unlogged += math.Abs(a.RemainingS/60-rem) / actual * 100
				logged += math.Abs(b.RemainingS/60-rem) / actual * 100
				n++
			}
		}
	}
	t.Logf("mean |error| (%% of cook): spritzes logged %.1f, not logged %.1f", logged/n, unlogged/n)
	if logged > unlogged {
		t.Errorf("logging spritzes made estimates worse")
	}

	p, _ := Lookup("pork_shoulder")
	var inputs []LearnInput
	for i := 0; i < 4; i++ {
		c, _ := synthCookSpritz("pork_shoulder", 8, 250, p.KMinutes, p.StallMinutes, uint64(40+i), every, cost)
		a, ok := Analyze(c)
		if !ok {
			t.Fatal("not analysable")
		}
		inputs = append([]LearnInput{{Analysis: a, History: c}}, inputs...)
	}
	learned := Learn("pork_shoulder", inputs, DefaultParams(p))
	t.Logf("learned habit: spritz every %.0f min on %.0f%% of cooks", learned.SpritzEvery, learned.SpritzShare*100)
	if learned.SpritzEvery != every || learned.SpritzShare != 1 {
		t.Errorf("spritz habit not learned: %+v", learned)
	}
}

func TestMeatTypeSharing(t *testing.T) {
	// Your pit cooks beef 30% faster than the presets assume.
	b, _ := Lookup("brisket")
	var inputs []LearnInput
	for i := 0; i < 4; i++ {
		c, _ := synthCook("brisket", 12, 250, b.KMinutes*0.7, b.StallMinutes, uint64(60+i))
		a, ok := Analyze(c)
		if !ok {
			t.Fatal("not analysable")
		}
		inputs = append(inputs, LearnInput{Analysis: a, History: c})
	}
	af := LearnAnimal(inputs)
	chuck, _ := Lookup("chuck_roast")
	prior := PriorFor(chuck, af)
	ratio := prior.KMinutes / chuck.KMinutes
	t.Logf("beef factors %+v -> chuck roast k %.0f (default %.0f, ratio %.2f)", af, prior.KMinutes, chuck.KMinutes, ratio)
	if ratio > 0.85 || ratio < 0.7 {
		t.Errorf("chuck roast prior should move toward 0.7x (shrunk), got %.2f", ratio)
	}
	pork, _ := Lookup("pork_shoulder")
	if PriorFor(pork, AnimalFactors{}).KMinutes != pork.KMinutes {
		t.Error("pork should be unaffected by beef cooks")
	}
}

// A brief slow-down that ends by climbing out of the stall band is a blip,
// not a stall, even though it exits via the band rather than recovering.
func TestShortSlowdownLeavingBandIsNotAStall(t *testing.T) {
	p, _ := Lookup("pork_shoulder")
	start := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	const tau = 300.0
	T := p.StallEndF - 30
	flatLeft, flatDone := 0, false
	var bins []bin
	for m := 0; m < 400 && T < p.StallEndF+10; m++ {
		bins = append(bins, bin{t: start.Add(time.Duration(m) * time.Minute), core: T, pit: 250, hasP: true})
		if !flatDone && T >= p.StallEndF+1 { // a 12-minute flat spot near the top of the band
			flatLeft, flatDone = 12, true
		}
		if flatLeft > 0 {
			flatLeft--
			continue
		}
		T += (250 - T) / tau // exactly the expected rate otherwise
	}
	if s, e := detectStall(bins, p, tau, 0, nil); s != nil {
		t.Errorf("12-minute flat spot read as a stall: %v - %v", s.Format("15:04"), e)
	}
}

// A spritz in the last few minutes, before the reading recovers, must not
// show up as cooling in the fit's input.
func TestBridgeDipsHoldsUnrecoveredDip(t *testing.T) {
	start := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	var bins []bin
	for m := 0; m < 60; m++ {
		core := 120 + 0.3*float64(m)
		if m >= 57 {
			core -= 2.5 // dip from a spritz at minute 57
		}
		bins = append(bins, bin{t: start.Add(time.Duration(m) * time.Minute), core: core, pit: 250, hasP: true})
	}
	out := bridgeDips(bins, []time.Time{start.Add(57 * time.Minute)})
	pre := bins[56].core
	for _, b := range out[57:] {
		if b.core < pre {
			t.Fatalf("reading after an unrecovered spritz dips below %.1f: %.1f", pre, b.core)
		}
	}
	if bins[58].core >= pre {
		t.Fatal("test setup: input should dip")
	}
}
