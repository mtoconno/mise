package source

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/mtoconno/mise/internal/telemetry"
)

// drain collects readings for a wall-clock duration.
func drain(ch <-chan telemetry.Reading, d time.Duration) []telemetry.Reading {
	var out []telemetry.Reading
	deadline := time.After(d)
	for {
		select {
		case r := <-ch:
			out = append(out, r)
		case <-deadline:
			return out
		}
	}
}

func TestSimCookHeatsMeatAndReportsFan(t *testing.T) {
	s := &Sim{Speed: 3000} // ~50 simulated minutes per wall second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan telemetry.Reading, 4096)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, ch) }()

	s.CookStarted(CookInfo{Meat: "pork_shoulder", WeightLb: 8, TargetF: 203, PitF: 250})
	rs := drain(ch, 1500*time.Millisecond)

	var firstCore, lastCore float64
	var pits []float64
	var probes, statuses int
	var prev time.Time
	for _, r := range rs {
		if !prev.IsZero() && r.Time.Before(prev) {
			t.Fatalf("readings out of order: %v after %v", r.Time, prev)
		}
		prev = r.Time
		if p := r.Probe; p != nil {
			if probes == 0 {
				firstCore = p.CoreF
			}
			lastCore = p.CoreF
			probes++
		}
		if e := r.Engine; e != nil && e.HasStatus {
			if !e.LidOpen {
				pits = append(pits, e.ControlTempF)
			}
			statuses++
			if e.FanPct < 0 || e.FanPct > 100 {
				t.Errorf("fan out of range: %v", e.FanPct)
			}
		}
	}
	if probes < 50 || statuses < 50 {
		t.Fatalf("too few readings: %d probe, %d engine status", probes, statuses)
	}
	if lastCore <= firstCore+10 {
		t.Errorf("meat didn't heat: %.1f -> %.1f F", firstCore, lastCore)
	}
	// Median of the second half (after warm-up; lid openings excluded).
	late := append([]float64(nil), pits[len(pits)/2:]...)
	sort.Float64s(late)
	if med := late[len(late)/2]; med < 235 || med > 265 {
		t.Errorf("pit not held near 250F: median %.1f", med)
	}

	// A spritz opens the lid briefly.
	s.Spritzed()
	lid := false
	for _, r := range drain(ch, 200*time.Millisecond) {
		if r.Engine != nil && r.Engine.LidOpen {
			lid = true
		}
	}
	if !lid {
		t.Error("spritz didn't open the lid")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("Run didn't stop on cancel")
	}
}
