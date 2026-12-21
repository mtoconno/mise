// Package source produces device readings from Bluetooth or a simulator.
package source

import (
	"context"
	"time"

	"github.com/mtoconno/mise/internal/telemetry"
)

// Source emits readings until ctx is cancelled.
type Source interface {
	Name() string
	Run(ctx context.Context, out chan<- telemetry.Reading) error
}

// CookInfo is what a cook-aware source learns about a new cook.
type CookInfo struct {
	Meat        string
	WeightLb    float64
	ThicknessIn float64 // 0: not measured
	TargetF     float64
	PitF        float64
	// Carryover: the cook comes off at the pull temperature, not the target.
	Carryover bool
	// Set when an in-progress cook is resumed after a restart.
	ResumeAt  time.Time
	LastCoreF float64
}

// CookAware sources are told when cooks start and stop (the simulator uses
// this to put a virtual piece of meat on).
type CookAware interface {
	CookStarted(CookInfo)
	CookEnded()
	Wrapped()
}

// CarryoverAware sources are told when carryover is switched on or off
// mid-cook (the simulator moves where it takes the meat off).
type CarryoverAware interface {
	CarryoverSet(on bool)
}

// Spritzer sources react to the meat being spritzed (the simulator).
type Spritzer interface {
	Spritzed()
}

// Clocked sources run on their own clock (the simulator can run faster than
// real time).
type Clocked interface {
	Now() time.Time
}
