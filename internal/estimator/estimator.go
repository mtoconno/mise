package estimator

import (
	"math"
	"math/rand/v2"
	"sort"
	"time"
)

// Sample is one observation during a cook.
type Sample struct {
	T     time.Time `json:"t"`
	CoreF float64   `json:"core_f"`
	PitF  float64   `json:"pit_f"` // 0 when unknown
}

// Profile describes the cook being estimated.
type Profile struct {
	Meat      string     `json:"meat"`
	WeightLb  float64    `json:"weight_lb"`
	TargetF   float64    `json:"target_f"`
	PitF      float64    `json:"pit_f"` // planned pit temperature
	StartedAt time.Time  `json:"started_at"`
	WrappedAt *time.Time `json:"wrapped_at,omitempty"`
}

// DevicePrediction is the Combustion probe's own prediction, if available.
type DevicePrediction struct {
	Seconds    int     `json:"seconds"`
	SetPointF  float64 `json:"set_point_f"`
	Predicting bool    `json:"predicting"`
}

// Input is everything the live estimator needs.
type Input struct {
	Profile      Profile
	Samples      []Sample // chronological
	Now          time.Time
	PitSetpointF float64 // controller set point (Engine), 0 if unknown
	Device       *DevicePrediction
	Params       Params
	Spritzes     []time.Time // logged so far this cook, chronological
}

// Phases of a cook.
const (
	PhaseWaiting   = "waiting" // not enough data yet
	PhaseHeating   = "heating" // climbing toward the stall / target
	PhaseStall     = "stall"   // evaporative stall
	PhasePostStall = "post_stall"
	PhaseDone      = "done"
)

// Estimate is the estimator's output.
type Estimate struct {
	Phase      string    `json:"phase"`
	RemainingS float64   `json:"remaining_s"`
	P10S       float64   `json:"p10_s"`
	P90S       float64   `json:"p90_s"`
	ETA        time.Time `json:"eta"`
	ETAEarly   time.Time `json:"eta_early"`
	ETALate    time.Time `json:"eta_late"`
	Progress   float64   `json:"progress"` // 0..1 by temperature

	ModelRemainingS  float64  `json:"model_remaining_s"`
	DeviceRemainingS *float64 `json:"device_remaining_s,omitempty"`
	DeviceWeight     float64  `json:"device_weight"`

	TauMinutes    float64 `json:"tau_minutes"` // at 140F
	Gamma         float64 `json:"gamma"`       // slow-down of heating per F
	KMinutes      float64 `json:"k_minutes"`   // implied per-cook coefficient
	PriorKMinutes float64 `json:"prior_k_minutes"`
	FitPoints     int     `json:"fit_points"`
	RateFPerHour  float64 `json:"rate_f_per_hour"`
	PitForecastF  float64 `json:"pit_forecast_f"`
	StartCoreF    float64 `json:"start_core_f"`

	StallStartedAt    *time.Time `json:"stall_started_at,omitempty"`
	StallEndedAt      *time.Time `json:"stall_ended_at,omitempty"`
	StallElapsedMin   float64    `json:"stall_elapsed_min"`
	StallRemainingMin float64    `json:"stall_remaining_min"`
	StallExpectedMin  float64    `json:"stall_expected_min"`
	// StallTempF is where the stall began (once seen) or is expected to begin;
	// 0 for cuts that don't stall.
	StallTempF        float64 `json:"stall_temp_f,omitempty"`
	StallTempObserved bool    `json:"stall_temp_observed,omitempty"`

	SpritzCount    int     `json:"spritz_count"`
	SpritzEveryMin float64 `json:"spritz_every_min"` // this cook's spritz interval so far, else your habit

	Confidence string   `json:"confidence"` // low / medium / high
	Warnings   []string `json:"warnings,omitempty"`
}

// ---------------------------------------------------------------------------
// Physics helpers

func tauFor(p Preset, k, weight float64) float64 {
	if weight <= 0 {
		weight = p.DefaultWeight
	}
	return k * math.Pow(weight, p.Alpha)
}

const wrapStallFactor = 0.6 // wrapping shortens the evaporative stall

