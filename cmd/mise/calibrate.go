package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"text/tabwriter"
	"time"

	"github.com/mtoconno/mise/internal/store"
)

// calibrate reports how the live estimates of your finished cooks compared
// with what actually happened: at 25/50/75/90% of each cook, the error of
// the estimate and whether the finish fell inside its likely range (P10 to
// P90). Over many cooks about 80% should; much less means the range is too
// narrow, much more that it is too wide.
func calibrate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("calibrate", flag.ExitOnError)
	dbPath := fs.String("db", env("MISE_DB", "data/mise.db"), "SQLite database file (MISE_DB)")
	withSim := fs.Bool("sim", false, "include simulated cooks")
	fs.Parse(args)

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	cooks, err := st.ListCooks(ctx, 1000)
	if err != nil {
		return err
	}
	preds := map[int64][]store.Prediction{}
	for _, c := range cooks {
		if c.TargetReachedAt == nil || (c.Source == "sim" && !*withSim) {
			continue
		}
		ps, err := st.Predictions(ctx, c.ID)
		if err != nil {
			return err
		}
		preds[c.ID] = ps
	}
	writeCalibration(os.Stdout, cooks, preds)
	return nil
}

var checkpoints = []float64{0.25, 0.5, 0.75, 0.9}

type calibRow struct {
	cook     store.Cook
	frac     float64
	errPct   float64 // (estimate - actual) / actual
	inside   bool    // actual within P10..P90
	hasRange bool
}

// calibrationRows scores, for each cook that reached its target, the stored
// estimate nearest each checkpoint (if one is within 10 minutes of it).
func calibrationRows(cooks []store.Cook, preds map[int64][]store.Prediction) []calibRow {
	var out []calibRow
	for _, c := range cooks {
		ps, ok := preds[c.ID]
		if !ok || c.TargetReachedAt == nil {
			continue
		}
		total := c.TargetReachedAt.Sub(c.StartedAt)
		for _, f := range checkpoints {
			at := c.StartedAt.Add(time.Duration(f * float64(total)))
			var best *store.Prediction
			for i := range ps {
				d := ps[i].T.Sub(at).Abs()
				if d <= 10*time.Minute && (best == nil || d < best.T.Sub(at).Abs()) {
					best = &ps[i]
				}
			}
			if best == nil {
				continue
			}
			actual := c.TargetReachedAt.Sub(best.T).Seconds()
			if actual < 60 {
				continue
			}
			r := calibRow{cook: c, frac: f, errPct: 100 * (best.RemainingS - actual) / actual}
			if best.P90S > 0 {
				r.hasRange = true
				r.inside = best.P10S <= actual && actual <= best.P90S
			}
			out = append(out, r)
		}
	}
	return out
}

func writeCalibration(w io.Writer, cooks []store.Cook, preds map[int64][]store.Prediction) {
	rows := calibrationRows(cooks, preds)
	if len(rows) == 0 {
		fmt.Fprintln(w, "No finished cooks with stored estimates yet. Finish a cook (reaching its target) and run this again.")
		return
	}
	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "Cook\tAt\tError\tFinish in likely range")
	for _, r := range rows {
		name := r.cook.Name
		if name == "" {
			name = r.cook.Meat
		}
		fmt.Fprintf(tw, "%s %s\t%.0f%%\t%+.0f%%\t%s\n", r.cook.StartedAt.Format("Jan 2"), name, r.frac*100, r.errPct, yesNo(r))
	}
	tw.Flush()

	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "Overall\tAvg |error|\tBias\tIn likely range")
	for _, f := range checkpoints {
		var abs, bias float64
		var n, in, ranged int
		for _, r := range rows {
			if r.frac != f {
				continue
			}
			abs += math.Abs(r.errPct)
			bias += r.errPct
			n++
			if r.hasRange {
				ranged++
				if r.inside {
					in++
				}
			}
		}
		if n == 0 {
			continue
		}
		cov := "–"
		if ranged > 0 {
			cov = fmt.Sprintf("%d of %d (%.0f%%)", in, ranged, 100*float64(in)/float64(ranged))
		}
		fmt.Fprintf(tw, "at %.0f%%\t%.0f%%\t%+.0f%%\t%s\n", f*100, abs/float64(n), bias/float64(n), cov)
	}
	tw.Flush()
	fmt.Fprintln(w, "\nBias above 0 means estimates ran long. About 80% should land in the likely range.")
}

func yesNo(r calibRow) string {
	switch {
	case !r.hasRange:
		return "–"
	case r.inside:
		return "yes"
	default:
		return "no"
	}
}
