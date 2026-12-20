package estimator

import (
	"math"
	"sort"
	"time"
)

// PredictionRecord is a prediction snapshot taken during a past cook.
type PredictionRecord struct {
	T                time.Time
	ModelRemainingS  float64
	DeviceRemainingS *float64
}

// CookHistory is a completed cook, as used for learning.
type CookHistory struct {
	Meat            string
	WeightLb        float64
	TargetF         float64
	StartedAt       time.Time
	TargetReachedAt time.Time
	WrappedAt       *time.Time
	Samples         []Sample
	Predictions     []PredictionRecord
	Spritzes        []time.Time
}

// AnalysisVersion changes whenever Analyze measures something new or
// differently; analyses saved by an older version are redone.
//
//	2: the post-stall heating factor; wrap and post-stall divided out of k.
//	3: carryover measured from the rest; heating fitted up to the target only.
//	4: carryover for every cut, low-and-slow ones included.
const AnalysisVersion = 4

// CookAnalysis is what was learned from one completed cook.
type CookAnalysis struct {
	Version         int     `json:"version,omitempty"`
	KMinutes        float64 `json:"k_minutes"` // fitted heating coefficient (tau at 140F per weight^alpha)
	Gamma           float64 `json:"gamma"`     // fitted slow-down of heating per F
	FitPoints       int     `json:"fit_points"`
	StallMinutes    float64 `json:"stall_minutes"`     // observed stall length (0 if none)
	StallRefMinutes float64 `json:"stall_ref_minutes"` // normalised to the preset reference
	HadStall        bool    `json:"had_stall"`
	AvgPitF         float64 `json:"avg_pit_f"`
	StartCoreF      float64 `json:"start_core_f"`
	ActualMinutes   float64 `json:"actual_minutes"`
	// Spritzing in this cook.
	SpritzCount    int       `json:"spritz_count"`
	SpritzCosts    []float64 `json:"spritz_costs,omitempty"` // measured minutes lost per spritz
	SpritzEveryMin float64   `json:"spritz_every_min"`
	// PostStallFactor is how this cook's heating time constant after the
	// stall compared with before it; 0 when it couldn't be measured.
	PostStallFactor float64 `json:"post_stall_factor,omitempty"`
	// Carryover, when the probe stayed in through the rest: the rise seen
	// and the coefficient it implies (see carryover.go); 0 when not seen.
	CarryoverC     float64 `json:"carryover_c,omitempty"`
	CarryoverRiseF float64 `json:"carryover_rise_f,omitempty"`
}

// postStallGrid is the set of post-stall factors Analyze tries.
var postStallGrid = func() []float64 {
	var out []float64
	for x := math.Log(0.4); x <= math.Log(2.5)+1e-9; x += math.Log(2.5/0.4) / 16 {
		out = append(out, math.Exp(x))
	}
	return out
}()