// expectedStallMinutes is the total stall length for this cook.
func expectedStallMinutes(p Preset, prm Params, weight, pitF float64, wrapped bool) float64 {
	if !p.Stall {
		return 0
	}
	ref := p.RefWeightLb
	if ref <= 0 {
		ref = p.DefaultWeight
	}
	mid := (p.StallStartF + p.StallEndF) / 2
	pf := (250 - mid) / math.Max(pitF-mid, 1)
	pf = clamp(pf, 0.4, 3)
	d := prm.StallMinutes * math.Sqrt(math.Max(weight, 0.5)/ref) * pf
	if wrapped {
		d *= wrapStallFactor
	}
	return d
}

// stallState describes where the cook is relative to the stall.
type stallState struct {
	done         bool    // stall finished (or skipped past)
	active       bool    // currently stalled
	remainingMin float64 // when active
}

// Heating slows as the meat warms: surface evaporation grows with
// temperature, so the effective time constant rises roughly linearly,
// tau(T) = tau140 * (1 + gamma*(T-100)) / (1 + 40*gamma), where tau140 is
// the time constant at 140F (so k keeps the same meaning for any gamma).
const maxGamma = 0.015

// tauScale is tau(T)/tau140.
func tauScale(gamma, T float64) float64 {
	return math.Max((1+gamma*(T-100))/(1+40*gamma), 0.2)
}

// newtonMinutes is the time to heat from t0 to t1 with pit tp, integrating
// dt = tau(T) dT / (tp - T) in closed form.
func newtonMinutes(tau140, gamma, tp, t0, t1 float64) float64 {
	if t1 <= t0 {
		return 0
	}
	a := 1 + gamma*(tp-100)
	m := tau140 / (1 + 40*gamma) * (a*math.Log((tp-t0)/(tp-t1)) - gamma*(t1-t0))
	return math.Max(m, 0)
}

// stallOnsetF is where the stall is expected to begin; the stall itself is a
// plateau (a few degrees of creep), after which heating resumes.
func stallOnsetF(p Preset) float64 { return (p.StallStartF + p.StallEndF) / 2 }

// minutesToTarget integrates the piecewise model from core temperature T.
func minutesToTarget(p Preset, T, tp, target, tau, gamma, totalStall float64, st stallState) float64 {
	if T >= target {
		return 0
	}
	tp = math.Max(tp, target+10)
	onset := stallOnsetF(p)
	stallRelevant := p.Stall && target > p.StallEndF && !st.done
	if !stallRelevant {
		return newtonMinutes(tau, gamma, tp, T, target)
	}
	if st.active {
		return st.remainingMin + newtonMinutes(tau, gamma, tp, T, target)
	}
	if T < onset {
		return newtonMinutes(tau, gamma, tp, T, onset) + totalStall + newtonMinutes(tau, gamma, tp, onset, target)
	}
	if T < p.StallEndF {
		// Past the expected onset with no stall yet: it may still come, with
		// a likelihood that fades toward the top of the band.
		frac := (p.StallEndF - T) / (p.StallEndF - onset)
		return frac*totalStall + newtonMinutes(tau, gamma, tp, T, target)
	}
	return newtonMinutes(tau, gamma, tp, T, target)
}

// ---------------------------------------------------------------------------
// Data preparation

type bin struct {
	t    time.Time
	core float64
	pit  float64
	hasP bool
}

// toBins averages samples into one-minute bins.
func toBins(samples []Sample, fallbackPit float64) []bin {
	var out []bin
	var cur bin
	var n, np int
	var sumC, sumP float64
	var key int64 = math.MinInt64
	flush := func() {
		if n == 0 {
			return
		}
		cur.core = sumC / float64(n)
		if np > 0 {
			cur.pit = sumP / float64(np)
			cur.hasP = true
		} else {
			cur.pit = fallbackPit
		}
		out = append(out, cur)
	}
	for _, s := range samples {
		k := s.T.Unix() / 60
		if k != key {
			flush()
			key = k
			cur = bin{t: time.Unix(k*60+30, 0)}
			n, np, sumC, sumP = 0, 0, 0, 0
		}
		n++
		sumC += s.CoreF
		if s.PitF > 0 {
			np++
			sumP += s.PitF
		}
	}
	flush()
	return out
}

