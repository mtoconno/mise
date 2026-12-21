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
	// AmbientF is the probe's own ambient sensor (the part outside the
	// meat), 0 when unknown. Its fall is how a pull from the heat shows.
	AmbientF float64 `json:"ambient_f,omitempty"`
	// SetF is the Engine's set point at the time, 0 without one.
	SetF float64 `json:"set_f,omitempty"`
	// LidOpen is the Engine's lid-open flag. Without an Engine a lid opening
	// shows only as a dip in the pit reading, which the fit also catches.
	LidOpen bool `json:"lid_open,omitempty"`
}

// Profile describes the cook being estimated.
type Profile struct {
	Meat     string  `json:"meat"`
	WeightLb float64 `json:"weight_lb"`
	// ThicknessIn is the thickest part of the meat, bone not counted, in
	// inches; 0 means not measured.
	ThicknessIn float64    `json:"thickness_in,omitempty"`
	TargetF     float64    `json:"target_f"`
	PitF        float64    `json:"pit_f"` // planned pit temperature
	StartedAt   time.Time  `json:"started_at"`
	WrappedAt   *time.Time `json:"wrapped_at,omitempty"`
	// Carryover: TargetF is where the meat should end up after resting, and
	// the cook ends at the lower pull temperature (see carryover.go). Off,
	// the cook ends at TargetF.
	Carryover bool `json:"carryover,omitempty"`
}

// Input is everything the live estimator needs.
type Input struct {
	Profile      Profile
	Samples      []Sample // chronological
	Now          time.Time
	PitSetpointF float64 // controller set point (Engine), 0 if unknown
	Params       Params
	Spritzes     []time.Time // logged so far this cook, chronological
	Correction   *Correction // the trained correction model, if any (see correct.go)
}

// Phases of a cook.
const (
	PhaseWaiting   = "waiting" // not enough data yet
	PhaseHeating   = "heating" // climbing toward the stall / target
	PhaseStall     = "stall"   // evaporative stall
	PhasePostStall = "post_stall"
	PhaseDone      = "done"    // at the pull temperature: take it off
	PhaseResting   = "resting" // off the heat, coasting up (carryover)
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

	// ModelRemainingS is the physics model's median before the learned
	// self-correction: what learning scores, so the correction never feeds
	// on itself. Calibration is the correction applied (1 = none).
	ModelRemainingS float64 `json:"model_remaining_s"`
	Calibration     float64 `json:"calibration,omitempty"`
	// Correction is the correction model's factor (see correct.go), on top
	// of Calibration; absent when it isn't applied.
	Correction float64 `json:"correction,omitempty"`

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

	// Carryover, for cuts that have it (see carryover.go); all zero for the
	// rest. FinalF is the target (where the core should end up after
	// resting); the estimate counts down to PullF.
	FinalF     float64 `json:"final_f,omitempty"`
	PullF      float64 `json:"pull_f,omitempty"`
	CarryoverF float64 `json:"carryover_f,omitempty"` // expected rise while resting
	// Once the meat is off the heat (PhaseResting).
	PulledAt    *time.Time `json:"pulled_at,omitempty"`
	PulledCoreF float64    `json:"pulled_core_f,omitempty"`
	RestPeakF   float64    `json:"rest_peak_f,omitempty"`
	RestPeaked  bool       `json:"rest_peaked,omitempty"` // the core has turned down
	RestCoreF   float64    `json:"rest_core_f,omitempty"` // core now

	// Settling: the meat is still cold, so the finish time leans on the
	// plan made at the start (see settle).
	Settling bool `json:"settling,omitempty"`

	// CheckProbe: the core reading stopped coming from the meat (see
	// exposed.go), so the estimate is carrying on from the last good one.
	CheckProbe bool `json:"check_probe,omitempty"`

	Confidence string   `json:"confidence"` // low / medium / high
	Warnings   []string `json:"warnings,omitempty"`
}

