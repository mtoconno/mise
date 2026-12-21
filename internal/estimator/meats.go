// Package estimator predicts how long a barbecue cook has left.
//
// The model has three layers:
//
//  1. A physics prior. Meat heats like a lumped body in an oven (Newton's law
//     of heating): dT/dt = (Tpit - T) / tau. The time constant tau grows with
//     the thickness of the cut squared; for a roughly compact roast thickness
//     scales with weight^(1/3), so tau = k * weight^alpha with alpha ~ 2/3
//     (flat cuts like ribs and fillets use a smaller alpha). A measured
//     thickness, when given, adjusts that (ThicknessFactor). Collagen-heavy
//     cuts also "stall" around 150-170F as surface evaporation balances the
//     heat input; the stall length is modelled from the weight, the pit
//     temperature, and whether the meat is wrapped.
//
//  2. A live fit. During the cook the observed heating rate is regressed
//     against the pit-to-meat temperature gap to get a posterior estimate of
//     tau (regularised toward the prior), and the stall is detected from the
//     data. A Monte Carlo pass over the remaining uncertainty yields a median
//     and a 10-90% range. The Combustion probe's own prediction is never
//     used: it is recorded beside mise's for comparison (see accuracy.go).
//
//  3. Learning. Every completed cook is refitted after the fact; the per-meat
//     coefficient k, the stall length and mise's own systematic error in each
//     phase (its self-correction) are re-estimated from the cook history
//     (see learn.go).
package estimator

import (
	"math"
	"sort"
	"time"
)

// Preset describes a type of meat and its default model parameters.
type Preset struct {
	ID     string `json:"id"`
	Animal string `json:"animal"` // beef, pork, poultry, lamb, fish, other
	Name   string `json:"name"`   // the cut
	// TargetF is the default target: for cuts with carryover, where the core
	// should end up after resting (the pull temperature is lower).
	TargetF       float64 `json:"target_f"`
	PitF          float64 `json:"pit_f"` // suggested pit temperature
	DefaultWeight float64 `json:"default_weight_lb"`
	// ThicknessIn is how thick the cut usually is, bone not counted, for cuts
	// where a measured thickness improves the estimate (see ThicknessFactor):
	// steaks and fish, whose weight says little about it. 0 for the rest: the
	// weight of a roast already gives its size away, and simulated cooks came
	// out no better with a measurement.
	ThicknessIn float64 `json:"thickness_in,omitempty"`
	// KMinutes is the default heating time-constant coefficient:
	// tau(minutes) = KMinutes * (weight_lb ^ Alpha).
	KMinutes float64 `json:"k_minutes"`
	Alpha    float64 `json:"alpha"`
	// Stall model. StallMinutes is the stall length for RefWeightLb at a
	// 250F pit, unwrapped.
	Stall        bool    `json:"stall"`
	StallStartF  float64 `json:"stall_start_f,omitempty"`
	StallEndF    float64 `json:"stall_end_f,omitempty"`
	StallMinutes float64 `json:"stall_minutes,omitempty"`
	RefWeightLb  float64 `json:"ref_weight_lb"`
	// CarryoverC is the share of the pit-core gap at the pull that the core
	// gains while resting (see carryover.go). Smaller for thin cuts (ribs,
	// wings), which lose heat to the air faster than it reaches the centre.
	// 0 would mean no pull temperature.
	CarryoverC float64 `json:"carryover_c,omitempty"`
	// calibHours: for cuts whose k is solved at init from a typical total
	// cook time (default weight and pit, from 38F) instead of set directly.
	calibHours float64
}

// Animals lists the meat types in display order.
var Animals = []string{"beef", "pork", "poultry", "lamb", "fish", "other"}