// Analyze refits the physics model to a completed cook.
func Analyze(c CookHistory) (CookAnalysis, bool) {
	p, _ := Lookup(c.Meat)
	a := CookAnalysis{Version: AnalysisVersion}
	a.ActualMinutes = c.TargetReachedAt.Sub(c.StartedAt).Minutes()
	if p.CarryoverC > 0 {
		if r, ok := detectRest(c.Samples, c.TargetF-maxCarryoverF-3); ok {
			if a.CarryoverC = measuredCarryover(r); a.CarryoverC > 0 {
				a.CarryoverRiseF = r.rise()
			}
		}
	}
	// Heating is what happened up to the target; after it the meat sat in
	// the pit or rested, which is not heating toward anything.
	heat := c.Samples
	if !c.TargetReachedAt.IsZero() {
		k := sort.Search(len(heat), func(i int) bool { return heat[i].T.After(c.TargetReachedAt) })
		heat = heat[:k]
	}
	bins := trimWarmup(toBins(heat, 0))
	if len(bins) < 30 || a.ActualMinutes <= 0 {
		return a, false
	}
	a.StartCoreF = bins[0].core
	var sp float64
	var np int
	for _, b := range bins {
		if b.hasP {
			sp += b.pit
			np++
		}
	}
	if np == 0 {
		return a, false
	}
	a.AvgPitF = sp / float64(np)

	// Unregularised whole-cook fit (a very weak prior just for stability),
	// choosing the heating slow-down gamma that best explains the curve.
	tau0 := tauFor(p, p.KMinutes, c.WeightLb)
	// Locate the stall once, so every gamma below is scored on exactly the
	// same readings (comparable residuals).
	_, s, e := fitAndDetect(bins, p, c.TargetF, DefaultParams(p).Gamma, 1/tau0, 10/tau0, c.Spritzes, time.Time{}, 0, tauMods{wrappedAt: c.WrappedAt})
	ex := exclusion{before: bins[0].t.Add(time.Duration(math.Max(30, 0.12*tau0) * float64(time.Minute)))}
	switch {
	case s != nil:
		ex.from = s.Add(-10 * time.Minute)
		if e != nil {
			ex.to = *e
		}
	case p.Stall:
		ex.loF, ex.hiF = p.StallStartF-5, p.StallEndF+5
	}
	// k describes baseline heating: unwrapped and before the stall. The
	// wrap speed-up and the post-stall factor are divided out of the fit.
	fb := bridgeDips(bins, c.Spritzes)
	// The post-stall factor needs a complete stall with a good stretch of
	// heating after it; otherwise it stays at 1 and isn't learned from.
	posts := []float64{1}
	if s != nil && e != nil {
		after := 0
		for _, b := range fb {
			if b.t.After(e.Add(10*time.Minute)) && b.core < c.TargetF {
				after++
			}
		}
		if after >= 30 {
			posts = postStallGrid
		}
	}
	var fit fitResult
	var g, post float64
	best := math.Inf(1)
	for _, r := range posts {
		mods := tauMods{postStall: r, wrappedAt: c.WrappedAt}
		mult := func(x, y bin) float64 { return mods.at(x, e != nil && !x.t.Before(*e)) }
		for gg := 0.0; gg <= maxGamma+1e-9; gg += 0.0005 {
			f := fitTheta(fb, c.TargetF, gg, 1/tau0, 10/tau0, ex, time.Time{}, 0, mult)
			if f.n < 20 || f.sw == 0 {
				continue
			}
			if score := f.sse / f.sw; score < best {
				best, fit, g, post = score, f, gg, r
			}
		}
	}
	if fit.n < 20 {
		return a, false
	}
	a.Gamma = g
	if len(posts) > 1 {
		a.PostStallFactor = post
	}
	tau := 1 / fit.theta
	a.KMinutes = tau / math.Pow(math.Max(c.WeightLb, 0.5), p.Alpha)
	a.FitPoints = fit.n

	// What did each spritz cost?
	a.SpritzCount = len(c.Spritzes)
	a.SpritzEveryMin = spritzInterval(c.Spritzes)
	lag := math.Max(30, 0.12*tau)
	lagEnd := bins[0].t.Add(time.Duration(lag * float64(time.Minute)))
	a.SpritzCosts = measureSpritzCosts(bins, c.Spritzes, tau, a.Gamma, c.TargetF, lagEnd, s, e)

	if s != nil && e != nil {
		a.HadStall = true
		a.StallMinutes = e.Sub(*s).Minutes()
		// Time spritzes added stays in: it is part of how your stalls go.
		used := a.StallMinutes
		if c.WrappedAt != nil && c.WrappedAt.Before(*e) {
			before := math.Max(c.WrappedAt.Sub(*s).Minutes(), 0)
			used = before + (used-before)/wrapStallFactor
		}
		// Normalise to the reference weight / 250F pit / unwrapped.
		unit := Params{StallMinutes: 1}
		norm := expectedStallMinutes(p, unit, c.WeightLb, a.AvgPitF, false)
		if norm > 0 {
			a.StallRefMinutes = used / norm
		}
	}
	return a, true
}

// LearnInput pairs a completed cook with its analysis.
type LearnInput struct {
	Analysis CookAnalysis
	History  CookHistory
}