// setCarryover records the pull temperature for a cut with carryover.
func (e *Estimate) setCarryover(c, finalF, pullF, riseF float64) {
	if c > 0 {
		e.FinalF, e.PullF, e.CarryoverF = finalF, pullF, riseF
	}
}

// ---------------------------------------------------------------------------
// Physics helpers

func tauFor(p Preset, k, weight, thick float64) float64 {
	if weight <= 0 {
		weight = p.DefaultWeight
	}
	return k * math.Pow(weight, p.Alpha) * p.ThicknessFactor(weight, thick)
}

// kFor is tauFor backwards: the coefficient a fitted time constant implies.
func kFor(p Preset, tau, weight, thick float64) float64 {
	return tau / (math.Pow(math.Max(weight, 0.5), p.Alpha) * p.ThicknessFactor(weight, thick))
}

const wrapStallFactor = 0.6 // wrapping shortens the evaporative stall

// wrapTauFactor: foil or paper speeds heating about 8%.
const wrapTauFactor = 0.92

// tauMods are the known changes to the heating time constant during a cook.
// The fit divides them out, so it always measures baseline (unwrapped,
// pre-stall) heating, and predictions put them back where they apply.
type tauMods struct {
	postStall float64    // multiplier once the stall is over (learned; 1 = none)
	postSlope float64    // how that heating changes per F (see postTauScale)
	wrappedAt *time.Time // foil/paper from here on
}

func (m tauMods) post() float64 {
	if m.postStall <= 0 {
		return 1
	}
	return m.postStall
}

// at is the multiplier for heating from bin a to bin b; afterStall says
// whether that stretch is past the stall. It is relative to tauScale(gamma),
// which the fit applies to every stretch.
func (m tauMods) at(p Preset, gamma float64, a, b bin, afterStall bool) float64 {
	f := 1.0
	if afterStall {
		T := (a.core + b.core) / 2
		f *= m.post() * postTauScale(p, gamma, m.postSlope, T) / tauScale(gamma, T)
	}
	if m.wrappedAt != nil && !a.t.Before(*m.wrappedAt) {
		f *= wrapTauFactor
	}
	return f
}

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
	startF       float64 // when active: the core temperature it began at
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

// After the stall the surface has dried, so evaporation no longer grows as
// the meat warms and gamma stops applying. Heating then tends to hold steady
// or pick up toward the end. The time constant becomes linear in its own
// right:
//
//	tau(T) = tau(pivot) * (1 + slope*(T-pivot))
//
// slope is learned from your cooks (0: constant; negative: speeds up). The
// pivot is the middle of the post-stall range, so slope and the overall
// level (the post-stall factor) can be learned separately.
const (
	minPostSlope = -0.015
	maxPostSlope = 0.008
)

func postPivotF(p Preset) float64 { return (p.StallEndF + p.TargetF) / 2 }

// postTauScale is tau(T)/tau140 after the stall, before the post-stall factor.
func postTauScale(p Preset, gamma, slope, T float64) float64 {
	pivot := postPivotF(p)
	return tauScale(gamma, pivot) * math.Max(1+slope*(T-pivot), 0.2)
}

// postStallMinutes is the time to heat from t0 to t1 after the stall, in
// closed form (as newtonMinutes, with postTauScale for the time constant).
func postStallMinutes(p Preset, tau140, gamma, slope, tp, t0, t1 float64) float64 {
	if t1 <= t0 {
		return 0
	}
	pivot := postPivotF(p)
	a := 1 + slope*(tp-pivot)
	m := tau140 * tauScale(gamma, pivot) * (a*math.Log((tp-t0)/(tp-t1)) - slope*(t1-t0))
	return math.Max(m, 0)
}

// stallOnsetF is where the stall is expected to begin. The core still climbs
// a little during the stall (Params.StallClimbF), and that climb is part of
// the stall's length: heating resumes from where the stall leaves off, not
// from where it began.
func stallOnsetF(p Preset) float64 { return (p.StallStartF + p.StallEndF) / 2 }