// trimWarmup drops the readings taken before the probe settled into the
// meat: a probe inserted into cold meat reads ambient first and then falls.
func trimWarmup(bins []bin) []bin {
	if len(bins) < 3 {
		return bins
	}
	limit := bins[0].t.Add(30 * time.Minute)
	minI := 0
	for i, b := range bins {
		if b.t.After(limit) {
			break
		}
		if b.core < bins[minI].core {
			minI = i
		}
	}
	// Only trim when there was a meaningful drop.
	if bins[0].core-bins[minI].core > 3 {
		return bins[minI:]
	}
	return bins
}

// slopePerMin fits core(t) by least squares over bins[lo:hi].
func slopePerMin(bins []bin, lo, hi int) float64 {
	n := float64(hi - lo)
	if n < 2 {
		return 0
	}
	t0 := bins[lo].t
	var sx, sy, sxx, sxy float64
	for _, b := range bins[lo:hi] {
		x := b.t.Sub(t0).Minutes()
		sx += x
		sy += b.core
		sxx += x * x
		sxy += x * b.core
	}
	den := n*sxx - sx*sx
	if den == 0 {
		return 0
	}
	return (n*sxy - sx*sy) / den
}

// ---------------------------------------------------------------------------
// Fitting

type fitResult struct {
	theta   float64 // 1/tau140, per minute
	thetaSD float64
	n       int
	sse     float64 // weighted residual sum of squares (unregularised fit)
	sw      float64
}

// exclusion marks data the heating fit must ignore because stall dynamics
// are modelled separately: either a temperature band (before the stall has
// been located) or the detected stall interval.
type exclusion struct {
	loF, hiF float64 // temperature band; zero values disable
	from, to time.Time
	before   time.Time // heat-penetration lag at the start of the cook
	after    time.Time // drop data after this (e.g. a wrap); zero = keep
}

func (e exclusion) drop(a, b bin) bool {
	if a.t.Before(e.before) {
		return true
	}
	if !e.after.IsZero() && b.t.After(e.after) {
		return true
	}
	if e.hiF > 0 && math.Max(a.core, b.core) >= e.loF && math.Min(a.core, b.core) <= e.hiF {
		return true
	}
	if !e.from.IsZero() && b.t.After(e.from) && (e.to.IsZero() || a.t.Before(e.to)) {
		return true
	}
	return false
}

// fitTheta estimates 1/tau140 from the observed heating rate, as a MAP
// estimate with a Gaussian prior centred on theta0. If halfLife > 0, recent
// data are weighted more heavily.
func fitTheta(bins []bin, target, gamma, theta0, theta0SD float64, ex exclusion, now time.Time, halfLife time.Duration) fitResult {
	const lag = 5 * time.Minute
	var sxx, sxy, sw float64
	type pair struct{ x, y, w float64 }
	var pairs []pair
	j := 0
	for i := range bins {
		if j <= i {
			j = i + 1
		}
		for j < len(bins) && bins[j].t.Sub(bins[i].t) < lag {
			j++
		}
		if j >= len(bins) {
			break
		}
		a, b := bins[i], bins[j]
		dt := b.t.Sub(a.t).Minutes()
		if dt > 8 {
			continue // gap in data
		}
		if math.Abs(b.pit-a.pit) > 40 {
			continue // lid opened / fire event
		}
		if math.Max(a.core, b.core) >= target || ex.drop(a, b) {
			continue
		}
		gap := (a.pit+b.pit)/2 - (a.core+b.core)/2
		if gap <= 5 {
			continue
		}
		w := 1.0
		if halfLife > 0 {
			age := max(now.Sub(b.t), 0) // a reading stamped slightly ahead isn't "fresher"
			w = math.Pow(0.5, age.Hours()/halfLife.Hours())
		}
		x := gap * dt / tauScale(gamma, (a.core+b.core)/2)
		y := b.core - a.core
		pairs = append(pairs, pair{x, y, w})
		sxx += w * x * x
		sxy += w * x * y
		sw += w
	}

	// Residual noise (per pair), floored; pairs overlap 5:1, so inflate.
	noiseVar := 0.25
	var rss float64
	if sxx > 0 {
		th := sxy / sxx
		for _, pr := range pairs {
			d := pr.y - th*pr.x
			rss += pr.w * d * d
		}
		if len(pairs) > 10 {
			noiseVar = math.Max(rss/sw, 0.25)
		}
	}
	noiseVar *= 5

	lambda := noiseVar / (theta0SD * theta0SD)
	theta := (sxy + lambda*theta0) / (sxx + lambda)
	sd := math.Sqrt(noiseVar / (sxx + lambda))
	// Keep the estimate physically sane: within 3x of the prior.
	theta = clamp(theta, theta0/3, theta0*3)
	return fitResult{theta: theta, thetaSD: sd, n: len(pairs), sse: rss, sw: sw}
}

