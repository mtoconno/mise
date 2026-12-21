package estimator

import (
	"math"
	"runtime"
	"sync"
	"time"
)

// The correction model: a small ridge regression, trained on your own
// finished cooks, that predicts how far off the physics estimate will be
// from the state of the cook (how far along it is, how big the cut, how the
// heating and the stall compare with what was expected). The self-correction
// (Params.Calib) fixes a constant bias per cut and phase; this looks for
// patterns across every cut on top of it.
//
// It only ever adjusts the estimate when that has been shown to help: each
// cook is predicted by a model trained on the others, and unless those
// predictions beat the plain estimate clearly, the correction stays off.
// The Combustion prediction is never an input.

// Correction is the trained model.
type Correction struct {
	Version int       `json:"version"`
	On      bool      `json:"on"`             // it beat the plain estimate, so it is applied
	Coef    []float64 `json:"coef,omitempty"` // one per correctionFeatures entry
	NCooks  int       `json:"n_cooks"`        // cooks it was trained on
	Need    int       `json:"need"`           // cooks before it can switch on
	// Average miss in the time left, in percent, on cooks left out of the
	// training: without the correction and with it. 0 until Need cooks.
	ErrBefore float64 `json:"err_before,omitempty"`
	ErrAfter  float64 `json:"err_after,omitempty"`
}

// CorrectionVersion changes with the features or their scaling; a model
// saved by another version is ignored until the next retrain.
const CorrectionVersion = 1

const (
	// MaxCorrectionCooks is how many of the latest cooks train the model.
	MaxCorrectionCooks = 60

	correctionMinCooks = 12
	correctionRidge    = 4.0  // pseudo-cooks pulling each coefficient to zero
	correctionMaxLog   = 0.35 // the correction stays within x0.70 to x1.42
	correctionRowLog   = 0.7  // one checkpoint's say is capped at x2 either way
	correctionMinGain  = 0.05 // the share of the error it has to remove
	correctionMinDrop  = 0.01 // and how much in all: a percentage point
	correctionMinT     = 1.5  // and how consistently (paired t across cooks)
	correctionRows     = 16   // checkpoints replayed per cook
)

// correctionFeatures describes the state of a cook to the model, each entry
// scaled to roughly -1..1. nil when the correction doesn't apply: before the
// live fit is in charge, and once the meat is done.
func correctionFeatures(prof Profile, prm Params, e Estimate) []float64 {
	base := e.ModelRemainingS * prm.Calibration(e.Phase)
	if e.CheckProbe || e.Progress < settleFrom || base < minScoredLeft.Seconds() {
		return nil
	}
	x := make([]float64, 11)
	switch e.Phase {
	case PhaseHeating:
		x[0] = 1
	case PhaseStall:
		x[1] = 1
	case PhasePostStall:
		x[2] = 1
	default:
		return nil
	}
	p, _ := Lookup(prof.Meat)
	in := func(v float64) float64 { return clamp(v, -2, 2) }
	x[3] = in((e.Progress - 0.65) / 0.25)
	x[4] = in(math.Log(math.Max(prof.WeightLb, 0.5)/p.DefaultWeight) / 0.5)
	x[5] = in(math.Log(p.ThicknessFactor(prof.WeightLb, prof.ThicknessIn)) / 0.4)
	x[6] = in((e.PitForecastF - p.PitF) / 40)
	if e.KMinutes > 0 && e.PriorKMinutes > 0 {
		k := e.KMinutes
		if prof.WrappedAt != nil {
			k /= wrapTauFactor
		}
		x[7] = in(math.Log(k/e.PriorKMinutes) / 0.3)
	}
	if e.StallStartedAt != nil {
		usual := expectedStallMinutes(p, prm, prof.WeightLb, e.PitForecastF, prof.WrappedAt != nil)
		x[8] = in(math.Log((e.StallElapsedMin+20)/(usual+20)) / 0.7)
	}
	if e.SpritzCount > 0 && e.SpritzEveryMin > 0 {
		x[9] = in(45 / e.SpritzEveryMin)
	}
	x[10] = in(math.Log(base/3600/3) / 0.8)
	return x
}

