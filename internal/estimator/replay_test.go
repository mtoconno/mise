package estimator

import (
	"bufio"
	"encoding/csv"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestReplayCombustionCSV scores the estimator on a real cook exported from
// the Combustion app (Probe → Share → CSV). It is skipped unless
// MISE_REPLAY_CSV points at an export:
//
//	MISE_REPLAY_CSV=~/Downloads/ProbeData_X.csv MISE_REPLAY_MEAT=beef_plate_ribs \
//	MISE_REPLAY_WEIGHT=4.5 MISE_REPLAY_TARGET=203 go test ./internal/estimator -run Replay -v
//
// The probe's virtual ambient sensor stands in for the pit. The cook starts
// when the probe first reports being inserted and ends when the core first
// reaches the target.
func TestReplayCombustionCSV(t *testing.T) {
	path := os.Getenv("MISE_REPLAY_CSV")
	if path == "" {
		t.Skip("set MISE_REPLAY_CSV to a Combustion CSV export")
	}
	meat := envOr("MISE_REPLAY_MEAT", "brisket")
	p, ok := Lookup(meat)
	if !ok {
		t.Fatalf("unknown meat %q", meat)
	}
	weight, _ := strconv.ParseFloat(envOr("MISE_REPLAY_WEIGHT", "0"), 64)
	target := p.TargetF
	if v, err := strconv.ParseFloat(os.Getenv("MISE_REPLAY_TARGET"), 64); err == nil {
		target = v
	}
	c, pit, err := readCombustionCSV(path, target)
	if err != nil {
		t.Fatal(err)
	}
	c.Meat, c.WeightLb, c.TargetF = meat, weight, target
	t.Logf("%s: %.1f h from insertion to %.0f°F, pit (probe ambient) ~%.0f°F", meat, c.TargetReachedAt.Sub(c.StartedAt).Hours(), target, pit)
	pts := calibrate([]slabRun{{c, pit}}, func(slabRun) Params { return DefaultParams(p) })
	meanAbs, cov := summarize(t, "replay", pts)
	t.Logf("overall: mean |error| %.1f%%, inside P10-P90 %.0f%%", meanAbs, cov*100)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// readCombustionCSV reads a Combustion probe export into a cook: from the
// first "inserted" reading to the first core reading at or above target.
// It also returns the median ambient reading as the planned pit.
func readCombustionCSV(path string, target float64) (CookHistory, float64, error) {
	f, err := os.Open(path)
	if err != nil {
		return CookHistory{}, 0, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	var session time.Time
	for { // metadata lines, then the header row
		line, err := br.ReadString('\n')
		if err != nil {
			return CookHistory{}, 0, err
		}
		if v, ok := strings.CutPrefix(line, "Session Start Date: "); ok {
			session, _ = time.ParseInLocation("2006-01-02 15:04:05", strings.TrimSpace(v), time.Local)
		}
		if strings.HasPrefix(line, "Timestamp,") {
			break
		}
	}
	// The header was consumed; columns per CSV version 6.
	const (
		colTime    = 0
		colCore    = 11
		colAmbient = 13
		colState   = 19
	)
	r := csv.NewReader(br)
	var c CookHistory
	var ambients []float64
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return CookHistory{}, 0, err
		}
		secs, _ := strconv.ParseFloat(rec[colTime], 64)
		core, _ := strconv.ParseFloat(rec[colCore], 64)
		amb, _ := strconv.ParseFloat(rec[colAmbient], 64)
		now := session.Add(time.Duration(secs * float64(time.Second)))
		if c.StartedAt.IsZero() {
			if rec[colState] == "Probe Not Inserted" {
				continue
			}
			c.StartedAt = now
		}
		s := Sample{T: now, CoreF: core*9/5 + 32, PitF: amb*9/5 + 32}
		c.Samples = append(c.Samples, s)
		ambients = append(ambients, s.PitF)
		if s.CoreF >= target {
			c.TargetReachedAt = now
			break
		}
	}
	if c.TargetReachedAt.IsZero() {
		return CookHistory{}, 0, io.ErrUnexpectedEOF
	}
	return c, medianOf(ambients), nil
}

func medianOf(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[len(s)/2]
}