// fitAndDetect fits the heating rate and locates the stall in two passes:
// first excluding the whole stall band to get an unbiased heating rate,
// then, once the actual stall is located, excluding only that interval so
// heating data inside the band (for a stall that came late, early or not
// at all) is used.
func fitAndDetect(bins []bin, p Preset, target, gamma, theta0, theta0SD float64, spritzes []time.Time, now time.Time, halfLife time.Duration) (fitResult, *time.Time, *time.Time) {
	// For the first stretch of a cook the centre lags the surface (heat has
	// not penetrated yet), which the lumped model cannot describe.
	var lagEnd time.Time
	if len(bins) > 0 {
		lag := math.Max(30, 0.12/theta0)
		lagEnd = bins[0].t.Add(time.Duration(lag * float64(time.Minute)))
	}
	bins = bridgeDips(bins, spritzes)
	ex := exclusion{before: lagEnd}
	if p.Stall {
		ex.loF, ex.hiF = p.StallStartF-5, p.StallEndF+5
	}
	fit := fitTheta(bins, target, gamma, theta0, theta0SD, ex, now, halfLife)
	if !p.Stall {
		return fit, nil, nil
	}
	start, end := detectStall(bins, p, 1/fit.theta, gamma, spritzes)
	ex2 := exclusion{before: lagEnd}
	if start != nil {
		ex2.from = start.Add(-10 * time.Minute)
		if end != nil {
			ex2.to = *end
		}
	}
	fit2 := fitTheta(bins, target, gamma, theta0, theta0SD, ex2, now, halfLife)
	if fit2.n >= fit.n {
		fit = fit2
	}
	return fit, start, end
}

// detectStall scans the cook for the evaporative stall: a sustained period
// in or near the stall band where the meat climbs at under half the rate the
// heating model expects.
//
// Short slow-downs (a spritz, a lid opening) are not the stall: entry is not
// allowed right after a spritz, and a "stall" that ends within minStall is
// discarded.
func detectStall(bins []bin, p Preset, tau140, gamma float64, spritzes []time.Time) (start, end *time.Time) {
	if !p.Stall || len(bins) < 15 {
		return nil, nil
	}
	const window = 20 // minutes
	const minStall = 25 * time.Minute
	recovered := 0
	afterSpritz := func(from, to time.Time) bool {
		for _, s := range spritzes {
			if !s.Before(from.Add(-spritzSkip)) && !s.After(to) {
				return true
			}
		}
		return false
	}
	var recStart time.Time
	for k := window; k < len(bins); k++ {
		lo := k - window
		// Require the window to be roughly contiguous.
		if bins[k].t.Sub(bins[lo].t) > 30*time.Minute {
			continue
		}
		b := bins[k]
		rate := slopePerMin(bins, lo, k+1)
		expected := (b.pit - b.core) / (tau140 * tauScale(gamma, b.core))
		if start == nil {
			if b.core >= p.StallStartF-8 && b.core <= p.StallEndF+8 && rate < 0.5*expected &&
				!afterSpritz(bins[lo].t, b.t) {
				t := bins[lo+window/2].t
				start = &t
			}
			continue
		}
		if b.core >= p.StallEndF+5 {
			// Climbed out of the band. If it had already started recovering,
			// that is when the stall ended (the window lags).
			t := b.t
			if recovered > 0 {
				t = recStart
			}
			if t.Sub(*start) < minStall {
				return nil, nil // a short blip, and the band is behind us
			}
			end = &t
			return start, end
		}
		if rate > 0.8*expected {
			recovered++
			if recovered == 1 {
				recStart = bins[lo+window/2].t // the window lags; use its centre
			}
			if recovered >= 15 {
				if recStart.Sub(*start) < minStall {
					start, recovered = nil, 0 // a blip, not the stall
					continue
				}
				t := recStart
				end = &t
				return start, end
			}
		} else {
			recovered = 0
		}
	}
	return start, end
}

