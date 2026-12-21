package source

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/telemetry"
)

// Sim simulates a pit with a Combustion Engine and a probe in a piece of
// meat, optionally faster than real time. Each cook gets hidden "true"
// heating and stall parameters that differ from the presets, so the
// estimator has something real to discover.
type Sim struct {
	Speed  float64 // 1 = real time
	Probes int     // probes in the meat: 1 (default) or 2 (a second, colder spot)

	mu       sync.Mutex
	start    time.Time
	wallBase time.Time
	rng      *rand.Rand

	// pit / engine
	pitF, setF, fan, integ float64
	lidUntil               time.Time

	// meat
	cooking   bool
	meat      estimator.Preset
	weight    float64
	targetF   float64
	pullF     float64 // the pull temperature, used when carryover is on
	carryover bool
	coreF     float64
	tauTrue   float64
	stallLeft float64 // minutes of stall remaining (true)
	stallUsed float64
	// spritzing: hidden true cost per spritz and heating still owed
	spritzCost float64
	pauseLeft  float64
	surfCool   float64
	inStall    bool
	stallDone  bool
	wrapped    bool
	insertAt   time.Time
	// Off the heat and resting: the heat still banked in the outer layers
	// that will reach the core.
	pulled   bool
	pulledAt time.Time
	restBank float64
	// The probe's own prediction is filtered on the device: its error
	// drifts slowly (log-scale, about 5% typical) rather than jumping.
	devErr float64
}

const (
	simStep         = 5 * time.Second
	maxCatchUp      = 30 * time.Minute // of simulated time
	maxStepsPerTick = 2000
)

// Name implements Source.
func (s *Sim) Name() string { return "sim" }

// Now implements Clocked.
func (s *Sim) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nowLocked()
}

func (s *Sim) nowLocked() time.Time {
	if s.start.IsZero() {
		return time.Now()
	}
	el := time.Since(s.wallBase)
	return s.start.Add(time.Duration(float64(el) * s.Speed))
}

// initLocked sets up the clock and initial pit state once.
func (s *Sim) initLocked() {
	if !s.start.IsZero() {
		return
	}
	if s.Speed <= 0 {
		s.Speed = 1
	}
	s.start = time.Now()
	s.wallBase = s.start
	s.rng = rand.New(rand.NewPCG(uint64(s.start.UnixNano()), 42))
	s.pitF, s.setF, s.coreF = 70, 250, 70
}

// CookStarted implements CookAware: a fresh piece of meat goes on (or, on
// resume, the simulation picks up where the stored cook left off).
func (s *Sim) CookStarted(c CookInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.initLocked()
	p, _ := estimator.Lookup(c.Meat)
	s.cooking = true
	s.meat = p
	s.weight = c.WeightLb
	s.targetF = c.TargetF
	if c.PitF > 0 {
		s.setF = c.PitF
	}
	s.carryover = c.Carryover
	s.pullF, _ = estimator.PullTemp(estimator.DefaultParams(p).Carry(p), c.TargetF, s.setF)
	s.pulled, s.restBank = false, 0
	// This particular cut heats 0.8x-1.25x as fast as the preset assumes and
	// stalls 0.6x-1.6x as long.
	k := p.KMinutes * math.Exp(s.rng.NormFloat64()*0.12)
	s.tauTrue = k * math.Pow(math.Max(c.WeightLb, 0.5), p.Alpha) * p.ThicknessFactor(c.WeightLb, c.ThicknessIn)
	mid := (p.StallStartF + p.StallEndF) / 2
	pf := math.Max(0.4, math.Min(3, (250-mid)/math.Max(s.setF-mid, 1)))
	s.stallLeft = p.StallMinutes * math.Exp(s.rng.NormFloat64()*0.25) * math.Sqrt(c.WeightLb/math.Max(p.RefWeightLb, 0.5)) * pf
	s.inStall, s.stallDone, s.wrapped = false, false, false
	s.stallUsed = 0
	s.spritzCost = 6 * math.Exp(s.rng.NormFloat64()*0.3)
	s.pauseLeft, s.surfCool = 0, 0
	s.insertAt = s.nowLocked()
	s.coreF = 70 // probe reads room temperature until it settles
	if !c.ResumeAt.IsZero() {
		// The simulated clock may have run ahead of real time before the
		// restart; continue from the last stored reading.
		if c.ResumeAt.After(s.nowLocked()) {
			s.start, s.wallBase = c.ResumeAt, time.Now()
		}
		s.insertAt = time.Time{}
		if c.LastCoreF > 0 {
			s.coreF = c.LastCoreF
			s.pitF = s.setF
		}
		if p.Stall && s.coreF >= s.onset()+6 {
			s.stallDone = true
		}
	}
}

