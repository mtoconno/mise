// Package store persists cooks, their readings and the learned model in a
// single SQLite file.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mtoconno/mise/internal/estimator"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// ErrCookActive is returned by CreateCook when the database already has an
// active cook.
var ErrCookActive = errors.New("a cook is already active")

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and applies
// migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
	}
	// Rollback-journal mode (not WAL) keeps everything in the one file and
	// behaves well on Docker bind mounts. Write volume is tiny.
	// Escape URI metacharacters so a path containing ?, # or % still works.
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path)
	dsn := "file:" + esc + "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(DELETE)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite has one writer; serialise in-process.
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		return err
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		// The driver runs every statement in the script, so semicolons
		// inside triggers or CRLF line endings need no special handling.
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, name, time.Now().UnixMilli()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Time helpers: timestamps are stored as Unix milliseconds.

func ms(t time.Time) int64 { return t.UnixMilli() }

func msPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time { return time.UnixMilli(v) }

func fromNullMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMilli(v.Int64)
	return &t
}

func nullFloat(v sql.NullFloat64) *float64 {
	if !v.Valid {
		return nil
	}
	f := v.Float64
	return &f
}

// ---------------------------------------------------------------------------
// Cooks

// Cook statuses.
const (
	StatusActive    = "active"
	StatusCompleted = "completed"
	StatusDiscarded = "discarded"
)

// Cook is a cook session.
type Cook struct {
	ID               int64      `json:"id"`
	Name             string     `json:"name"`
	Meat             string     `json:"meat"`
	WeightLb         float64    `json:"weight_lb"`
	ThicknessIn      float64    `json:"thickness_in,omitempty"` // 0: not measured
	TargetF          float64    `json:"target_f"`
	PitF             float64    `json:"pit_f"`
	ProbeSerial      string     `json:"probe_serial"`
	Source           string     `json:"source"`
	Status           string     `json:"status"`
	Notes            string     `json:"notes"`
	StartedAt        time.Time  `json:"started_at"`
	WrappedAt        *time.Time `json:"wrapped_at,omitempty"`
	TargetReachedAt  *time.Time `json:"target_reached_at,omitempty"`
	EndedAt          *time.Time `json:"ended_at,omitempty"`
	InitialEstimateS *float64   `json:"initial_estimate_s,omitempty"`
	Carryover        bool       `json:"carryover"` // end at the pull temperature
	// SkipLearning keeps a cook out of the model (set when importing
	// someone else's cook without -learn). Fixed at creation.
	SkipLearning bool                    `json:"skip_learning,omitempty"`
	Analysis     *estimator.CookAnalysis `json:"analysis,omitempty"`
}

// Profile returns the estimator profile for this cook.
func (c *Cook) Profile() estimator.Profile {
	return estimator.Profile{
		Meat: c.Meat, WeightLb: c.WeightLb, ThicknessIn: c.ThicknessIn, TargetF: c.TargetF, PitF: c.PitF,
		StartedAt: c.StartedAt, WrappedAt: c.WrappedAt, Carryover: c.Carryover,
	}
}

const cookCols = `id, name, meat, weight_lb, target_f, pit_f, probe_serial, source, status, notes,
	started_at, wrapped_at, target_reached_at, ended_at, initial_estimate_s, analysis_json, carryover, skip_learning, thickness_in`