// ---------------------------------------------------------------------------
// Monte Carlo

type mcInput struct {
	p             Preset
	T, tp, target float64
	theta, thSD   float64 // 1/tau140, per minute
	gamma         float64
	stallTotal    float64
	stallSD       float64 // log SD of stall length
	st            stallState
	pitSD         float64
}

func quantiles(in mcInput) (p10, p50, p90 float64) {
	const n = 400
	// Fixed seed: common random numbers keep successive estimates stable.
	rng := rand.New(rand.NewPCG(0x6d697365, 0x62627131))
	out := make([]float64, n)
	logSD := in.thSD / in.theta
	for i := range out {
		th := in.theta * math.Exp(rng.NormFloat64()*logSD)
		sf := math.Exp(rng.NormFloat64() * in.stallSD)
		tp := in.tp + rng.NormFloat64()*in.pitSD
		st := in.st
		st.remainingMin *= sf
		out[i] = minutesToTarget(in.p, in.T, tp, in.target, 1/th, in.gamma, in.stallTotal*sf, st)
	}
	sort.Float64s(out)
	return out[n/10], out[n/2], out[n*9/10]
}

// ---------------------------------------------------------------------------
// Public API

// Plan estimates a cook before it starts (or with no data yet).
func Plan(prof Profile, prm Params, startCoreF float64, now time.Time) Estimate {
	p, _ := Lookup(prof.Meat)
	if startCoreF <= 0 {
		startCoreF = 38 // straight from the fridge
	}
	tau := tauFor(p, prm.KMinutes, prof.WeightLb)
	stall := expectedStallMinutes(p, prm, prof.WeightLb, prof.PitF, prof.WrappedAt != nil)
	in := mcInput{
		p: p, T: startCoreF, tp: prof.PitF, target: prof.TargetF,
		theta: 1 / tau, thSD: prm.KLogSD / tau, gamma: prm.Gamma,
		stallTotal: stall, stallSD: prm.StallLogSD, pitSD: 10,
	}
	p10, p50, p90 := quantiles(in)
	every := 0.0
	if prm.SpritzShare >= 0.5 {
		every = prm.SpritzEvery
	}
	e := Estimate{
		SpritzEveryMin:   every,
		Phase:            PhaseWaiting,
		RemainingS:       p50 * 60,
		P10S:             p10 * 60,
		P90S:             p90 * 60,
		ModelRemainingS:  p50 * 60,
		TauMinutes:       tau,
		KMinutes:         prm.KMinutes,
		PriorKMinutes:    prm.KMinutes,
		Gamma:            prm.Gamma,
		PitForecastF:     prof.PitF,
		StartCoreF:       startCoreF,
		StallExpectedMin: stall,
		Confidence:       confidence(prm.NCooks, 0, 0),
	}
	e.setETAs(now)
	if prof.PitF < prof.TargetF+25 {
		e.Warnings = append(e.Warnings, "Pit temperature is very close to the target; the cook may never finish.")
	}
	return e
}

