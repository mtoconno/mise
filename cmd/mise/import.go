package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mtoconno/mise/internal/cook"
	"github.com/mtoconno/mise/internal/cookcsv"
	"github.com/mtoconno/mise/internal/estimator"
	"github.com/mtoconno/mise/internal/store"
)

// importCooks loads cooks exported from a mise dashboard (the Export button)
// into this install's history, where they can be viewed, compared and, with
// -learn, used to train the model.
//
//	mise import [-db data/mise.db] [-learn] [-force] FILE.csv...
func importCooks(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(out)
	dbPath := fs.String("db", env("MISE_DB", "data/mise.db"), "SQLite database file (MISE_DB)")
	learn := fs.Bool("learn", false, "let the imported cooks train this install's model (off: view and compare only)")
	force := fs.Bool("force", false, "import a cook even if one with the same meat and start time is already there")
	fs.Usage = func() {
		fmt.Fprintln(out, "usage: mise import [-db FILE] [-learn] [-force] FILE.csv...")
		fmt.Fprintln(out, "Loads cooks exported with the dashboard's Export button.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("no files to import")
	}

	st, err := store.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	var imported, learnable, failed int
	for _, path := range fs.Args() {
		c, err := importFile(ctx, st, path, *learn, *force)
		switch {
		case errors.Is(err, errDuplicate):
			fmt.Fprintf(out, "%s: skipped, already imported as %q (use -force to import it again)\n", path, c.Name)
		case err != nil:
			fmt.Fprintf(out, "%s: %v\n", path, err)
			failed++
		default:
			imported++
			how := "view and compare only"
			if !c.SkipLearning && c.Source != "sim" && c.TargetReachedAt != nil && c.Status == store.StatusCompleted {
				how = "will train the model"
				learnable++
			}
			fmt.Fprintf(out, "%s: imported %q (%s, %s), %s\n", path, c.Name, c.Meat, c.StartedAt.Format("2006-01-02"), how)
		}
	}
	if learnable > 0 {
		// Retrain here so the stored model is current; a dashboard that is
		// already running keeps its own copy until it retrains.
		m, err := cook.New(ctx, cook.Config{Store: st, SourceName: "import"})
		if err != nil {
			return err
		}
		if err := m.RetrainAll(ctx); err != nil {
			return fmt.Errorf("retraining: %w", err)
		}
		fmt.Fprintln(out, "Model retrained. If the dashboard is running, restart it to use the new model.")
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files could not be imported", failed, fs.NArg())
	}
	if imported == 0 {
		fmt.Fprintln(out, "Nothing new imported.")
	}
	return nil
}

var errDuplicate = errors.New("already imported")

func importFile(ctx context.Context, st *store.Store, path string, learn, force bool) (*store.Cook, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ic, err := cookcsv.Read(f)
	if err != nil {
		return nil, err
	}
	c := &ic.Cook
	if !force {
		if prev, err := st.FindCook(ctx, c.Meat, c.StartedAt); err == nil {
			return prev, errDuplicate
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	// A simulated cook stays marked as one (it never trains the model
	// unless the dashboard runs with -learn-from-sim); anything else is
	// recorded as imported.
	if c.Source != "sim" {
		c.Source = "import"
	}
	c.SkipLearning = !learn
	note := "Imported from " + filepath.Base(path) + "."
	if c.Notes = strings.TrimSpace(c.Notes); c.Notes != "" {
		note += " " + c.Notes
	}
	c.Notes = note
	// The after-cook analysis (average pit, stall, fitted heating) that the
	// history shows: otherwise it only runs for cooks that train the model.
	if c.TargetReachedAt != nil {
		if a, ok := estimator.Analyze(estimator.CookHistory{
			Meat: c.Meat, WeightLb: c.WeightLb, ThicknessIn: c.ThicknessIn, TargetF: c.TargetF, StartedAt: c.StartedAt,
			TargetReachedAt: *c.TargetReachedAt, WrappedAt: c.WrappedAt, Samples: store.Samples(ic.Readings),
			Spritzes: ic.Spritzes, Predictions: store.Records(ic.Predictions),
		}); ok {
			c.Analysis = &a
		}
	}
	if err := st.ImportCook(ctx, ic); err != nil {
		return nil, err
	}
	if c.Analysis != nil {
		if err := st.UpdateCook(ctx, c); err != nil {
			return nil, err
		}
	}
	return c, nil
}