// minutesToTarget integrates the piecewise model from core temperature T.
// tau is the heating time constant before the stall; after it, heating runs
// at tau*post, changing by postSlope per F (the surface has dried, so both
// can differ).
func minutesToTarget(p Preset, T, tp, target, tau, post, gamma, postSlope, totalStall, climb float64, st stallState) float64 {
	if T >= target {
		return 0
	}
	tp = math.Max(tp, target+10)
	if !p.Stall || target <= p.StallEndF {
		return newtonMinutes(tau, gamma, tp, T, target)
	}
	onset := stallOnsetF(p)
	after := func(from float64) float64 {
		return postStallMinutes(p, tau*post, gamma, postSlope, tp, from, target)
	}
	switch {
	case st.done:
		return after(T)
	case st.active:
		return st.remainingMin + after(math.Max(T, st.startF+climb))
	case T < onset:
		return newtonMinutes(tau, gamma, tp, T, onset) + totalStall + after(onset+climb)
	case T < p.StallEndF:
		// Past the expected onset with no stall yet: it may still come, with
		// a likelihood that fades toward the top of the band.
		frac := (p.StallEndF - T) / (p.StallEndF - onset)
		return frac*totalStall + after(T+frac*climb)
	}
	return after(T)
}

// ---------------------------------------------------------------------------
// Data preparation