// Defaults are typical times for each cut at its default weight and pit
// (k for added cuts was solved from those times); learning replaces them
// with your own numbers. Alpha is how strongly time grows with weight:
// ~2/3 for compact roasts, lower for flat cuts, 0 for cuts cooked as
// separate pieces (a bigger batch is not slower).
var presets = []Preset{
	// Beef
	{ID: "brisket", Animal: "beef", Name: "Whole packer brisket", TargetF: 203, PitF: 250, DefaultWeight: 12, KMinutes: 77, Alpha: 2.0 / 3, Stall: true, StallStartF: 150, StallEndF: 175, StallMinutes: 210, RefWeightLb: 12, CarryoverC: 0.04},
	{ID: "brisket_flat", Animal: "beef", Name: "Brisket flat", TargetF: 200, PitF: 250, DefaultWeight: 6, KMinutes: 0, Alpha: 0.4, Stall: true, StallStartF: 150, StallEndF: 175, StallMinutes: 120, RefWeightLb: 6, calibHours: 8, CarryoverC: 0.035},
	{ID: "beef_plate_ribs", Animal: "beef", Name: "Plate ribs (3-bone)", TargetF: 205, PitF: 275, DefaultWeight: 5, KMinutes: 150, Alpha: 0.4, Stall: true, StallStartF: 160, StallEndF: 182, StallMinutes: 90, RefWeightLb: 5, CarryoverC: 0.03},
	{ID: "beef_back_ribs", Animal: "beef", Name: "Back ribs", TargetF: 203, PitF: 250, DefaultWeight: 4, KMinutes: 0, Alpha: 0.25, Stall: true, StallStartF: 160, StallEndF: 180, StallMinutes: 45, RefWeightLb: 4, calibHours: 5.5, CarryoverC: 0.025},
	{ID: "beef_chuck_short_ribs", Animal: "beef", Name: "Chuck short ribs", TargetF: 203, PitF: 275, DefaultWeight: 3.5, KMinutes: 0, Alpha: 0.4, Stall: true, StallStartF: 160, StallEndF: 180, StallMinutes: 60, RefWeightLb: 3.5, calibHours: 6.5, CarryoverC: 0.03},
	{ID: "chuck_roast", Animal: "beef", Name: "Chuck roast", TargetF: 205, PitF: 250, DefaultWeight: 3, KMinutes: 109, Alpha: 2.0 / 3, Stall: true, StallStartF: 155, StallEndF: 178, StallMinutes: 90, RefWeightLb: 3, CarryoverC: 0.04},
	{ID: "tri_tip", Animal: "beef", Name: "Tri-tip", TargetF: 135, PitF: 225, DefaultWeight: 2.5, KMinutes: 91, Alpha: 2.0 / 3, RefWeightLb: 2.5, CarryoverC: 0.035},
	{ID: "steak", Animal: "beef", Name: "Steak (thick-cut)", TargetF: 130, PitF: 250, DefaultWeight: 1.5, ThicknessIn: 1.75, KMinutes: 0, Alpha: 0, RefWeightLb: 1.5, calibHours: 0.9, CarryoverC: 0.025},
	{ID: "ribeye", Animal: "beef", Name: "Ribeye (boneless)", TargetF: 130, PitF: 250, DefaultWeight: 1.25, ThicknessIn: 1.5, KMinutes: 0, Alpha: 0, RefWeightLb: 1.25, calibHours: 0.75, CarryoverC: 0.025},
	{ID: "ribeye_bone_in", Animal: "beef", Name: "Ribeye (bone-in)", TargetF: 130, PitF: 250, DefaultWeight: 1.75, ThicknessIn: 1.75, KMinutes: 0, Alpha: 0, RefWeightLb: 1.75, calibHours: 0.95, CarryoverC: 0.025},
	{ID: "prime_rib", Animal: "beef", Name: "Prime rib", TargetF: 135, PitF: 225, DefaultWeight: 8, KMinutes: 117, Alpha: 2.0 / 3, RefWeightLb: 8, CarryoverC: 0.045},
	// Pork
	{ID: "pork_shoulder", Animal: "pork", Name: "Shoulder / butt", TargetF: 203, PitF: 250, DefaultWeight: 8, KMinutes: 95, Alpha: 2.0 / 3, Stall: true, StallStartF: 150, StallEndF: 175, StallMinutes: 180, RefWeightLb: 8, CarryoverC: 0.04},
	{ID: "pork_spare_ribs", Animal: "pork", Name: "Spare ribs", TargetF: 198, PitF: 250, DefaultWeight: 3, KMinutes: 163, Alpha: 0.25, Stall: true, StallStartF: 150, StallEndF: 170, StallMinutes: 60, RefWeightLb: 3, CarryoverC: 0.025},
	{ID: "st_louis_ribs", Animal: "pork", Name: "St. Louis ribs", TargetF: 198, PitF: 250, DefaultWeight: 2.5, KMinutes: 0, Alpha: 0.25, Stall: true, StallStartF: 150, StallEndF: 170, StallMinutes: 50, RefWeightLb: 2.5, calibHours: 5, CarryoverC: 0.025},
	{ID: "baby_back_ribs", Animal: "pork", Name: "Baby back ribs", TargetF: 195, PitF: 250, DefaultWeight: 2.5, KMinutes: 134, Alpha: 0.25, Stall: true, StallStartF: 150, StallEndF: 170, StallMinutes: 45, RefWeightLb: 2.5, CarryoverC: 0.025},
	{ID: "pork_belly", Animal: "pork", Name: "Belly (slab)", TargetF: 200, PitF: 250, DefaultWeight: 5, KMinutes: 0, Alpha: 0.4, Stall: true, StallStartF: 155, StallEndF: 175, StallMinutes: 60, RefWeightLb: 5, calibHours: 6, CarryoverC: 0.03},
	{ID: "pork_loin", Animal: "pork", Name: "Loin", TargetF: 145, PitF: 250, DefaultWeight: 4, KMinutes: 97, Alpha: 2.0 / 3, RefWeightLb: 4, CarryoverC: 0.04},
	// Poultry
	{ID: "whole_chicken", Animal: "poultry", Name: "Whole chicken", TargetF: 165, PitF: 275, DefaultWeight: 5, KMinutes: 81, Alpha: 2.0 / 3, RefWeightLb: 5, CarryoverC: 0.04},
	{ID: "spatchcock_chicken", Animal: "poultry", Name: "Spatchcock chicken", TargetF: 165, PitF: 325, DefaultWeight: 4.5, KMinutes: 0, Alpha: 0.3, RefWeightLb: 4.5, calibHours: 1.4, CarryoverC: 0.035},
	{ID: "chicken_thighs", Animal: "poultry", Name: "Chicken thighs (bone-in)", TargetF: 185, PitF: 300, DefaultWeight: 2, KMinutes: 0, Alpha: 0, RefWeightLb: 2, calibHours: 1.25, CarryoverC: 0.02},
	{ID: "chicken_wings", Animal: "poultry", Name: "Chicken wings", TargetF: 180, PitF: 325, DefaultWeight: 2, KMinutes: 0, Alpha: 0, RefWeightLb: 2, calibHours: 1, CarryoverC: 0.015},
	{ID: "turkey", Animal: "poultry", Name: "Whole turkey", TargetF: 165, PitF: 275, DefaultWeight: 12, KMinutes: 98, Alpha: 2.0 / 3, RefWeightLb: 12, CarryoverC: 0.045},
	{ID: "turkey_breast", Animal: "poultry", Name: "Turkey breast (bone-in)", TargetF: 165, PitF: 275, DefaultWeight: 6, KMinutes: 0, Alpha: 2.0 / 3, RefWeightLb: 6, calibHours: 3, CarryoverC: 0.04},
	// Lamb
	{ID: "lamb_shoulder", Animal: "lamb", Name: "Shoulder", TargetF: 195, PitF: 250, DefaultWeight: 5, KMinutes: 98, Alpha: 2.0 / 3, Stall: true, StallStartF: 155, StallEndF: 175, StallMinutes: 120, RefWeightLb: 5, CarryoverC: 0.04},
	{ID: "lamb_leg", Animal: "lamb", Name: "Leg (bone-in)", TargetF: 140, PitF: 250, DefaultWeight: 7, KMinutes: 0, Alpha: 2.0 / 3, RefWeightLb: 7, calibHours: 4, CarryoverC: 0.045},
	// Fish
	{ID: "salmon", Animal: "fish", Name: "Salmon (side)", TargetF: 140, PitF: 225, DefaultWeight: 2, ThicknessIn: 1.25, KMinutes: 89, Alpha: 0.3, RefWeightLb: 2, CarryoverC: 0.025},
	// Other
	{ID: "other", Animal: "other", Name: "Other", TargetF: 195, PitF: 250, DefaultWeight: 5, KMinutes: 92, Alpha: 2.0 / 3, Stall: true, StallStartF: 150, StallEndF: 175, StallMinutes: 120, RefWeightLb: 5, CarryoverC: 0.04},
}

