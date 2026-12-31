package cookcsv

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/store"
)

// ProbeSerial is the stand-in serial for probe n (1-based) of an imported
// cook: exports leave the real serial numbers out.
func ProbeSerial(n int) string { return fmt.Sprintf("probe-%d", n) }

// maxProbes is more than any cook has (a MeatNet network carries 8): a file
// that claims more is damaged.
const maxProbes = 64

// parseNum reads a number. ParseFloat also takes "NaN" and "Inf", which no
// export contains and which can't be sent to the browser as JSON.
func parseNum(v string) (float64, error) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%q is not a number", v)
	}
	return f, nil
}

// Read parses a file written by Write (this version or older). The cook it
// returns has no ID, and its Source is the one in the file: the importer
// decides what to record.
func Read(r io.Reader) (*store.ImportedCook, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1 // the header block and the table differ
	cr.ReuseRecord = false
	first, err := cr.Read()
	if err != nil || len(first) == 0 || strings.TrimPrefix(first[0], "\ufeff") != Magic {
		return nil, errors.New("not a mise cook export (it should start with \"" + Magic + "\")")
	}

	// Header block, up to the column names (csv skips the blank line).
	meta := map[string][]string{}
	var cols []string
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			return nil, errors.New("no readings table in the file")
		}
		if err != nil {
			return nil, err
		}
		if len(rec) > 0 && rec[0] == "time" {
			cols = rec
			break
		}
		if len(rec) > 0 && rec[0] != "" {
			meta[rec[0]] = rec[1:]
		}
	}
	get := func(k string) string {
		if v := meta[k]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	if v := get("Export version"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("bad export version %q", v)
		}
		if n > Version {
			return nil, fmt.Errorf("this file is export version %d, made by a newer mise; update mise to import it", n)
		}
	}

	var c store.Cook
	c.Name = get("Cook")
	c.Meat = get("Meat")
	if _, ok := estimator.Lookup(c.Meat); !ok {
		return nil, fmt.Errorf("unknown meat %q (made by a newer mise?)", c.Meat)
	}
	if c.Name == "" {
		p, _ := estimator.Lookup(c.Meat)
		c.Name = p.Name
	}
	fl := func(k string) (float64, error) {
		v := get(k)
		if v == "" {
			return 0, nil
		}
		f, err := parseNum(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", k, err)
		}
		return f, nil
	}
	var errs []error
	collect := func(f float64, err error) float64 {
		if err != nil {
			errs = append(errs, err)
		}
		return f
	}
	c.WeightLb = collect(fl("Weight (lb)"))
	c.ThicknessIn = collect(fl("Thickness (in)")) // absent in older files
	c.TargetF = collect(fl("Target (F)"))
	c.PitF = collect(fl("Pit plan (F)"))
	if plan := collect(fl("Plan at start (min)")); plan > 0 {
		s := plan * 60
		c.InitialEstimateS = &s
	}
	c.Carryover = get("Carryover") == "on"
	c.Status = get("Status")
	c.Source = get("Source")
	c.Notes = get("Notes")
	tm := func(k string) *time.Time {
		v := get(k)
		if v == "" {
			return nil
		}
		t, err := parseTime(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", k, err))
			return nil
		}
		return &t
	}
	if t := tm("Started"); t != nil {
		c.StartedAt = *t
	} else if len(errs) == 0 {
		errs = append(errs, errors.New("the file has no start time"))
	}
	c.WrappedAt, c.TargetReachedAt, c.EndedAt = tm("Wrapped"), tm("Target reached"), tm("Ended")
	if c.WeightLb <= 0 || c.TargetF <= 0 {
		errs = append(errs, errors.New("the file is missing the weight or the target"))
	}
	if t := c.ThicknessIn; t != 0 && !(t >= estimator.MinThicknessIn && t <= estimator.MaxThicknessIn) {
		errs = append(errs, fmt.Errorf("thickness must be between %g and %g in", estimator.MinThicknessIn, estimator.MaxThicknessIn))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	nProbes := 1
	if n, err := strconv.Atoi(get("Probes")); err == nil && n > 1 {
		nProbes = n
	}

	// The readings table.
	idx := map[string]int{}
	probeCols := map[int]string{} // column -> stand-in serial
	for i, name := range cols {
		idx[name] = i
		var n int
		if _, err := fmt.Sscanf(name, "probe_%d_core_f", &n); err == nil && n > 0 {
			probeCols[i] = ProbeSerial(n)
			nProbes = max(nProbes, n) // in case the header counts fewer
		}
	}
	if nProbes > maxProbes {
		return nil, fmt.Errorf("the file claims %d probes", nProbes)
	}
	serials := make([]string, nProbes)
	for i := range serials {
		serials[i] = ProbeSerial(i + 1)
	}
	c.ProbeSerial = strings.Join(serials, ",")
	out := &store.ImportedCook{Cook: c}
	line := 0
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		line++
		field := func(name string) string {
			if i, ok := idx[name]; ok && i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		num := func(name string) (*float64, error) {
			v := field(name)
			if v == "" {
				return nil, nil
			}
			f, err := parseNum(v)
			if err != nil {
				return nil, fmt.Errorf("reading %d, %s: %w", line, name, err)
			}
			return &f, nil
		}
		t, err := parseTime(field("time"))
		if err != nil {
			return nil, fmt.Errorf("reading %d: %w", line, err)
		}
		rd := store.Reading{T: t, LidOpen: field("lid_open") == "1"}
		for _, f := range []struct {
			name string
			dst  **float64
		}{{"core_f", &rd.CoreF}, {"surface_f", &rd.SurfaceF}, {"ambient_f", &rd.AmbientF}, {"pit_f", &rd.PitF}, {"setpoint_f", &rd.SetpointF}, {"fan_pct", &rd.FanPct}} {
			if *f.dst, err = num(f.name); err != nil {
				return nil, err
			}
		}
		for i, sn := range probeCols {
			if i < len(rec) && strings.TrimSpace(rec[i]) != "" {
				v, err := parseNum(strings.TrimSpace(rec[i]))
				if err != nil {
					return nil, fmt.Errorf("reading %d, %s: %w", line, cols[i], err)
				}
				if rd.Probes == nil {
					rd.Probes = map[string]float64{}
				}
				rd.Probes[sn] = v
			}
		}
		out.Readings = append(out.Readings, rd)
		if field("spritz") == "1" {
			out.Spritzes = append(out.Spritzes, t)
		}
		if ph := field("phase"); ph != "" {
			p := store.Prediction{T: t, Phase: ph}
			if rd.CoreF != nil {
				p.CoreF = *rd.CoreF
			}
			mins := func(name string) (float64, bool, error) {
				f, err := num(name)
				if err != nil || f == nil {
					return 0, false, err
				}
				return *f * 60, true, nil
			}
			var ok bool
			if p.RemainingS, _, err = mins("mise_remaining_min"); err != nil {
				return nil, err
			}
			if p.ModelRemainingS, ok, err = mins("mise_model_remaining_min"); err != nil {
				return nil, err
			} else if !ok {
				p.ModelRemainingS = p.RemainingS
			}
			if p.P10S, ok, err = mins("mise_p10_min"); err != nil {
				return nil, err
			} else if !ok {
				p.P10S = p.RemainingS
			}
			if p.P90S, ok, err = mins("mise_p90_min"); err != nil {
				return nil, err
			} else if !ok {
				p.P90S = p.RemainingS
			}
			if f, err := num("mise_progress"); err != nil {
				return nil, err
			} else if f != nil {
				p.Progress = *f
			}
			if d, ok, err := mins("combustion_remaining_min"); err != nil {
				return nil, err
			} else if ok {
				p.DeviceRemainingS = &d
			}
			if p.DeviceSetPointF, err = num("combustion_set_point_f"); err != nil {
				return nil, err
			}
			p.DeviceState = field("combustion_state")
			out.Predictions = append(out.Predictions, p)
		}
	}
	if len(out.Readings) == 0 {
		return nil, errors.New("the file has no readings")
	}
	return out, nil
}

func parseTime(v string) (time.Time, error) {
	for _, layout := range []string{timeLayout, time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a time", v)
}
