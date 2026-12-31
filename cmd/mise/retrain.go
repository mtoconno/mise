package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"

	"github.com/mtoconno/mise/internal/cook"
	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/store"
)

// retrain relearns the whole model from the cook history in the database:
// every cut and every meat type, re-analysing cooks saved by an older
// version. mise already retrains on its own when a cook is finished or
// deleted; this is for running it by hand (after an upgrade, say).
//
// A dashboard that is running loaded the model when it started, so restart
// it afterwards to use the result.
//
//	mise retrain [-db data/mise.db] [-learn-from-sim]
func retrain(ctx context.Context, args []string, out io.Writer, log *slog.Logger) error {
	fs := flag.NewFlagSet("retrain", flag.ContinueOnError)
	fs.SetOutput(out)
	dbPath := fs.String("db", env("MISE_DB", "data/mise.db"), "SQLite database file (MISE_DB)")
	learnSim := fs.Bool("learn-from-sim", envBool("MISE_LEARN_FROM_SIM", false), "let simulated cooks train the model (MISE_LEARN_FROM_SIM)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	m, err := cook.New(ctx, cook.Config{Store: st, SourceName: "retrain", LearnFromSim: *learnSim, SkipTraining: true, Log: log})
	if err != nil {
		return err
	}
	if err := m.RetrainAll(ctx); err != nil {
		return err
	}
	params, err := st.ModelParams(ctx)
	if err != nil {
		return err
	}
	corr, err := st.Correction(ctx)
	if err != nil {
		return err
	}
	writeRetrainSummary(out, params, corr)
	return nil
}

func writeRetrainSummary(out io.Writer, params map[string]estimator.Params, corr *estimator.Correction) {
	if len(params) == 0 {
		fmt.Fprintln(out, "No finished cooks to learn from yet: every cut uses its defaults.")
		return
	}
	cuts := make([]string, 0, len(params))
	for c := range params {
		cuts = append(cuts, c)
	}
	sort.Strings(cuts)
	fmt.Fprintln(out, "Retrained from your cooks:")
	for _, cut := range cuts {
		p := params[cut]
		preset, _ := estimator.Lookup(cut)
		line := fmt.Sprintf("  %-28s %2d cook%s", preset.Name, p.NCooks, map[bool]string{true: "", false: "s"}[p.NCooks == 1])
		if preset.Stall {
			line += fmt.Sprintf(", stall about %.0f min", p.StallMinutes)
		}
		var corr []string
		for _, ph := range []string{estimator.PhaseHeating, estimator.PhaseStall, estimator.PhasePostStall} {
			if f, ok := p.Calib[ph]; ok {
				corr = append(corr, fmt.Sprintf("%s %+.0f%%", strings.ReplaceAll(ph, "_", "-"), (f-1)*100))
			}
		}
		if len(corr) > 0 {
			line += ", self-correction " + strings.Join(corr, " ")
		}
		fmt.Fprintln(out, line)
	}
	switch c := corr; {
	case c == nil:
	case c.NCooks < c.Need:
		fmt.Fprintf(out, "Correction model: off until it has %d cooks to learn from (%d so far).\n", c.Need, c.NCooks)
	case c.On:
		fmt.Fprintf(out, "Correction model: on, trained on %d cooks. Tested on cooks it hadn't seen, it cut the average miss from %.1f%% to %.1f%%.\n", c.NCooks, c.ErrBefore, c.ErrAfter)
	default:
		fmt.Fprintf(out, "Correction model: off. Tested on cooks it hadn't seen, it didn't help enough (average miss %.1f%% without it, %.1f%% with it, %d cooks).\n", c.ErrBefore, c.ErrAfter, c.NCooks)
	}
	fmt.Fprintln(out, "If the dashboard is running, restart it to use the new model.")
}