type bin struct {
	t    time.Time
	core float64
	pit  float64
	hasP bool
	lid  bool    // a lid-open reading fell in this minute
	amb  float64 // the probe's own ambient sensor, 0 when unknown
	set  float64 // the Engine's set point, 0 when unknown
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
		cur.lid = cur.lid || s.LidOpen
		if s.AmbientF > 0 {
			cur.amb = s.AmbientF
		}
		if s.SetF > 0 {
			cur.set = s.SetF
		}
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
//
// mult gives the known time-constant multiplier for each pair (wrap,
// post-stall); nil means 1.
func fitTheta(bins []bin, target, gamma, theta0, theta0SD float64, ex exclusion, now time.Time, halfLife time.Duration, mult func(a, b bin) float64) fitResult {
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
		if math.Abs(b.pit-a.pit) > 40 || disturbed(bins[i:j+1]) {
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
		m := 1.0
		if mult != nil {
			m = mult(a, b)
		}
		x := gap * dt / (tauScale(gamma, (a.core+b.core)/2) * m)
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

// disturbed reports a lid opening, or a pit dip well below both ends, inside
// a stretch: the pit used for the heating rate (the ends' average) would
// overstate the heat the meat really got.
func disturbed(span []bin) bool {
	lo := math.Min(span[0].pit, span[len(span)-1].pit) - 30
	for _, b := range span {
		if b.lid || (b.hasP && b.pit < lo) {
			return true
		}
	}
	return false
}

// lagMinutes is how long after the start the centre still lags the surface:
// half an hour or more for a roast, less for a steak, which may be done in
// not much longer than that.
func lagMinutes(tau float64) float64 {
	return math.Max(math.Min(30, 0.2*tau), 0.12*tau)
}

// fitAndDetect fits the heating rate and locates the stall in two passes:
// first excluding the whole stall band to get an unbiased heating rate,
// then, once the actual stall is located, excluding only that interval so
// heating data inside the band (for a stall that came late, early or not
// at all) is used.
func fitAndDetect(bins []bin, p Preset, target, gamma, theta0, theta0SD float64, spritzes []time.Time, now time.Time, halfLife time.Duration, mods tauMods) (fitResult, *time.Time, *time.Time) {
	// For the first stretch of a cook the centre lags the surface (heat has
	// not penetrated yet), which the lumped model cannot describe.
	var lagEnd time.Time
	if len(bins) > 0 {
		lag := lagMinutes(1 / theta0)
		lagEnd = bins[0].t.Add(time.Duration(lag * float64(time.Minute)))
	}
	bins = bridgeDips(bins, spritzes)
	ex := exclusion{before: lagEnd}
	if p.Stall {
		ex.loF, ex.hiF = p.StallStartF-5, p.StallEndF+5
	}
	// Before the stall is located, heating above the band counts as post-stall.
	above := func(a, b bin) float64 {
		return mods.at(p, gamma, a, b, p.Stall && math.Min(a.core, b.core) > p.StallEndF+5)
	}
	fit := fitTheta(bins, target, gamma, theta0, theta0SD, ex, now, halfLife, above)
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
	mult := above
	if end != nil {
		e := *end
		mult = func(a, b bin) float64 { return mods.at(p, gamma, a, b, !a.t.Before(e)) }
	}
	fit2 := fitTheta(bins, target, gamma, theta0, theta0SD, ex2, now, halfLife, mult)
	if fit2.n >= fit.n {
		fit = fit2
	}
	return fit, start, end
}

// livePostStall measures how much slower the meat is heating now that the
// stall is over than it did before it. Meat that has dried out on the
// surface and is pushing collagen-rich tissue past 190F often heats much
// slower than the pre-stall rate suggests, and how much slower varies from
// cook to cook, so the readings since the stall ended are fitted on their own,
// shrunk toward the learned factor: a few minutes of data barely move it, an
// hour or more speaks for itself.
func livePostStall(bins []bin, p Preset, target, gamma, theta, prior, slope float64, end time.Time, logSD float64, wrappedAt *time.Time, spritzes []time.Time, now time.Time) float64 {
	const settle = 10 * time.Minute // the climb out of the stall is not yet steady
	bins = bridgeDips(bins, spritzes)
	ex := exclusion{before: end.Add(settle)}
	mods := tauMods{postSlope: slope, wrappedAt: wrappedAt}
	mult := func(a, b bin) float64 { return mods.at(p, gamma, a, b, true) }
	th0 := theta / prior
	f := fitTheta(bins, target, gamma, th0, 2*th0*logSD, ex, now, 30*time.Minute, mult)
	if f.n == 0 {
		return prior
	}
	return clamp(theta/f.theta, 0.4, 3)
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
	post          float64 // tau multiplier after the stall
	postSlope     float64 // and its change per F
	gamma         float64
	stallTotal    float64 // expected stall, unwrapped minutes
	climb         float64 // F the core gains during it
	stallSD       float64 // log SD of stall length
	st            stallState
	stallUsed     float64 // during a stall: unwrapped minutes already spent
	wrapped       bool
	pitSD         float64
}

// normCDF and normQuantile are the standard normal's CDF and inverse.
func normCDF(x float64) float64      { return 0.5 * math.Erfc(-x/math.Sqrt2) }
func normQuantile(u float64) float64 { return -math.Sqrt2 * math.Erfcinv(2*u) }

// stallLeft is the unwrapped stall time still to come, for the stall-length
// draw z (standard normal), given that the stall has already lasted used
// minutes. The length is lognormal around total; conditioning on S > used
// (inverse-CDF sampling of the truncated distribution) means a stall that
// runs long is expected to run longer, rather than to end any minute now.
func stallLeft(total, logSD, used, z float64) float64 {
	if total <= 0 {
		return 0
	}
	if logSD <= 0 || used <= 0 {
		return math.Max(total*math.Exp(logSD*z)-used, 0)
	}
	uMin := math.Min(normCDF(math.Log(used/total)/logSD), 0.995)
	u := uMin + (1-uMin)*normCDF(z)
	return math.Max(total*math.Exp(logSD*normQuantile(u))-used, 0)
}

func quantiles(in mcInput) (p10, p50, p90 float64) {
	const n = 400
	// Fixed seed: common random numbers keep successive estimates stable.
	rng := rand.New(rand.NewPCG(0x6d697365, 0x62627131))
	out := make([]float64, n)
	logSD := in.thSD / in.theta
	for i := range out {
		th := in.theta * math.Exp(rng.NormFloat64()*logSD)
		z := rng.NormFloat64()
		tp := in.tp + rng.NormFloat64()*in.pitSD
		st := in.st
		total := in.stallTotal * math.Exp(z*in.stallSD)
		if st.active {
			st.remainingMin = stallLeft(in.stallTotal, in.stallSD, in.stallUsed, z)
			if in.wrapped {
				st.remainingMin *= wrapStallFactor
			}
		} else if in.wrapped {
			total *= wrapStallFactor
		}
		post := in.post
		if post <= 0 {
			post = 1
		}
		out[i] = minutesToTarget(in.p, in.T, tp, in.target, 1/th, post, in.gamma, in.postSlope, total, in.climb, st)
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
	// With carryover the cook ends at the pull temperature.
	carry := 0.0
	if prof.Carryover {
		carry = prm.Carry(p)
	}
	finalF := prof.TargetF
	pullF, riseF := PullTemp(carry, finalF, prof.PitF)
	prof.TargetF = pullF
	tau := tauFor(p, prm.KMinutes, prof.WeightLb, prof.ThicknessIn)
	wrapped := prof.WrappedAt != nil
	stall := expectedStallMinutes(p, prm, prof.WeightLb, prof.PitF, wrapped)
	if wrapped {
		tau *= wrapTauFactor
	}
	in := mcInput{
		p: p, T: startCoreF, tp: prof.PitF, target: prof.TargetF,
		theta: 1 / tau, thSD: prm.KLogSD / tau, post: prm.PostStall(), postSlope: prm.PostStallSlope, gamma: prm.Gamma,
		stallTotal: expectedStallMinutes(p, prm, prof.WeightLb, prof.PitF, false), stallSD: prm.StallLogSD, climb: prm.StallClimb(),
		wrapped: wrapped, pitSD: 10,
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
	e.setCarryover(carry, finalF, pullF, riseF)
	e.setETAs(now)
	if prof.PitF < prof.TargetF+25 {
		e.Warnings = append(e.Warnings, "Pit temperature is very close to the target; the cook may never finish.")
	}
	return e
}

// Run produces the live estimate for an in-progress cook.
func Run(in Input) Estimate {
	p, _ := Lookup(in.Profile.Meat)
	k := in.Params.KMinutes
	if k == 0 {
		k = p.KMinutes
	}
	var exposed bool
	in.Samples, exposed = meatSamples(in.Samples, tauFor(p, k, in.Profile.WeightLb, in.Profile.ThicknessIn), in.Profile.PitF)
	if n := len(in.Samples); n > 0 && (exposed || in.Now.Sub(in.Samples[n-1].T) > staleAfter) {
		return carryOn(in, exposed)
	}
	return runOn(in)
}

// runOn is Run on readings known to be from the meat.
func runOn(in Input) Estimate {
	prof := in.Profile
	orig := prof // TargetF below becomes the pull temperature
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

	// Pit forecast: the controller's set point (and how far off it this pit
	// runs) beats the recent average beats the plan.
	pitF := in.PitSetpointF
	pitSD := 6.0
	if pitF > 0 {
		pitF += pitOffset(bins, in.PitSetpointF)
	}
	if pitF <= 0 {
		pitF = recentPit(bins, now, 15*time.Minute, prof.PitF)
		pitSD = 12
	}

	// Carryover: the cook ends at the pull temperature. Once the meat is off
	// the heat the pit that counts is the one it was pulled from, and only
	// the data from before the pull describes the heating.
	carry := 0.0
	if prof.Carryover {
		carry = prm.Carry(p)
	}
	finalF := prof.TargetF
	var rest restInfo
	resting := false
	if carry > 0 {
		rest, resting = detectRest(in.Samples, finalF-maxCarryoverF-3)
	}
	pullPit := pitF
	if resting {
		if rest.pitAtPull > 0 {
			pullPit = rest.pitAtPull
		}
		k := len(bins)
		for k > 5 && !bins[k-1].t.Before(rest.pulledAt) {
			k--
		}
		bins = bins[:k]
		last, core = bins[len(bins)-1], bins[len(bins)-1].core
	}
	pullF, riseF := PullTemp(carry, finalF, pullPit)
	prof.TargetF = pullF
	reached := false // the core has been at the pull temperature
	for _, b := range bins {
		reached = reached || b.core >= pullF
	}

	// Prior tau and live fit.
	tau0 := tauFor(p, prm.KMinutes, prof.WeightLb, prof.ThicknessIn)
	theta0 := 1 / tau0
	mods := tauMods{postStall: prm.PostStall(), postSlope: prm.PostStallSlope, wrappedAt: prof.WrappedAt}
	fit, stallStart, stallEnd := fitAndDetect(bins, p, prof.TargetF, prm.Gamma, theta0, theta0*prm.KLogSD, in.Spritzes, now, 2*time.Hour, mods)
	// The fit measures baseline heating (wrap and post-stall divided out), so
	// the wrap speed-up applies in full from the moment of wrapping.
	tau := 1 / fit.theta
	if prof.WrappedAt != nil {
		tau *= wrapTauFactor
	}
	post := prm.PostStall()
	if stallEnd != nil {
		post = livePostStall(bins, p, prof.TargetF, prm.Gamma, fit.theta, post, prm.PostStallSlope, *stallEnd, prm.KLogSD, prof.WrappedAt, in.Spritzes, now)
	}

	e := Estimate{
		TauMinutes:    tau,
		KMinutes:      kFor(p, tau, prof.WeightLb, prof.ThicknessIn),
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

	e.setCarryover(carry, finalF, pullF, riseF)
	if resting {
		e.Phase = PhaseResting
		e.Progress = 1
		e.Confidence = "high"
		e.PulledAt = &rest.pulledAt
		e.PulledCoreF, e.RestPeakF, e.RestPeaked = rest.coreAtPull, rest.peakF, rest.peaked
		e.RestCoreF = in.Samples[len(in.Samples)-1].CoreF
		// The rise to expect from where it actually came off.
		e.CarryoverF = math.Min(carry*math.Max(pullPit-rest.coreAtPull, 0), maxCarryoverF)
		e.setETAs(now)
		return e
	}
	if core >= prof.TargetF || reached {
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
	var stallUsed float64
	switch {
	case stallStart != nil && stallEnd == nil:
		st.active, st.startF = true, e.StallTempF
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
		stallUsed = used
		// The median of what's left, given the stall has lasted this long.
		rem := stallLeft(totalStall, stallSD, used, 0)
		if wrapped {
			rem *= wrapStallFactor
		}
		st.remainingMin = rem
		e.StallRemainingMin = rem
		e.StallExpectedMin = elapsed + rem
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
		e.StallExpectedMin = totalStall
		if wrapped {
			e.StallExpectedMin *= wrapStallFactor
		}
	}

	p10, p50, p90 := quantiles(mcInput{
		p: p, T: core, tp: pitF, target: prof.TargetF,
		theta: 1 / tau, thSD: (1 / tau) * fit.thetaSD / fit.theta, // same relative SD
		post: post, postSlope: prm.PostStallSlope,
		gamma:      prm.Gamma,
		stallTotal: totalStall, stallSD: stallSD, climb: prm.StallClimb(), st: st, stallUsed: stallUsed,
		wrapped: wrapped, pitSD: pitSD,
	})
	e.SpritzCount = len(in.Spritzes)
	if e.SpritzEveryMin = spritzInterval(in.Spritzes); e.SpritzEveryMin == 0 && prm.SpritzShare >= 0.5 {
		e.SpritzEveryMin = prm.SpritzEvery
	}

	// mise's own estimate only: the Combustion probe's prediction is
	// recorded beside it for comparison but never mixed in.
	e.ModelRemainingS = p50 * 60
	cal := prm.Calibration(e.Phase)
	if cal != 1 {
		e.Calibration = cal
	}
	if f := in.Correction.factor(prof, prm, e); f != 1 {
		e.Correction = f
		cal *= f
	}
	e.RemainingS, e.P10S, e.P90S = p50*60*cal, p10*60*cal, p90*60*cal

	if pitF < prof.TargetF+20 {
		e.Warnings = append(e.Warnings, "Pit is barely above the target temperature; raise the pit or expect a very long finish.")
	}
	if fit.n < 10 {
		e.Warnings = append(e.Warnings, "Few usable data points yet; leaning on the meat profile and past cooks.")
	}
	e.settle(orig, prm, in.Samples, core, now)
	e.Confidence = confidence(prm.NCooks, fit.n, e.Progress)
	e.setETAs(now)
	return e
}

// Until the meat has warmed a fair way the live fit has little to go on:
// early readings mostly show heat soaking in, and a few minutes either way
// swing the estimate by an hour. So the plan made at the start stands until
// the core is settleFrom of the way from where it started to the finish, and
// the live estimate takes over by settleTo (about 87-120F for a shoulder,
// 66-85F for a prime rib).
const (
	settleFrom = 0.3
	settleTo   = 0.5
)

func (e *Estimate) settle(prof Profile, prm Params, ss []Sample, core float64, now time.Time) {
	if len(ss) == 0 {
		return
	}
	// Where the meat started (the probe takes a few minutes to settle, so
	// the coldest reading early on) and where the cook ends.
	start := ss[0].CoreF
	for _, s := range ss {
		if s.T.Sub(ss[0].T) > 15*time.Minute {
			break
		}
		start = math.Min(start, s.CoreF)
	}
	end := prof.TargetF
	if e.PullF > 0 {
		end = e.PullF
	}
	frac := (core - start) / math.Max(end-start, 1)
	w := clamp((frac-settleFrom)/(settleTo-settleFrom), 0, 1)
	if w >= 1 {
		return
	}
	plan := Plan(prof, prm, start, prof.StartedAt)
	gone := now.Sub(prof.StartedAt).Seconds()
	floor := 0.05 * plan.RemainingS // past the plan: still some time left
	mix := func(live, planned float64) float64 {
		planned = math.Max(planned-gone, floor)
		return math.Exp(w*math.Log(math.Max(live, 1)) + (1-w)*math.Log(math.Max(planned, 1)))
	}
	e.RemainingS = mix(e.RemainingS, plan.RemainingS)
	e.P10S = math.Min(mix(e.P10S, plan.P10S), e.RemainingS)
	e.P90S = math.Max(mix(e.P90S, plan.P90S), e.RemainingS)
	e.Settling = true
}

// steadyTau is how quickly the finish time shown follows a new estimate.
const steadyTau = 20 * time.Minute

// Steady eases a fresh estimate toward the one shown dt ago, in clock time:
// each update moves the finish time part of the way, so one noisy fit, a
// spritz or a short bump doesn't jerk it around, while a real change (a
// long stall, the stall ending) still comes through within half an hour.
// Near the end it follows more closely (a quarter of the time left), so the
// countdown doesn't lag. Only cooks still under way are steadied;
// ModelRemainingS stays the raw model.
func Steady(prev Estimate, prevAt time.Time, e Estimate, now time.Time) Estimate {
	active := func(ph string) bool {
		return ph == PhaseWaiting || ph == PhaseHeating || ph == PhaseStall || ph == PhasePostStall
	}
	if prev.ETA.IsZero() || !active(prev.Phase) || !active(e.Phase) {
		return e
	}
	// No time since the last one (a re-estimate on a spritz): no movement.
	dt := math.Max(now.Sub(prevAt).Seconds(), 0)
	tau := math.Max(math.Min(steadyTau.Seconds(), e.RemainingS/4), 30)
	a := 1 - math.Exp(-dt/tau)
	ease := func(was, raw time.Time) float64 {
		t := was.Add(time.Duration(a * float64(raw.Sub(was))))
		return math.Max(t.Sub(now).Seconds(), 0)
	}
	e.RemainingS = ease(prev.ETA, e.ETA)
	e.P10S = math.Min(ease(prev.ETAEarly, e.ETAEarly), e.RemainingS)
	e.P90S = math.Max(ease(prev.ETALate, e.ETALate), e.RemainingS)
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

// pitOffset is how far from its set point the pit has been running: the
// median over the latest half hour of settled readings. Settled means the lid
// is shut and the pit has had time to come up to temperature, at the start
// and after each change of set point. 0 until there is enough of that.
func pitOffset(bins []bin, setF float64) float64 {
	const (
		warmup  = 45 * time.Minute // from the start of the cook
		settle  = 30 * time.Minute // after a new set point
		want    = 30               // readings (minutes)
		atLeast = 10
		maxOff  = 30.0
	)
	dip := pitDips(bins)
	at := func(b bin) float64 {
		if b.set > 0 {
			return b.set
		}
		return setF
	}
	var v []float64
	var changed time.Time
	for i, b := range bins {
		if i > 0 && math.Abs(at(b)-at(bins[i-1])) > 1 {
			changed = b.t
		}
		if !b.hasP || dip[i] || b.t.Sub(bins[0].t) < warmup || (!changed.IsZero() && b.t.Sub(changed) < settle) {
			continue
		}
		v = append(v, b.pit-at(b))
	}
	if len(v) < atLeast {
		return 0
	}
	v = append([]float64(nil), v[max(len(v)-want, 0):]...)
	sort.Float64s(v)
	return clamp(v[len(v)/2], -maxOff, maxOff)
}

// recentPit is the median pit temperature over the window: robust to the
// dips from opening the lid (including loading the meat at the start).
func recentPit(bins []bin, now time.Time, window time.Duration, fallback float64) float64 {
	dip := pitDips(bins)
	var v, all []float64
	for i := len(bins) - 1; i >= 0 && now.Sub(bins[i].t) <= window; i-- {
		if bins[i].hasP {
			all = append(all, bins[i].pit)
			if !dip[i] {
				v = append(v, bins[i].pit)
			}
		}
	}
	if len(v) == 0 {
		v = all
	}
	if len(v) == 0 {
		return fallback
	}
	sort.Float64s(v)
	return v[len(v)/2]
}

// pitDips flags the readings taken while the lid was open or the pit was
// recovering from it: a reading marked as a lid opening, or one that fell
// pitDipF or more below the highest pit of the previous few minutes. The dip
// lasts until the pit is back within 15F of where it was (or maxPitDip has
// passed: by then it is the real pit). A deliberate turn-down falls more
// slowly than a lid opening and is not flagged.
func pitDips(bins []bin) []bool {
	const (
		pitDipF   = 30
		lookback  = 5 * time.Minute
		maxPitDip = 20 * time.Minute
	)
	out := make([]bool, len(bins))
	var ref float64
	var since time.Time
	in := false
	lo := 0
	for i, b := range bins {
		if in && b.hasP && (b.pit >= ref-15 || b.t.Sub(since) > maxPitDip) {
			in = false
		}
		if in {
			out[i] = true
			continue
		}
		for lo < i && b.t.Sub(bins[lo].t) > lookback {
			lo++
		}
		hi := 0.0
		for k := lo; k < i; k++ {
			if bins[k].hasP {
				hi = math.Max(hi, bins[k].pit)
			}
		}
		if b.lid || (b.hasP && hi > 0 && b.pit < hi-pitDipF) {
			in, ref, since = true, hi, b.t
			out[i] = true
		}
	}
	return out
}

func clamp(v, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, v))
}