// CookEnded implements CookAware.
func (s *Sim) CookEnded() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cooking = false
}

// Spritzed implements Spritzer: the lid opens for a minute or two (the only
// time it does), the surface cools and the meat loses a few minutes of
// heating.
func (s *Sim) Spritzed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.cooking {
		return
	}
	now := s.nowLocked()
	s.lidUntil = now.Add(time.Duration(60+s.rng.IntN(61)) * time.Second)
	s.surfCool = 8
	if s.inStall {
		s.stallLeft += s.spritzCost
	} else {
		s.pauseLeft += s.spritzCost
	}
}

// Wrapped implements CookAware.
func (s *Sim) Wrapped() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.wrapped {
		s.wrapped = true
		s.stallLeft *= 0.35
		s.tauTrue *= 0.92
	}
}

// Run implements Source.
func (s *Sim) Run(ctx context.Context, out chan<- telemetry.Reading) error {
	s.mu.Lock()
	s.initLocked()
	s.mu.Unlock()

	wallTick := time.Duration(float64(simStep) / s.Speed)
	if wallTick < 20*time.Millisecond {
		wallTick = 20 * time.Millisecond
	}
	ticker := time.NewTicker(wallTick)
	defer ticker.Stop()
	simNow := s.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		target := s.Now()
		// After a long pause (laptop asleep, a resumed cook far behind) skip
		// ahead instead of replaying hours of steps, and cap the work per
		// tick so a fast simulation can't starve everything else.
		if target.Sub(simNow) > maxCatchUp {
			simNow = target.Add(-maxCatchUp)
		}
		for n := 0; simNow.Before(target) && n < maxStepsPerTick; n++ {
			simNow = simNow.Add(simStep)
			readings := s.step(simNow)
			for _, r := range readings {
				select {
				case out <- r:
				case <-ctx.Done():
					return nil
				}
			}
		}
	}
}

