// Package cookcsv reads and writes a cook as a CSV file, the format of the
// dashboard's Export button and of `mise import`: one file per cook that a
// spreadsheet can open and another mise install can load.
package cookcsv

import (
	"encoding/csv"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/store"
)

// Version changes whenever the columns or the header block change, so a
// reader knows which layout a file has. Read accepts this version and older.
const Version = 1

// Magic is the first line of every export.
const Magic = "mise cook export"

// timeLayout is RFC 3339 with milliseconds: readings can be seconds apart.
const timeLayout = "2006-01-02T15:04:05.000Z07:00"

var unsafeName = regexp.MustCompile(`[^a-z0-9]+`)

// FileName is the download's file name, e.g. mise-2026-12-19-saturday-brisket.csv.
func FileName(c *store.Cook) string {
	slug := strings.Trim(unsafeName.ReplaceAllString(strings.ToLower(c.Name), "-"), "-")
	if len(slug) > 40 {
		slug = strings.Trim(slug[:40], "-")
	}
	if slug == "" {
		slug = c.Meat
	}
	return fmt.Sprintf("mise-%s-%s.csv", c.StartedAt.Format("2006-01-02"), slug)
}

// Write writes a cook as a CSV file: a block describing the cook, a blank
// line, then one row per reading with mise's and the Combustion probe's
// predictions on the readings nearest each once-a-minute snapshot.
// Temperatures are in F; times carry their UTC offset. Probe serial numbers
// are not written: probes are numbered in the order the cook used them.
func Write(w io.Writer, c *store.Cook, rs []store.Reading, ps []store.Prediction, spritzes []time.Time, now time.Time) error {
	cw := csv.NewWriter(w)
	ts := func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return ""
		}
		return t.Format(timeLayout)
	}
	num := func(v float64, prec int) string { return strconv.FormatFloat(v, 'f', prec, 64) }
	opt := func(v *float64, prec int) string {
		if v == nil {
			return ""
		}
		return num(*v, prec)
	}
	onOff := map[bool]string{true: "on", false: "off"}

	// Probes, numbered in the cook's order (the first is the one it started with).
	var serials []string
	for _, sn := range strings.Split(c.ProbeSerial, ",") {
		if sn = strings.TrimSpace(sn); sn != "" {
			serials = append(serials, sn)
		}
	}
	for _, r := range rs { // a probe seen in the readings but not listed
		for sn := range r.Probes {
			if !contains(serials, sn) {
				serials = append(serials, sn)
			}
		}
	}
	multi := false
	for _, r := range rs {
		if len(r.Probes) > 0 {
			multi = true
			break
		}
	}

	p, _ := estimator.Lookup(c.Meat)
	started := c.StartedAt
	var initial string
	if c.InitialEstimateS != nil {
		initial = num(*c.InitialEstimateS/60, 0)
	}
	thick := "" // not measured
	if c.ThicknessIn > 0 {
		thick = num(c.ThicknessIn, 2)
	}
	// Header block: the first field names the value; Meat also carries the
	// cut's display name.
	header := [][]string{
		{Magic},
		{"Export version", strconv.Itoa(Version)},
		{"Exported", now.Format(time.RFC3339)},
		{"Cook", c.Name},
		{"Meat", c.Meat, p.Name},
		{"Weight (lb)", num(c.WeightLb, 2)},
		{"Thickness (in)", thick},
		{"Target (F)", num(c.TargetF, 1)},
		{"Pit plan (F)", num(c.PitF, 0)},
		{"Carryover", onOff[c.Carryover]},
		{"Started", ts(&started)},
		{"Wrapped", ts(c.WrappedAt)},
		{"Target reached", ts(c.TargetReachedAt)},
		{"Ended", ts(c.EndedAt)},
		{"Status", c.Status},
		{"Source", c.Source},
		{"Plan at start (min)", initial},
		{"Probes", strconv.Itoa(max(len(serials), 1))},
		{"Spritzes", strconv.Itoa(len(spritzes))},
		{"Notes", c.Notes},
		{},
	}
	for _, row := range header {
		if err := cw.Write(row); err != nil {
			return err
		}
	}

	cols := []string{"time", "elapsed_min", "core_f", "surface_f", "ambient_f", "pit_f", "setpoint_f", "fan_pct", "lid_open", "spritz"}
	if multi {
		for i := range serials {
			cols = append(cols, fmt.Sprintf("probe_%d_core_f", i+1))
		}
	}
	cols = append(cols, "phase", "mise_progress", "mise_remaining_min", "mise_p10_min", "mise_p90_min", "mise_model_remaining_min",
		"combustion_remaining_min", "combustion_set_point_f", "combustion_state")
	if err := cw.Write(cols); err != nil {
		return err
	}

	// Each prediction snapshot and each spritz goes on the reading nearest
	// to it, so every one appears exactly once.
	predAt := make(map[int]store.Prediction, len(ps))
	for _, pr := range ps {
		if i := nearestReading(rs, pr.T); i >= 0 {
			predAt[i] = pr
		}
	}
	spritzAt := map[int]bool{}
	for _, t := range spritzes {
		if i := nearestReading(rs, t); i >= 0 {
			spritzAt[i] = true
		}
	}

	for i, r := range rs {
		lid, sprz := "", ""
		if r.LidOpen {
			lid = "1"
		}
		if spritzAt[i] {
			sprz = "1"
		}
		row := []string{
			r.T.Format(timeLayout), num(r.T.Sub(c.StartedAt).Minutes(), 2),
			opt(r.CoreF, 1), opt(r.SurfaceF, 1), opt(r.AmbientF, 1), opt(r.PitF, 1), opt(r.SetpointF, 0), opt(r.FanPct, 0),
			lid, sprz,
		}
		if multi {
			for _, sn := range serials {
				if v, ok := r.Probes[sn]; ok {
					row = append(row, num(v, 1))
				} else {
					row = append(row, "")
				}
			}
		}
		if pr, ok := predAt[i]; ok {
			var devMin string
			if pr.DeviceRemainingS != nil {
				devMin = num(*pr.DeviceRemainingS/60, 1)
			}
			row = append(row, pr.Phase, num(pr.Progress, 3), num(pr.RemainingS/60, 1), num(pr.P10S/60, 1), num(pr.P90S/60, 1),
				num(pr.ModelRemainingS/60, 1), devMin, opt(pr.DeviceSetPointF, 1), pr.DeviceState)
		} else {
			row = append(row, "", "", "", "", "", "", "", "", "")
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// nearestReading is the index of the reading closest to t (within two
// minutes), or -1.
func nearestReading(rs []store.Reading, t time.Time) int {
	i := sort.Search(len(rs), func(i int) bool { return !rs[i].T.Before(t) })
	best, bd := -1, 2*time.Minute+1
	for _, j := range []int{i - 1, i} {
		if j < 0 || j >= len(rs) {
			continue
		}
		d := rs[j].T.Sub(t)
		if d < 0 {
			d = -d
		}
		if d < bd {
			best, bd = j, d
		}
	}
	return best
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