// Run produces the live estimate for an in-progress cook.
func Run(in Input) Estimate {
	prof := in.Profile
	p, _ := Lookup(prof.Meat)
	prm := in.Params
	if prm.KMinutes == 0 {
		prm = DefaultParams(p)
	}
	now := in.Now

	bins := trimWarmup(toBins(in.Samples, prof.PitF))
	if len(bins) < 5 {
		start := 0.0
		if len(bins) > 0 {
			start = bins[len(bins)-1].core
		}
		e := Plan(prof, prm, start, now)
		e.Warnings = append(e.Warnings, "Collecting data; using the pre-cook plan.")
		return e
	}

	last := bins[len(bins)-1]
	startCore := bins[0].core
	core := last.core

	// Pit forecast: controller set point beats recent average beats plan.
	pitF := in.PitSetpointF
	pitSD := 6.0
	if pitF <= 0 {
		pitF = recentPit(bins, now, 15*time.Minute, prof.PitF)
		pitSD = 12
	}

	// Prior tau and live fit.
	tau0 := tauFor(p, prm.KMinutes, prof.WeightLb)
	theta0 := 1 / tau0
	fit, stallStart, stallEnd := fitAndDetect(bins, p, prof.TargetF, prm.Gamma, theta0, theta0*prm.KLogSD, in.Spritzes, now, 2*time.Hour)
	tau := 1 / fit.theta
	if prof.WrappedAt != nil {
		// Foil/paper speeds the climb about 8%. Right after wrapping the fit
		// is all unwrapped heating, so apply the speed-up in full; fade it out
		// over two hours as post-wrap readings take over the (2 h half-life)
		// fit and already show the faster climb.
		since := now.Sub(*prof.WrappedAt).Minutes()
		tau *= 1 - 0.08*(1-clamp(since/120, 0, 1))
	}

	e := Estimate{
		TauMinutes:    tau,
		KMinutes:      tau / math.Pow(math.Max(prof.WeightLb, 0.5), p.Alpha),
		PriorKMinutes: prm.KMinutes,
		Gamma:         prm.Gamma,
		FitPoints:     fit.n,
		PitForecastF:  pitF,
		StartCoreF:    startCore,
	}
	e.Progress = clamp((core-startCore)/math.Max(prof.TargetF-startCore, 1), 0, 1)

	// Recent rate (last 20 minutes).
	lo := len(bins) - 1
	for lo > 0 && last.t.Sub(bins[lo-1].t) <= 20*time.Minute {
		lo--
	}
	e.RateFPerHour = slopePerMin(bins, lo, len(bins)) * 60

	if core >= prof.TargetF {
		e.Phase = PhaseDone
		e.Progress = 1
		e.Confidence = "high"
		e.setETAs(now)
		return e
	}

	// Stall.
	wrapped := prof.WrappedAt != nil
	totalStall := expectedStallMinutes(p, prm, prof.WeightLb, pitF, false)
	e.StallStartedAt, e.StallEndedAt = stallStart, stallEnd
	if p.Stall {
		e.StallTempF = stallOnsetF(p)
		if stallStart != nil {
			for _, b := range bins {
				if !b.t.Before(*stallStart) {
					e.StallTempF, e.StallTempObserved = b.core, true
					break
				}
			}
		}
	}
	st := stallState{}
	stallSD := prm.StallLogSD
	switch {
	case stallStart != nil && stallEnd == nil:
		st.active = true
		e.Phase = PhaseStall
		elapsed := now.Sub(*stallStart).Minutes()
		e.StallElapsedMin = elapsed
		// Normalised stall progress, accounting for a mid-stall wrap.
		var used float64
		if wrapped && prof.WrappedAt.After(*stallStart) {
			before := prof.WrappedAt.Sub(*stallStart).Minutes()
			used = before + (elapsed-before)/wrapStallFactor
		} else if wrapped {
			used = elapsed / wrapStallFactor
		} else {
			used = elapsed
		}
		remainingUnwrapped := math.Max(totalStall-used, 0.12*totalStall)
		rem := remainingUnwrapped
		if wrapped {
			rem *= wrapStallFactor
		}
		st.remainingMin = rem
		e.StallRemainingMin = rem
		e.StallExpectedMin = totalStall
		if wrapped {
			e.StallExpectedMin = elapsed + rem
		}
		// Uncertainty shrinks as the stall progresses.
		frac := clamp(used/math.Max(totalStall, 1), 0, 0.8)
		stallSD *= math.Sqrt(1 - frac)
	case stallEnd != nil:
		st.done = true
		e.Phase = PhasePostStall
		e.StallElapsedMin = stallEnd.Sub(*stallStart).Minutes()
		e.StallExpectedMin = e.StallElapsedMin
	default:
		e.Phase = PhaseHeating
		if p.Stall && core > p.StallEndF+8 {
			st.done = true // climbed past the band without stalling
			e.Phase = PhasePostStall
		}
		if wrapped {
			totalStall *= wrapStallFactor
		}
		e.StallExpectedMin = totalStall
	}

	p10, p50, p90 := quantiles(mcInput{
		p: p, T: core, tp: pitF, target: prof.TargetF,
		theta: 1 / tau, thSD: (1 / tau) * fit.thetaSD / fit.theta, // same relative SD
		gamma:      prm.Gamma,
		stallTotal: totalStall, stallSD: stallSD, st: st, pitSD: pitSD,
	})
	e.SpritzCount = len(in.Spritzes)
	if e.SpritzEveryMin = spritzInterval(in.Spritzes); e.SpritzEveryMin == 0 && prm.SpritzShare >= 0.5 {
		e.SpritzEveryMin = prm.SpritzEvery
	}

	e.ModelRemainingS = p50 * 60
	e.RemainingS, e.P10S, e.P90S = p50*60, p10*60, p90*60

	// Blend with the probe's own prediction. Its model does not foresee the
	// stall, so for stall-prone meats it runs far short until the stall is
	// behind us: it is used (and recorded for learning) only after that.
	stallAhead := p.Stall && !st.done
	if d := in.Device; d != nil && d.Predicting && d.Seconds > 0 &&
		math.Abs(d.SetPointF-prof.TargetF) <= 2 && !stallAhead {
		ds := float64(d.Seconds)
		e.DeviceRemainingS = &ds
		w := clamp(prm.DeviceWeight, 0, 1)
		e.DeviceWeight = w
		blended := math.Exp(w*math.Log(ds) + (1-w)*math.Log(math.Max(e.RemainingS, 1)))
		ratio := blended / math.Max(e.RemainingS, 1)
		e.RemainingS = blended
		e.P10S *= ratio
		e.P90S *= ratio
	}

	if pitF < prof.TargetF+20 {
		e.Warnings = append(e.Warnings, "Pit is barely above the target temperature; raise the pit or expect a very long finish.")
	}
	if fit.n < 10 {
		e.Warnings = append(e.Warnings, "Few usable data points yet; leaning on the meat profile and past cooks.")
	}
	e.Confidence = confidence(prm.NCooks, fit.n, e.Progress)
	e.setETAs(now)
	return e
}

func (e *Estimate) setETAs(now time.Time) {
	e.ETA = now.Add(time.Duration(e.RemainingS) * time.Second)
	e.ETAEarly = now.Add(time.Duration(e.P10S) * time.Second)
	e.ETALate = now.Add(time.Duration(e.P90S) * time.Second)
}

func confidence(nCooks, fitPoints int, progress float64) string {
	score := math.Min(float64(nCooks), 5)/5*0.4 + math.Min(float64(fitPoints), 120)/120*0.3 + progress*0.3
	switch {
	case score > 0.6:
		return "high"
	case score > 0.3:
		return "medium"
	default:
		return "low"
	}
}

// recentPit is the median pit temperature over the window: robust to the
// dips from opening the lid (including loading the meat at the start).
func recentPit(bins []bin, now time.Time, window time.Duration, fallback float64) float64 {
	var v []float64
	for i := len(bins) - 1; i >= 0 && now.Sub(bins[i].t) <= window; i-- {
		if bins[i].hasP {
			v = append(v, bins[i].pit)
		}
	}
	if len(v) == 0 {
		return fallback
	}
	sort.Float64s(v)
	return v[len(v)/2]
}

func clamp(v, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, v))
}