func (s *Sim) step(now time.Time) []telemetry.Reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	dtMin := simStep.Minutes()

	// --- pit: first-order fire, PI-controlled fan; the lid opens only to
	// spritz.
	lid := now.Before(s.lidUntil)
	errF := s.setF - s.pitF
	if lid {
		s.fan = 0
		s.pitF += (70 - s.pitF) * 0.12 * dtMin
	} else {
		if math.Abs(errF) < 25 { // integrate only near the set point (anti-windup)
			s.integ = math.Max(-300, math.Min(600, s.integ+errF*dtMin))
		}
		s.fan = math.Max(0, math.Min(100, 2.2*errF+0.08*s.integ+18))
		heat := 25.7 * s.fan / 100 // ~35% fan holds 250F
		loss := (s.pitF - 70) * 0.05
		s.pitF += (heat - loss) * dtMin * 0.35
	}
	pitNoisy := s.pitF + s.rng.NormFloat64()*0.6

	// --- meat.
	var surface float64
	if s.cooking {
		settled := now.Sub(s.insertAt) > 3*time.Minute
		if settled && !s.pulled && s.meat.CarryoverC > 0 && s.coreF >= s.endF() {
			// Taken off at the pull temperature. This cut coasts within
			// ~15% of what the preset expects.
			s.pulled, s.pulledAt = true, now
			s.restBank = s.meat.CarryoverC * (s.pitF - s.coreF) * math.Exp(s.rng.NormFloat64()*0.15)
		}
		switch {
		case s.pulled:
			// Resting: the banked heat reaches the core over a few minutes
			// while the whole piece slowly cools.
			gain := s.restBank * (1 - math.Exp(-dtMin/6))
			s.restBank -= gain
			s.coreF += gain - (s.coreF-70)/1500*dtMin
		case !settled:
			s.coreF += (38 - s.coreF) * 0.6
		case s.pauseLeft > 0 && !s.inStall:
			s.pauseLeft -= dtMin // surface evaporating the spritz
		case s.meat.Stall && !s.stallDone && s.coreF >= s.onset() && s.coreF < s.targetF:
			// Plateau: a few degrees of creep, then heating resumes.
			s.inStall = true
			s.coreF += 6 / math.Max(s.stallLeft+s.stallUsed, 1) * dtMin
			s.stallLeft -= dtMin
			s.stallUsed += dtMin
			if s.stallLeft <= 0 {
				s.inStall, s.stallDone = false, true
			}
		default:
			s.coreF += (s.pitF - s.coreF) / (s.tauTrue * s.slow(s.coreF)) * dtMin
		}
		surface = s.coreF + (s.pitF-s.coreF)*0.35 - s.surfCool
		s.surfCool *= math.Exp(-dtMin / 10)
	} else {
		s.coreF += (70 - s.coreF) * 0.05
		surface = s.coreF
	}
	core := s.coreF + s.rng.NormFloat64()*0.1
	ambientProbe := s.pitF - 8 + s.rng.NormFloat64()*1.5
	if s.pulled {
		// The handle end of the probe is in room air now.
		m := now.Sub(s.pulledAt).Minutes()
		ambientProbe = 75 + (s.pitF-8-75)*math.Exp(-m/1.5) + s.rng.NormFloat64()*1.5
		surface = s.coreF + (ambientProbe-s.coreF)*0.2
	}

	probe := &telemetry.Probe{
		Serial: "SIM00001", ProbeID: 1, Mode: "normal",
		CoreF: core, SurfaceF: surface, AmbientF: ambientProbe,
		CoreSensor: 1, SurfaceSensor: 5, AmbientSensor: 8,
	}
	for i := range probe.TempsF {
		probe.TempsF[i] = core + (ambientProbe-core)*float64(i)/7
	}
	if s.cooking && !s.pulled && now.Sub(s.insertAt) > 10*time.Minute && s.coreF < s.endF() {
		// The probe's own prediction does not know about the stall.
		const devTau, devSD = 20 * 60.0, 0.05 // seconds; log-scale spread
		a := math.Exp(-simStep.Seconds() / devTau)
		s.devErr = a*s.devErr + devSD*math.Sqrt(1-a*a)*s.rng.NormFloat64()
		secs := s.trueRemainingMinutes(false) * 60 * math.Exp(s.devErr)
		probe.Prediction = &telemetry.Prediction{
			State: "predicting", Seconds: int(secs), SetPointF: s.endF(), EstCoreF: core,
		}
	}

	fanState := "on"
	if lid {
		fanState = "lid_open"
	} else if s.fan < 1 {
		fanState = "off"
	}
	engine := &telemetry.Engine{
		Serial: "SIMENGINE1", HasStatus: true,
		SetPointF: s.setF, ControlTempF: pitNoisy, ControlValid: true,
		LidOpen: lid, FanState: fanState, FanPct: math.Round(s.fan),
		DutyPct: math.Round(s.fan), CommandedPct: math.Round(s.fan),
		ControllerState: "observe", BatteryV: 4.1,
	}
	out := []telemetry.Reading{
		{Time: now, Probe: probe},
		{Time: now, Engine: engine},
	}
	if s.Probes >= 2 {
		// A second probe in a thicker spot: it trails the first by up to ~8F
		// mid-cook and converges as the meat equalises near the end.
		lag := 0.0
		if s.cooking && s.targetF > 70 {
			f := math.Max(0, math.Min(1, (s.coreF-70)/(s.targetF-70)))
			lag = 8 * math.Sin(math.Pi*f)
		}
		c2 := core - lag + s.rng.NormFloat64()*0.05
		p2 := &telemetry.Probe{
			Serial: "SIM00002", ProbeID: 2, Mode: "normal",
			CoreF: c2, SurfaceF: surface - lag/2, AmbientF: ambientProbe - 2,
			CoreSensor: 2, SurfaceSensor: 5, AmbientSensor: 8,
		}
		for i := range p2.TempsF {
			p2.TempsF[i] = c2 + (p2.AmbientF-c2)*float64(i)/7
		}
		out = append(out, telemetry.Reading{Time: now, Probe: p2})
	}
	return out
}

func (s *Sim) onset() float64 { return (s.meat.StallStartF + s.meat.StallEndF) / 2 }

// slow is the evaporative slow-down of heating at core temperature t,
// relative to 140F (the estimator's tau(T) model).
func (s *Sim) slow(t float64) float64 {
	g := estimator.DefaultParams(s.meat).Gamma
	return math.Max((1+g*(t-100))/(1+40*g), 0.2)
}

// endF is where the meat comes off: the pull temperature with carryover on,
// else the target.
func (s *Sim) endF() float64 {
	if s.carryover && s.pullF > 0 {
		return s.pullF
	}
	return s.targetF
}

// CarryoverSet implements source.CarryoverAware.
func (s *Sim) CarryoverSet(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.carryover = on
}

// trueRemainingMinutes integrates the hidden physics forward at the set point.
func (s *Sim) trueRemainingMinutes(withStall bool) float64 {
	T := s.coreF
	tp := math.Max(s.setF, s.endF()+10)
	stallLeft := s.stallLeft
	inStall, done := s.inStall, s.stallDone
	if !withStall {
		inStall, done = false, true
	}
	var m float64
	for T < s.endF() && m < 48*60 {
		if s.meat.Stall && !done && T >= s.onset() {
			inStall = true
		}
		if inStall {
			stallLeft--
			if stallLeft <= 0 {
				inStall, done = false, true
			}
		} else {
			T += (tp - T) / (s.tauTrue * s.slow(T))
		}
		m++
	}
	return m
}