func init() {
	for i := range presets {
		if presets[i].calibHours > 0 {
			presets[i].KMinutes = solveK(presets[i])
		}
	}
	presetByID = indexPresets()
}

// solveK finds the k for which the default plan matches calibHours.
func solveK(p Preset) float64 {
	lo, hi := 5.0, 1000.0
	for i := 0; i < 60; i++ {
		mid := (lo + hi) / 2
		p.KMinutes = mid
		presetByID[p.ID] = p
		h := Plan(Profile{Meat: p.ID, WeightLb: p.DefaultWeight, TargetF: p.TargetF, PitF: p.PitF}, DefaultParams(p), 38, time.Time{}).RemainingS / 3600
		if h > p.calibHours {
			hi = mid
		} else {
			lo = mid
		}
	}
	return math.Round((lo + hi) / 2)
}

var presetByID = indexPresets()

func indexPresets() map[string]Preset {
	m := make(map[string]Preset, len(presets))
	for _, p := range presets {
		m[p.ID] = p
	}
	return m
}

// Presets returns all meat presets in display order.
func Presets() []Preset {
	out := append([]Preset(nil), presets...)
	return out
}

// PresetIDs returns the preset IDs, sorted.
func PresetIDs() []string {
	ids := make([]string, 0, len(presets))
	for _, p := range presets {
		ids = append(ids, p.ID)
	}
	sort.Strings(ids)
	return ids
}

// Lookup returns the preset for id, falling back to "other".
func Lookup(id string) (Preset, bool) {
	p, ok := presetByID[id]
	if !ok {
		return presetByID["other"], false
	}
	return p, true
}