func dot(a, b []float64) float64 {
	s := 0.0
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

// factor is what to multiply the remaining time by; 1 when off.
func (c *Correction) factor(prof Profile, prm Params, e Estimate) float64 {
	if c == nil || !c.On || c.Version != CorrectionVersion {
		return 1
	}
	x := correctionFeatures(prof, prm, e)
	if len(x) == 0 || len(x) != len(c.Coef) {
		return 1
	}
	return math.Exp(clamp(dot(c.Coef, x), -correctionMaxLog, correctionMaxLog))
}

// correctionRow is one replayed moment of a past cook.
type correctionRow struct {
	x []float64
	y float64 // log(time actually left / time the plain estimate gave)
}

// replayCook runs the estimator at moments spread over a finished cook, as
// it would have run live, and notes how far off it was at each.
func replayCook(h CookHistory, prm Params) []correctionRow {
	prof := Profile{Meat: h.Meat, WeightLb: h.WeightLb, ThicknessIn: h.ThicknessIn, TargetF: h.TargetF, PitF: h.PitF,
		StartedAt: h.StartedAt, Carryover: h.Carryover}
	if prof.PitF <= 0 {
		p, _ := Lookup(h.Meat)
		prof.PitF = p.PitF
	}
	total := h.TargetReachedAt.Sub(h.StartedAt)
	if total <= 0 || len(h.Samples) == 0 {
		return nil
	}
	var rows []correctionRow
	n, sp := 0, 0
	for i := 1; i <= correctionRows; i++ {
		now := h.StartedAt.Add(total * time.Duration(i) / (correctionRows + 1))
		left := h.TargetReachedAt.Sub(now)
		if left < minScoredLeft {
			break
		}
		for n < len(h.Samples) && !h.Samples[n].T.After(now) {
			n++
		}
		for sp < len(h.Spritzes) && !h.Spritzes[sp].After(now) {
			sp++
		}
		// A full slice expression, so the estimator can't touch what follows.
		in := Input{Profile: prof, Samples: h.Samples[:n:n], Now: now, Params: prm, Spritzes: h.Spritzes[:sp:sp]}
		if n > 0 {
			in.PitSetpointF = h.Samples[n-1].SetF
		}
		if h.WrappedAt != nil && !h.WrappedAt.After(now) {
			in.Profile.WrappedAt = h.WrappedAt
		}
		e := Run(in)
		x := correctionFeatures(in.Profile, prm, e)
		if x == nil {
			continue
		}
		y := math.Log(left.Seconds() / (e.ModelRemainingS * prm.Calibration(e.Phase)))
		rows = append(rows, correctionRow{x, clamp(y, -correctionRowLog, correctionRowLog)})
	}
	return rows
}

// TrainCorrection trains the correction model on finished cooks of every
// cut, newest first, whose histories carry their readings.
func TrainCorrection(cooks []LearnInput) Correction {
	c := Correction{Version: CorrectionVersion, Need: correctionMinCooks}
	if len(cooks) > MaxCorrectionCooks {
		cooks = cooks[:MaxCorrectionCooks]
	}
	if len(cooks) < correctionMinCooks {
		c.NCooks = len(cooks)
		return c
	}
	// Each cook is replayed with what mise would have known without it: its
	// cut's parameters learned from the other cooks only.
	all := make([][]correctionRow, len(cooks))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i := range cooks {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			others := make([]LearnInput, 0, len(cooks)-1)
			others = append(append(others, cooks[:i]...), cooks[i+1:]...)
			all[i] = replayCook(cooks[i].History, ParamsFrom(cooks[i].History.Meat, others))
		}()
	}
	wg.Wait()
	var rows [][]correctionRow
	for _, r := range all {
		if len(r) > 0 {
			rows = append(rows, r)
		}
	}
	return fitCorrection(rows)
}

// fitCorrection fits the model to each cook's rows and decides whether it
// has earned being used.
func fitCorrection(cooks [][]correctionRow) Correction {
	c := Correction{Version: CorrectionVersion, Need: correctionMinCooks, NCooks: len(cooks)}
	if len(cooks) < correctionMinCooks {
		return c
	}
	// Leave one cook out at a time, and compare the misses on it.
	var before, after float64
	gains := make([]float64, 0, len(cooks))
	for i, held := range cooks {
		coef := ridge(cooks, i)
		if coef == nil {
			return c
		}
		var b, a float64
		for _, r := range held {
			f := clamp(dot(coef, r.x), -correctionMaxLog, correctionMaxLog)
			b += math.Abs(math.Exp(-r.y) - 1)
			a += math.Abs(math.Exp(f-r.y) - 1)
		}
		n := float64(len(held))
		before, after = before+b/n, after+a/n
		gains = append(gains, (b-a)/n)
	}
	n := float64(len(cooks))
	c.ErrBefore, c.ErrAfter = 100*before/n, 100*after/n
	mean := (before - after) / n
	v := 0.0
	for _, g := range gains {
		v += (g - mean) * (g - mean)
	}
	se := math.Sqrt(v / (n - 1) / n)
	c.On = before-after >= correctionMinGain*before && mean >= correctionMinDrop && mean > correctionMinT*se
	c.Coef = ridge(cooks, -1)
	return c
}

// ridge fits the coefficients on every cook but skip. Each cook counts the
// same however many rows it has: its rows are all the same story.
func ridge(cooks [][]correctionRow, skip int) []float64 {
	d := len(cooks[0][0].x)
	a := make([][]float64, d) // [X'WX + ridge | X'Wy]
	for i := range a {
		a[i] = make([]float64, d+1)
		a[i][i] = correctionRidge
	}
	for c, rows := range cooks {
		if c == skip {
			continue
		}
		w := 1 / float64(len(rows))
		for _, r := range rows {
			for i := range a {
				for j := range a {
					a[i][j] += w * r.x[i] * r.x[j]
				}
				a[i][d] += w * r.x[i] * r.y
			}
		}
	}
	return solve(a)
}

// solve is Gauss-Jordan elimination on an augmented matrix; nil if singular.
func solve(a [][]float64) []float64 {
	n := len(a)
	for i := range a {
		p := i
		for r := i + 1; r < n; r++ {
			if math.Abs(a[r][i]) > math.Abs(a[p][i]) {
				p = r
			}
		}
		a[i], a[p] = a[p], a[i]
		if math.Abs(a[i][i]) < 1e-12 {
			return nil
		}
		for r := range a {
			if r == i {
				continue
			}
			f := a[r][i] / a[i][i]
			for k := i; k <= n; k++ {
				a[r][k] -= f * a[i][k]
			}
		}
	}
	x := make([]float64, n)
	for i := range x {
		x[i] = a[i][n] / a[i][i]
	}
	return x
}