func scanCook(row interface{ Scan(...any) error }) (*Cook, error) {
	var c Cook
	var started int64
	var wrapped, reached, ended sql.NullInt64
	var initial sql.NullFloat64
	var analysis sql.NullString
	err := row.Scan(&c.ID, &c.Name, &c.Meat, &c.WeightLb, &c.TargetF, &c.PitF, &c.ProbeSerial,
		&c.Source, &c.Status, &c.Notes, &started, &wrapped, &reached, &ended, &initial, &analysis, &c.Carryover, &c.SkipLearning, &c.ThicknessIn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.StartedAt = fromMS(started)
	c.WrappedAt, c.TargetReachedAt, c.EndedAt = fromNullMS(wrapped), fromNullMS(reached), fromNullMS(ended)
	c.InitialEstimateS = nullFloat(initial)
	if analysis.Valid && analysis.String != "" {
		var a estimator.CookAnalysis
		if json.Unmarshal([]byte(analysis.String), &a) == nil {
			c.Analysis = &a
		}
	}
	return &c, nil
}

// CreateCook inserts a new active cook. Only one cook may be active.
func (s *Store) CreateCook(ctx context.Context, c *Cook) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO cooks
		(name, meat, weight_lb, target_f, pit_f, probe_serial, source, status, notes, started_at, initial_estimate_s, carryover, thickness_in)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'active', ?, ?, ?, ?, ?)`,
		c.Name, c.Meat, c.WeightLb, c.TargetF, c.PitF, c.ProbeSerial, c.Source, c.Notes, ms(c.StartedAt), c.InitialEstimateS, c.Carryover, c.ThicknessIn)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrCookActive
		}
		return err
	}
	c.ID, err = res.LastInsertId()
	c.Status = StatusActive
	return err
}

// ActiveCook returns the active cook, or ErrNotFound.
func (s *Store) ActiveCook(ctx context.Context) (*Cook, error) {
	return scanCook(s.db.QueryRowContext(ctx, `SELECT `+cookCols+` FROM cooks WHERE status = 'active'`))
}

// GetCook returns a cook by id.
func (s *Store) GetCook(ctx context.Context, id int64) (*Cook, error) {
	return scanCook(s.db.QueryRowContext(ctx, `SELECT `+cookCols+` FROM cooks WHERE id = ?`, id))
}

// ListCooks returns non-active cooks, newest first.
func (s *Store) ListCooks(ctx context.Context, limit int) ([]Cook, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+cookCols+` FROM cooks WHERE status != 'active' ORDER BY started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cook
	for rows.Next() {
		c, err := scanCook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// UpdateCook writes the mutable fields of a cook.
func (s *Store) UpdateCook(ctx context.Context, c *Cook) error {
	_, err := s.db.ExecContext(ctx, `UPDATE cooks SET name = ?, notes = ?, probe_serial = ?, status = ?,
		wrapped_at = ?, target_reached_at = ?, ended_at = ?, analysis_json = ?, carryover = ?, thickness_in = ? WHERE id = ?`,
		c.Name, c.Notes, c.ProbeSerial, c.Status, msPtr(c.WrappedAt), msPtr(c.TargetReachedAt),
		msPtr(c.EndedAt), analysisJSON(c), c.Carryover, c.ThicknessIn, c.ID)
	return err
}

// analysisJSON is the analysis as stored, NULL if there is none. One that
// can't be encoded is left out too: it is made again from the readings, and
// must not stop a cook from being finished.
func analysisJSON(c *Cook) any {
	if c.Analysis == nil {
		return nil
	}
	b, err := json.Marshal(c.Analysis)
	if err != nil {
		return nil
	}
	return string(b)
}

// ImportedCook is a whole cook to add at once (see ImportCook).
type ImportedCook struct {
	Cook        Cook
	Readings    []Reading
	Predictions []Prediction
	Spritzes    []time.Time
}

// ImportCook adds a finished cook with all its data in one transaction, so
// thousands of readings go in quickly and a failed import leaves nothing
// behind. An "active" cook is stored as completed (only the live cook may
// be active). It sets c.Cook.ID.
func (s *Store) ImportCook(ctx context.Context, ic *ImportedCook) error {
	c := &ic.Cook
	if c.Status != StatusDiscarded {
		c.Status = StatusCompleted
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO cooks
		(name, meat, weight_lb, target_f, pit_f, probe_serial, source, status, notes, started_at,
		 wrapped_at, target_reached_at, ended_at, initial_estimate_s, carryover, skip_learning, thickness_in, analysis_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Name, c.Meat, c.WeightLb, c.TargetF, c.PitF, c.ProbeSerial, c.Source, c.Status, c.Notes, ms(c.StartedAt),
		msPtr(c.WrappedAt), msPtr(c.TargetReachedAt), msPtr(c.EndedAt), c.InitialEstimateS, c.Carryover, c.SkipLearning, c.ThicknessIn, analysisJSON(c))
	if err != nil {
		return err
	}
	if c.ID, err = res.LastInsertId(); err != nil {
		return err
	}
	for _, r := range ic.Readings {
		if err := addReading(ctx, tx, c.ID, r); err != nil {
			return err
		}
	}
	for _, p := range ic.Predictions {
		if err := addPrediction(ctx, tx, c.ID, p); err != nil {
			return err
		}
	}
	for _, t := range ic.Spritzes {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cook_events (cook_id, ts, kind) VALUES (?, ?, ?)`, c.ID, ms(t), EventSpritz); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FindCook returns the cook of this meat that started at this moment (to the
// millisecond), or ErrNotFound: used to spot a cook imported twice.
func (s *Store) FindCook(ctx context.Context, meat string, startedAt time.Time) (*Cook, error) {
	return scanCook(s.db.QueryRowContext(ctx, `SELECT `+cookCols+` FROM cooks WHERE meat = ? AND started_at = ?`, meat, ms(startedAt)))
}

// DeleteCook removes a cook and its data.
func (s *Store) DeleteCook(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM cooks WHERE id = ?`, id)
	return err
}

// LearnableCooks returns completed cooks of a meat type that reached their
// target, newest first.
func (s *Store) LearnableCooks(ctx context.Context, meat string, includeSim bool) ([]Cook, error) {
	q := `SELECT ` + cookCols + ` FROM cooks WHERE status = 'completed' AND meat = ? AND target_reached_at IS NOT NULL AND skip_learning = 0`
	if !includeSim {
		q += ` AND source != 'sim'`
	}
	q += ` ORDER BY started_at DESC LIMIT 200`
	rows, err := s.db.QueryContext(ctx, q, meat)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cook
	for rows.Next() {
		c, err := scanCook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Readings

// Reading is one stored data point of a cook.
type Reading struct {
	T         time.Time `json:"t"`
	PitF      *float64  `json:"pit_f"`
	CoreF     *float64  `json:"core_f"`
	SurfaceF  *float64  `json:"surface_f"`
	AmbientF  *float64  `json:"ambient_f"`
	SetpointF *float64  `json:"setpoint_f"`
	FanPct    *float64  `json:"fan_pct"`
	LidOpen   bool      `json:"lid_open"`
	// Probes holds each probe's core temperature when the cook uses more
	// than one probe in the meat (serial -> F); CoreF is then the coldest.
	Probes map[string]float64 `json:"probes,omitempty"`
}

// execer is a database or a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// AddReading stores a data point.
func (s *Store) AddReading(ctx context.Context, cookID int64, r Reading) error {
	return addReading(ctx, s.db, cookID, r)
}

func addReading(ctx context.Context, db execer, cookID int64, r Reading) error {
	var probes any // NULL unless several probes
	if len(r.Probes) > 0 {
		b, err := json.Marshal(r.Probes)
		if err != nil {
			return err
		}
		probes = string(b)
	}
	_, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO readings
		(cook_id, ts, pit_f, core_f, surface_f, ambient_f, setpoint_f, fan_pct, lid_open, probes_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cookID, ms(r.T), r.PitF, r.CoreF, r.SurfaceF, r.AmbientF, r.SetpointF, r.FanPct, r.LidOpen, probes)
	return err
}

// Readings returns all data points of a cook in time order.
func (s *Store) Readings(ctx context.Context, cookID int64) ([]Reading, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ts, pit_f, core_f, surface_f, ambient_f, setpoint_f, fan_pct, lid_open, probes_json
		FROM readings WHERE cook_id = ? ORDER BY ts`, cookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reading
	for rows.Next() {
		var r Reading
		var ts int64
		var pit, core, surf, amb, sp, fan sql.NullFloat64
		var probes sql.NullString
		if err := rows.Scan(&ts, &pit, &core, &surf, &amb, &sp, &fan, &r.LidOpen, &probes); err != nil {
			return nil, err
		}
		if probes.Valid && probes.String != "" {
			if err := json.Unmarshal([]byte(probes.String), &r.Probes); err != nil {
				return nil, fmt.Errorf("reading %d probes: %w", ts, err)
			}
		}
		r.T = fromMS(ts)
		r.PitF, r.CoreF, r.SurfaceF, r.AmbientF = nullFloat(pit), nullFloat(core), nullFloat(surf), nullFloat(amb)
		r.SetpointF, r.FanPct = nullFloat(sp), nullFloat(fan)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Samples converts readings to estimator samples.
func Samples(rs []Reading) []estimator.Sample {
	out := make([]estimator.Sample, 0, len(rs))
	for _, r := range rs {
		if r.CoreF == nil {
			continue
		}
		s := estimator.Sample{T: r.T, CoreF: *r.CoreF, LidOpen: r.LidOpen}
		if r.PitF != nil {
			s.PitF = *r.PitF
		}
		if r.AmbientF != nil {
			s.AmbientF = *r.AmbientF
		}
		if r.SetpointF != nil {
			s.SetF = *r.SetpointF
		}
		out = append(out, s)
	}
	return out
}

// ---------------------------------------------------------------------------
// Predictions

// Prediction is a snapshot of both predictions, taken once a minute: mise's
// estimate (as shown, and its uncorrected model) and, recorded separately,
// the Combustion probe's own prediction with the temperature it counts down
// to. Used to compare the two and to learn mise's self-correction.
type Prediction struct {
	T                time.Time `json:"t"`
	CoreF            float64   `json:"core_f"`
	Progress         float64   `json:"progress"`
	Phase            string    `json:"phase"`
	RemainingS       float64   `json:"remaining_s"`
	P10S             float64   `json:"p10_s"`
	P90S             float64   `json:"p90_s"`
	ModelRemainingS  float64   `json:"model_remaining_s"`
	DeviceRemainingS *float64  `json:"device_remaining_s,omitempty"`
	DeviceSetPointF  *float64  `json:"device_set_point_f,omitempty"`
	DeviceState      string    `json:"device_state,omitempty"`
}

// AddPrediction stores an estimate snapshot.
func (s *Store) AddPrediction(ctx context.Context, cookID int64, p Prediction) error {
	return addPrediction(ctx, s.db, cookID, p)
}

func addPrediction(ctx context.Context, db execer, cookID int64, p Prediction) error {
	var state any
	if p.DeviceState != "" {
		state = p.DeviceState
	}
	_, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO predictions
		(cook_id, ts, core_f, progress, phase, remaining_s, p10_s, p90_s, model_remaining_s,
		 device_remaining_s, device_set_point_f, device_state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		cookID, ms(p.T), p.CoreF, p.Progress, p.Phase, p.RemainingS, p.P10S, p.P90S, p.ModelRemainingS,
		p.DeviceRemainingS, p.DeviceSetPointF, state)
	return err
}

// Predictions returns a cook's estimate snapshots in time order.
func (s *Store) Predictions(ctx context.Context, cookID int64) ([]Prediction, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ts, core_f, progress, phase, remaining_s, p10_s, p90_s, model_remaining_s,
		device_remaining_s, device_set_point_f, device_state
		FROM predictions WHERE cook_id = ? ORDER BY ts`, cookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Prediction
	for rows.Next() {
		var p Prediction
		var ts int64
		var dev, sp sql.NullFloat64
		var state sql.NullString
		if err := rows.Scan(&ts, &p.CoreF, &p.Progress, &p.Phase, &p.RemainingS, &p.P10S, &p.P90S, &p.ModelRemainingS,
			&dev, &sp, &state); err != nil {
			return nil, err
		}
		p.T = fromMS(ts)
		p.DeviceRemainingS = nullFloat(dev)
		p.DeviceSetPointF = nullFloat(sp)
		p.DeviceState = state.String
		out = append(out, p)
	}
	return out, rows.Err()
}

// Records converts stored snapshots for the estimator (scoring, learning).
func Records(ps []Prediction) []estimator.PredictionRecord {
	out := make([]estimator.PredictionRecord, len(ps))
	for i, p := range ps {
		out[i] = estimator.PredictionRecord{
			T: p.T, Phase: p.Phase, Progress: p.Progress, CoreF: p.CoreF,
			RemainingS: p.RemainingS, ModelRemainingS: p.ModelRemainingS,
			DeviceRemainingS: p.DeviceRemainingS, DeviceSetPointF: p.DeviceSetPointF,
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Model parameters

// ModelParams returns the learned parameters for every meat type that has
// them.
func (s *Store) ModelParams(ctx context.Context) (map[string]estimator.Params, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT meat, params_json FROM model_params`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]estimator.Params{}
	for rows.Next() {
		var meat, js string
		if err := rows.Scan(&meat, &js); err != nil {
			return nil, err
		}
		var p estimator.Params
		if err := json.Unmarshal([]byte(js), &p); err != nil {
			continue
		}
		out[meat] = p
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Cook events (spritzes)

// EventSpritz marks the meat being spritzed or mopped.
const EventSpritz = "spritz"

// AddEvent records an event during a cook.
func (s *Store) AddEvent(ctx context.Context, cookID int64, kind string, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO cook_events (cook_id, ts, kind) VALUES (?, ?, ?)`, cookID, ms(t), kind)
	return err
}

// DeleteEvent removes one event.
func (s *Store) DeleteEvent(ctx context.Context, cookID int64, kind string, t time.Time) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM cook_events WHERE cook_id = ? AND kind = ? AND ts = ?`, cookID, kind, ms(t))
	return err
}

// Events returns a cook's events of one kind in time order.
func (s *Store) Events(ctx context.Context, cookID int64, kind string) ([]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ts FROM cook_events WHERE cook_id = ? AND kind = ? ORDER BY ts`, cookID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return nil, err
		}
		out = append(out, fromMS(ts))
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Meat-type factors (learning shared across cuts)

// AnimalFactors returns the learned factors per meat type.
func (s *Store) AnimalFactors(ctx context.Context) (map[string]estimator.AnimalFactors, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT animal, factors_json FROM animal_factors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]estimator.AnimalFactors{}
	for rows.Next() {
		var animal, js string
		if err := rows.Scan(&animal, &js); err != nil {
			return nil, err
		}
		var af estimator.AnimalFactors
		if json.Unmarshal([]byte(js), &af) == nil {
			out[animal] = af
		}
	}
	return out, rows.Err()
}

// SaveModel atomically stores a meat type's shared factors, its cuts'
// learned parameters, and removes parameters for cuts with no cooks left.
func (s *Store) SaveModel(ctx context.Context, animal string, af estimator.AnimalFactors, cuts map[string]estimator.Params, drop []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	b, err := json.Marshal(af)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO animal_factors (animal, factors_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(animal) DO UPDATE SET factors_json = excluded.factors_json, updated_at = excluded.updated_at`,
		animal, string(b), now); err != nil {
		return err
	}
	for cut, p := range cuts {
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO model_params (meat, params_json, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(meat) DO UPDATE SET params_json = excluded.params_json, updated_at = excluded.updated_at`,
			cut, string(b), now); err != nil {
			return err
		}
	}
	for _, cut := range drop {
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_params WHERE meat = ?`, cut); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Correction returns the saved correction model, nil if there is none.
func (s *Store) Correction(ctx context.Context) (*estimator.Correction, error) {
	var js string
	err := s.db.QueryRowContext(ctx, `SELECT model_json FROM correction_model WHERE id = 1`).Scan(&js)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c estimator.Correction
	if json.Unmarshal([]byte(js), &c) != nil {
		return nil, nil // unreadable: retraining replaces it
	}
	return &c, nil
}

// SaveCorrection stores the correction model.
func (s *Store) SaveCorrection(ctx context.Context, c estimator.Correction) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO correction_model (id, model_json, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET model_json = excluded.model_json, updated_at = excluded.updated_at`,
		string(b), time.Now().UnixMilli())
	return err
}

// LearnableCooksIn returns learnable cooks for any of the given meat types,
// newest first.
func (s *Store) LearnableCooksIn(ctx context.Context, meats []string, includeSim bool) ([]Cook, error) {
	var out []Cook
	for _, m := range meats {
		cs, err := s.LearnableCooks(ctx, m, includeSim)
		if err != nil {
			return nil, err
		}
		out = append(out, cs...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	return out, nil
}