// Learn derives parameters for one meat type from its completed cooks,
// ordered newest first. Estimates are shrunk toward the preset defaults
// (two pseudo-cooks' worth), and recent cooks count more (half-life of 20
// cooks) so the model tracks changes in your pit, fuel or technique.
//
// prior is where the cut starts before its own cooks count: normally the
// preset defaults adjusted by what was learned for its meat type (PriorFor).
func Learn(meat string, cooks []LearnInput, prior Params) Params {
	p, _ := Lookup(meat)
	def := prior
	out := def
	const n0 = 2.0

	var wSum, kSum float64
	var ks []float64
	var ws []float64
	var sw, sSum float64
	var ss, sws []float64
	var gw, gSum float64
	var pw, pSum float64
	var cw, cSum float64
	for i, c := range cooks {
		w := math.Pow(0.5, float64(i)/20)
		if r := c.Analysis.CarryoverC; p.CarryoverC > 0 && r > 0 {
			cSum += w * math.Log(r)
			cw += w
		}
		if r := c.Analysis.PostStallFactor; p.Stall && r > 0 {
			pSum += w * math.Log(r)
			pw += w
		}
		// A cook with little usable heating data (a short or patchy log)
		// says less about k and gamma than a long clean one.
		if n := float64(c.Analysis.FitPoints); n > 0 {
			w *= n / (n + 30)
		}
		if c.Analysis.KMinutes > 0 {
			gSum += w * c.Analysis.Gamma
			gw += w
			lk := math.Log(c.Analysis.KMinutes)
			kSum += w * lk
			wSum += w
			ks = append(ks, lk)
			ws = append(ws, w)
		}
		if p.Stall && c.Analysis.HadStall && c.Analysis.StallRefMinutes > 0 {
			ls := math.Log(c.Analysis.StallRefMinutes)
			sSum += w * ls
			sw += w
			ss = append(ss, ls)
			sws = append(sws, w)
		}
	}
	if wSum > 0 {
		lk0 := math.Log(def.KMinutes)
		lk := (n0*lk0 + kSum) / (n0 + wSum)
		out.KMinutes = math.Exp(lk)
		v := n0 * def.KLogSD * def.KLogSD
		for i := range ks {
			d := ks[i] - lk
			v += ws[i] * d * d
		}
		out.KLogSD = clamp(math.Sqrt(v/(n0+wSum)), 0.05, 0.5)
	}
	if gw > 0 {
		out.Gamma = clamp((n0*def.Gamma+gSum)/(n0+gw), 0, maxGamma)
	}
	if pw > 0 {
		out.PostStallFactor = clamp(math.Exp((n0*math.Log(def.PostStall())+pSum)/(n0+pw)), 0.4, 2.5)
	}
	if cw > 0 {
		out.CarryoverC = clamp(math.Exp((n0*math.Log(def.Carry(p))+cSum)/(n0+cw)), minCarryoverC, maxCarryoverC)
	}
	if sw > 0 {
		ls0 := math.Log(def.StallMinutes)
		ls := (n0*ls0 + sSum) / (n0 + sw)
		out.StallMinutes = math.Exp(ls)
		v := n0 * def.StallLogSD * def.StallLogSD
		for i := range ss {
			d := ss[i] - ls
			v += sws[i] * d * d
		}
		out.StallLogSD = clamp(math.Sqrt(v/(n0+sw)), 0.1, 0.8)
	}

	// How much to trust the probe's own prediction: inverse-MSE weighting of
	// log errors against the actual remaining time.
	// Each cook yields one observed weight (snapshots within a cook are
	// highly correlated); the result is shrunk toward the default with three
	// pseudo-cooks and recency-weighted like the other parameters.
	var wNum, wDen float64
	for i, c := range cooks {
		end := c.History.TargetReachedAt
		var mseM, mseD float64
		var n int
		for _, pr := range c.History.Predictions {
			if pr.DeviceRemainingS == nil || pr.ModelRemainingS <= 0 || *pr.DeviceRemainingS <= 0 {
				continue
			}
			actual := end.Sub(pr.T).Seconds()
			if actual < 600 {
				continue
			}
			em := math.Log(pr.ModelRemainingS / actual)
			ed := math.Log(*pr.DeviceRemainingS / actual)
			mseM += em * em
			mseD += ed * ed
			n++
		}
		if n < 10 || mseM+mseD == 0 {
			continue
		}
		rw := math.Pow(0.5, float64(i)/20)
		wNum += rw * mseM / (mseM + mseD)
		wDen += rw
	}
	if wDen > 0 {
		out.DeviceWeight = clamp((3*def.DeviceWeight+wNum)/(3+wDen), 0.05, 0.9)
	}
	// Spritzing habit and cost.
	var costSum, costN float64
	var spritzed int
	var intervals []float64
	for _, c := range cooks {
		if c.Analysis.SpritzCount > 0 {
			spritzed++
		}
		if c.Analysis.SpritzEveryMin > 0 {
			intervals = append(intervals, c.Analysis.SpritzEveryMin)
		}
		for _, x := range c.Analysis.SpritzCosts {
			costSum += x
			costN++
		}
	}
	// Each measured spritz is noisy: shrink toward the default with 3
	// pseudo-measurements.
	out.SpritzMinutes = clamp((3*def.SpritzMinutes+costSum)/(3+costN), 0, 20)
	if len(cooks) > 0 {
		out.SpritzShare = float64(spritzed) / float64(len(cooks))
	}
	if len(intervals) > 0 {
		sort.Float64s(intervals)
		out.SpritzEvery = intervals[len(intervals)/2]
	}

	out.NCooks = len(cooks)
	return out
}