// How strongly heating time grows with thickness. Heat soaking through the
// meat alone would make it the square, but in a smoker the slow step is the
// air warming the surface, and that part grows only in proportion.
// Simulated steaks and fillets up to 2.5 in thick came out at 1.16 to 1.26.
const thicknessPower = 1.2

// Limits on a measured thickness, inches: the range steaks and fillets come in.
const (
	MinThicknessIn = 0.5
	MaxThicknessIn = 2.5
)

// ThicknessFactor is how much slower (above 1) or faster a piece heats than
// its weight alone suggests, from how its measured thickness compares with
// what is usual for the cut at that weight. 1 when it wasn't measured, or for
// a cut that doesn't use it.
func (p Preset) ThicknessFactor(weight, thick float64) float64 {
	if thick <= 0 || p.ThicknessIn <= 0 {
		return 1
	}
	if weight <= 0 {
		weight = p.DefaultWeight
	}
	usual := p.ThicknessIn * math.Pow(math.Max(weight, 0.5)/p.DefaultWeight, p.Alpha/2)
	return clamp(math.Pow(thick/usual, thicknessPower), 0.2, 3)
}

// Params are the (possibly learned) model parameters for one meat type.
type Params struct {
	KMinutes     float64 `json:"k_minutes"`
	KLogSD       float64 `json:"k_log_sd"`
	StallMinutes float64 `json:"stall_minutes"`
	StallLogSD   float64 `json:"stall_log_sd"`
	// StallClimbF is how many degrees the core still gains during the
	// stall; learned from your cooks. 0 (older saved params) means the
	// default.
	StallClimbF float64 `json:"stall_climb_f,omitempty"`
	// Gamma is how much heating slows per degree F as the meat warms
	// (evaporative cooling grows with surface temperature).
	Gamma float64 `json:"gamma"`
	// Spritzing habit: minutes of heating each spritz costs, how often you
	// spritz (minutes, 0 = unknown) and the share of cooks you spritz in.
	SpritzMinutes float64 `json:"spritz_minutes"` // measured minutes lost per spritz (informational; not used in estimates)
	SpritzEvery   float64 `json:"spritz_every"`
	SpritzShare   float64 `json:"spritz_share"`
	// PostStallFactor multiplies the heating time constant once the stall
	// is over (the surface has dried; bark has formed). 1 = same as before
	// the stall; learned from your cooks. 0 (older saved params) means 1.
	PostStallFactor float64 `json:"post_stall_factor"`
	// PostStallSlope is how that time constant changes per degree F as the
	// core climbs from the stall to the target: 0 = constant, negative =
	// heating picks up toward the end. Learned from your cooks.
	PostStallSlope float64 `json:"post_stall_slope,omitempty"`
	// CarryoverC is the learned carryover coefficient (see carryover.go);
	// 0 means the preset's.
	CarryoverC float64 `json:"carryover_c,omitempty"`
	// Calib is the learned self-correction per phase (heating, stall,
	// post_stall): the factor mise's remaining time is multiplied by,
	// measured from how far off its own estimates ran in past cooks.
	// Missing phases mean 1.
	Calib  map[string]float64 `json:"calib,omitempty"`
	NCooks int                `json:"n_cooks"`
}

// Calibration is the self-correction for a phase (1 if none is learned).
func (p Params) Calibration(phase string) float64 {
	if f, ok := p.Calib[phase]; ok && f > 0 {
		return f
	}
	return 1
}

// StallClimb is StallClimbF with the unset value treated as the default.
func (p Params) StallClimb() float64 {
	if p.StallClimbF <= 0 {
		return defaultStallClimbF
	}
	return p.StallClimbF
}

// PostStall is PostStallFactor with the unset value treated as 1.
func (p Params) PostStall() float64 {
	if p.PostStallFactor <= 0 {
		return 1
	}
	return p.PostStallFactor
}

// Default spreads used before any history exists.
const (
	defaultKLogSD     = 0.18
	defaultStallLogSD = 0.40

	defaultStallClimbF = 6.0
	minStallClimbF     = 1.0
	maxStallClimbF     = 20.0
)

// DefaultParams returns the un-learned parameters for a preset.
func DefaultParams(p Preset) Params {
	gamma := 0.003
	if p.Stall {
		gamma = 0.007
	}
	return Params{
		KMinutes:      p.KMinutes,
		KLogSD:        defaultKLogSD,
		StallMinutes:  p.StallMinutes,
		StallLogSD:    defaultStallLogSD,
		StallClimbF:   defaultStallClimbF,
		Gamma:         gamma,
		SpritzMinutes: defaultSpritzMinutes,

		PostStallFactor: 1,
		CarryoverC:      p.CarryoverC,
	}
}
