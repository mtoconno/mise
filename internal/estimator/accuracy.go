package estimator

import (
	"math"
	"sort"
	"time"
)

// Two predictions are recorded every minute of a cook: mise's own and,
// separately, the Combustion probe's. They are never mixed. This file scores
// both against what actually happened, and learns mise's self-correction
// from its own errors only.

// minScoredLeft: snapshots this close to the end are not scored (a minute
// off out of three reads as 33%).
const minScoredLeft = 10 * time.Minute

// deviceTargetTolF: the Combustion prediction counts down to the set point
// in its app. It is comparable only when that is (about) where the cook
// actually ended.
const deviceTargetTolF = 2.5

// SourceScore is how far one predictor's time-left estimates were from the
// time that was actually left.
type SourceScore struct {
	N          int     `json:"n"`            // minutes scored
	MeanAbsPct float64 `json:"mean_abs_pct"` // mean |error|, % of the actual time left
	BiasPct    float64 `json:"bias_pct"`     // mean signed error: + = said longer than it took
}

// PhaseScore compares the two predictors over one phase of the cook ("" is
// the whole cook). Device is nil when the probe made no comparable
// prediction in that phase.
type PhaseScore struct {
	Phase  string       `json:"phase"`
	Mise   SourceScore  `json:"mise"`
	Device *SourceScore `json:"combustion,omitempty"`
}

// Accuracy is a finished cook's prediction scorecard.
type Accuracy struct {
	Overall PhaseScore   `json:"overall"`
	Phases  []PhaseScore `json:"phases"`
	// When the probe was set to count down to a different temperature
	// than the cook ended at, those minutes are left out of its score.
	DeviceOtherTargetF float64 `json:"combustion_other_target_f,omitempty"`
}

var scoredPhases = []string{PhaseHeating, PhaseStall, PhasePostStall}

type scoreAcc struct{ n, abs, sum float64 }

func (a *scoreAcc) add(pred, actual float64) {
	e := (pred - actual) / actual * 100
	a.n++
	a.abs += math.Abs(e)
	a.sum += e
}

func (a scoreAcc) score() SourceScore {
	if a.n == 0 {
		return SourceScore{}
	}
	return SourceScore{N: int(a.n), MeanAbsPct: a.abs / a.n, BiasPct: a.sum / a.n}
}

// ScoreCook scores a finished cook's recorded predictions against when it
// actually finished (end). It returns nil when
// nothing could be scored.
func ScoreCook(preds []PredictionRecord, end time.Time) *Accuracy {
	endF := endCore(preds, end)
	mise := map[string]*scoreAcc{"": {}}
	dev := map[string]*scoreAcc{"": {}}
	for _, ph := range scoredPhases {
		mise[ph], dev[ph] = &scoreAcc{}, &scoreAcc{}
	}
	var other float64
	for _, p := range preds {
		left := end.Sub(p.T)
		if left < minScoredLeft {
			continue
		}
		actual := left.Seconds()
		ph := p.Phase
		if _, ok := mise[ph]; !ok {
			ph = "" // waiting, or an unknown phase: whole-cook score only
		}
		if p.RemainingS > 0 {
			mise[""].add(p.RemainingS, actual)
			if ph != "" {
				mise[ph].add(p.RemainingS, actual)
			}
		}
		if p.DeviceRemainingS != nil && *p.DeviceRemainingS > 0 {
			if sp := p.DeviceSetPointF; sp != nil && endF > 0 && math.Abs(*sp-endF) > deviceTargetTolF {
				other = *sp
				continue
			}
			dev[""].add(*p.DeviceRemainingS, actual)
			if ph != "" {
				dev[ph].add(*p.DeviceRemainingS, actual)
			}
		}
	}
	if mise[""].n == 0 && dev[""].n == 0 {
		return nil
	}
	row := func(ph string) PhaseScore {
		r := PhaseScore{Phase: ph, Mise: mise[ph].score()}
		if dev[ph].n > 0 {
			d := dev[ph].score()
			r.Device = &d
		}
		return r
	}
	a := &Accuracy{Overall: row(""), DeviceOtherTargetF: other}
	for _, ph := range scoredPhases {
		if mise[ph].n > 0 || dev[ph].n > 0 {
			a.Phases = append(a.Phases, row(ph))
		}
	}
	return a
}

// endCore is the core temperature when the cook ended: the last recorded
// reading at or before the end (snapshots are a minute apart).
func endCore(preds []PredictionRecord, end time.Time) float64 {
	var f float64
	for _, p := range preds {
		if p.T.After(end) {
			break
		}
		if p.CoreF > 0 {
			f = p.CoreF
		}
	}
	return f
}

// Self-correction. Each past cook says how far off mise's model ran in each
// phase (the median log ratio of predicted to actual time left, using the
// uncorrected model so the correction never feeds on itself). Cooks count
// with a recency half-life of 20 and the result is shrunk toward no
// correction by calibN0 cooks' worth, so one odd cook (a pit raised half way
// through) moves it only a little.
const (
	calibN0      = 3.0
	calibMinN    = 10   // minutes of a phase a cook needs to count
	calibMaxLog  = 0.9  // one cook's say is capped at x2.5 either way
	calibLo      = 0.6  // the correction stays within
	calibHi      = 1.6  // these bounds
	calibMinStep = 0.02 // smaller corrections are not worth applying
)

func learnCalibration(cooks []LearnInput) map[string]float64 {
	sum := map[string]float64{}
	wsum := map[string]float64{}
	for i, c := range cooks {
		end := c.History.TargetReachedAt
		if end.IsZero() {
			continue
		}
		errs := map[string][]float64{}
		for _, p := range c.History.Predictions {
			left := end.Sub(p.T)
			if left < minScoredLeft || p.ModelRemainingS <= 0 {
				continue
			}
			// Early in the heating the shown estimate is the plan, not the
			// model (see settle): only score the model once it is in charge.
			if p.Phase == PhaseHeating && p.Progress < settleFrom {
				continue
			}
			errs[p.Phase] = append(errs[p.Phase], math.Log(p.ModelRemainingS/left.Seconds()))
		}
		w := math.Pow(0.5, float64(i)/20)
		for _, ph := range scoredPhases {
			e := errs[ph]
			if len(e) < calibMinN {
				continue
			}
			sort.Float64s(e)
			sum[ph] += w * clamp(e[len(e)/2], -calibMaxLog, calibMaxLog)
			wsum[ph] += w
		}
	}
	var out map[string]float64
	for _, ph := range scoredPhases {
		if wsum[ph] == 0 {
			continue
		}
		bias := sum[ph] / (calibN0 + wsum[ph])
		f := clamp(math.Exp(-bias), calibLo, calibHi)
		if math.Abs(f-1) < calibMinStep {
			continue
		}
		if out == nil {
			out = map[string]float64{}
		}
		out[ph] = f
	}
	return out
}