// AnimalFactors is what your cooks of one meat type (all cuts) say about how
// your pit and technique differ from the presets: log-ratios of the heating
// coefficient and stall length to each cut's default, the shift in heating
// slow-down, and your spritzing habit. The zero value means "no evidence".
type AnimalFactors struct {
	KLog       float64 `json:"k_log"`
	StallLog   float64 `json:"stall_log"`
	GammaDelta float64 `json:"gamma_delta"`
	PostLog    float64 `json:"post_log"` // log of the post-stall factor
	// CarryLog: log of how your rests compare with the default carryover
	// (resting habits: tented or not, board or pan).
	CarryLog      float64 `json:"carry_log,omitempty"`
	SpritzMinutes float64 `json:"spritz_minutes"`
	SpritzEvery   float64 `json:"spritz_every"`
	SpritzShare   float64 `json:"spritz_share"`
	NCooks        int     `json:"n_cooks"`
}

// LearnAnimal pools cooks of every cut of one meat type, newest first. Each
// factor is shrunk toward "no difference" with three pseudo-cooks, so a
// single cook nudges the other cuts rather than overriding them.
func LearnAnimal(cooks []LearnInput) AnimalFactors {
	const n0 = 3.0
	var af AnimalFactors
	var kw, ks, sw, ss, gw, gs, pw, ps, cw, cs float64
	var all []LearnInput
	for i, c := range cooks {
		p, _ := Lookup(c.History.Meat)
		def := DefaultParams(p)
		w := math.Pow(0.5, float64(i)/20)
		a := c.Analysis
		if a.KMinutes > 0 {
			ks += w * math.Log(a.KMinutes/def.KMinutes)
			gs += w * (a.Gamma - def.Gamma)
			kw += w
			gw += w
		}
		if p.Stall && a.HadStall && a.StallRefMinutes > 0 {
			ss += w * math.Log(a.StallRefMinutes/def.StallMinutes)
			sw += w
		}
		if p.Stall && a.PostStallFactor > 0 {
			ps += w * math.Log(a.PostStallFactor)
			pw += w
		}
		if p.CarryoverC > 0 && a.CarryoverC > 0 {
			cs += w * math.Log(a.CarryoverC/p.CarryoverC)
			cw += w
		}
		all = append(all, c)
	}
	af.KLog = ks / (n0 + kw)
	af.StallLog = ss / (n0 + sw)
	af.GammaDelta = gs / (n0 + gw)
	af.PostLog = ps / (n0 + pw)
	af.CarryLog = cs / (n0 + cw)
	if len(all) > 0 {
		// Spritzing is a habit of yours more than a property of the cut.
		hab := Learn("other", all, DefaultParams(presetByID["other"]))
		af.SpritzMinutes, af.SpritzEvery, af.SpritzShare = hab.SpritzMinutes, hab.SpritzEvery, hab.SpritzShare
	}
	af.NCooks = len(cooks)
	return af
}

// PriorFor is the starting point for a cut: its defaults adjusted by what
// your cooks of the same meat type have shown.
func PriorFor(p Preset, af AnimalFactors) Params {
	prm := DefaultParams(p)
	if af.NCooks == 0 {
		return prm
	}
	prm.KMinutes *= math.Exp(af.KLog)
	if p.Stall {
		prm.StallMinutes *= math.Exp(af.StallLog)
		prm.PostStallFactor = clamp(math.Exp(af.PostLog), 0.4, 2.5)
	}
	if p.CarryoverC > 0 {
		prm.CarryoverC = clamp(p.CarryoverC*math.Exp(af.CarryLog), minCarryoverC, maxCarryoverC)
	}
	prm.Gamma = clamp(prm.Gamma+af.GammaDelta, 0, maxGamma)
	if af.SpritzMinutes > 0 {
		prm.SpritzMinutes = af.SpritzMinutes
	}
	prm.SpritzEvery, prm.SpritzShare = af.SpritzEvery, af.SpritzShare
	return prm
}
