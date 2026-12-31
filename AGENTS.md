# AGENTS.md

Guide for coding agents working in this repo. Read README.md for what the app
does for users; this file covers what you need in order to change it safely.

## What this is

`mise` is a single-binary Go web app. It is a live barbecue dashboard that
shows pit temp, meat temp and fan speed from Combustion Inc. devices. It
estimates time remaining and the done time, and it learns from past cooks
stored in SQLite. The UI is one static page served by the binary, with no
frontend build step.

## Commands

```sh
make test        # go vet ./... && go test ./...   (run before finishing any change)
make sim         # run with simulated devices at 60x -> http://localhost:8080
make run         # run against real devices over Bluetooth (needs BLE hardware)
make build       # bin/mise
make windows     # bin/mise.exe, for people who double-click it
make docker      # image (distroless, CGO_ENABLED=0, MISE_SOURCE=none)
gofmt -l .       # must print nothing
```

Fast manual testing: `MISE_SOURCE=sim MISE_SIM_SPEED=600 MISE_DB=/tmp/x.db go run ./cmd/mise`.
Add `MISE_LEARN_FROM_SIM=true` when you want simulated cooks to train the model
(they are excluded by default).

Pushing a `v*` tag publishes a public release with `mise.exe`
(`.github/workflows/release.yml`). Only do that when the user asks for a release.

## Layout

| Path | Responsibility |
|---|---|
| `cmd/mise/main.go` | Entry point, env config, subcommands `serve` (default), `bridge` (BLE on one machine → POST to a server elsewhere), `health`, `calibrate`, `retrain` (`retrain.go`: `Manager.RetrainAll` from the CLI; there is no retrain button or endpoint, and a running server only picks it up on restart), `import` (`import.go`: loads exported cooks via `store.ImportCook`, one transaction each; `-learn` clears `skip_learning`) |
| `internal/cookcsv/` | The cook export format: `Write` (the dashboard's Export, `GET /api/cooks/{id}/export.csv`) and `Read` (`mise import`). Header block, then one row per reading. Bump `Version` when columns change; `Read` must keep reading older versions. Serials are replaced by `probe-N` |
| `internal/combustion/` | Pure decoders for the Combustion BLE protocol: probe adverts, MeatNet node UART framing (CA FE sync, CRC-16-CCITT), Probe Status 0x45, Engine Status 0x70, Gauge adverts and Gauge Status 0x60. No I/O. Has tests. |
| `internal/telemetry/` | `Reading`, the device-neutral sample in °F that everything downstream uses |
| `cmd/mise/desktop*.go` | mise on Windows when double-clicked: opens the browser, explains errors in plain words, keeps the window open. `desktop_windows.go` has the Windows calls and `desktop_other.go` the stubs. |
| `internal/source/` | Where readings come from. `ble.go` (tinygo bluetooth: scan adverts, connect to a node, subscribe to UART), `sim.go` (a physical simulator with PI fan control, stall, and spritzes, which are the only lid openings: 1-2 min each), `source.go` (interfaces) |
| `internal/store/` | SQLite via `modernc.org/sqlite` (pure Go). Migrations embedded from `migrations/NNN_*.sql` and applied in order. Tables: cooks, readings, predictions, model_params, cook_events, animal_factors. `cooks.skip_learning` (set only on import) keeps a cook out of `LearnableCooks` |
| `internal/estimator/` | The prediction model. No I/O; deterministic (seeded Monte Carlo). See below. |
| `internal/cook/manager.go` | Glue: owns live state and the active cook, ingests readings, runs the estimator, persists, retrains, and fans out SSE updates |
| `internal/web/` | HTTP routes (`server.go`) and the embedded UI (`static/index.html`, `app.css`, `app.js`, vanilla JS + SVG charts) |

Data flow: `source` → `telemetry.Reading` → `cook.Manager.Ingest` → store +
`estimator.Run` → SSE `/api/events` → `app.js`.

## The estimator (most changes land here)

- `meats.go`: the presets. Each **cut** (`Preset.ID`, e.g. `beef_plate_ribs`)
  belongs to an **animal** / meat type (`Preset.Animal`, e.g. `beef`). A preset
  holds the target, its stall band, its weight exponent α and its k. Cuts with
  `calibHours` have k solved at `init()` so that `Plan` hits a reference cook
  time. If you change the physics, the calibration follows automatically; check
  that `TestPlanIsRealistic` still passes.
- `estimator.go`: `Run(Input) Estimate` is the live estimate. It is Newton
  heating with a temperature-dependent τ (γ), a plateau stall, a two-pass ridge
  fit (`fitAndDetect`) and Monte Carlo P10/P50/P90. It never takes the
  Combustion probe's prediction (there is no input for it; keep it that way:
  the user wants the two separate). The learned per-phase `Params.Calib`
  multiplies the result; `ModelRemainingS` is the uncorrected figure that
  learning scores. `Plan` is the pre-cook estimate.
  `tauMods` divides the wrap (0.92) and the learned `PostStallFactor` out
  inside `fitTheta`, so the fitted k is baseline (unwrapped, pre-stall)
  heating. `disturbed()` drops fit pairs spanning a lid flag or pit dip.
  After the stall γ no longer applies: τ follows `postTauScale`, linear around
  the middle of the post-stall range with the learned `PostStallSlope` (0 =
  constant, negative = speeds up; `measurePostSlope` in `learn.go`).
  After a detected stall end, `livePostStall` refits the post-stall factor
  from the readings since then (30-min half-life, shrunk to the learned one).
  `recentPit` (pit forecast without an Engine) skips `pitDips`: lid openings
  that dropped the pit 30F+ below the last 5 minutes, until it recovers.
  `pitdip_test.go` covers both.
  An active stall's remainder is the truncated-lognormal `stallLeft`.
  `settle` holds the start-of-cook plan until 30-50% of the way to done.
  `Steady` (applied by the manager, state in `Manager.shown/shownAt`) eases
  the shown finish time; `ModelRemainingS` stays raw. Calibration tests call
  `Run` directly, so they score the unsteadied estimate.
  The core's climb during the stall (`Params.StallClimbF`, learned) is part of
  the stall: heating resumes from onset + climb. With an Engine the pit
  forecast is the set point plus `pitOffset`, how far off it the pit runs.
- `exposed.go`: `Run` first drops core readings that can't be the meat's
  (`notMeat`: probe pulled, slipped, or exposed as the meat shrinks). While
  there is no good reading, `carryOn` counts down from the last one and sets
  `Estimate.CheckProbe`; the cook is never marked done from such readings.
  The manager also stores no core for a probe that reports `not_inserted`
  mid-cook. `Analyze` drops the same readings.
- Thickness (`Profile.ThicknessIn`, column `thickness_in`, 0 = not measured) is
  used only for cuts whose preset sets `ThicknessIn` (steak, both ribeyes,
  salmon). The user decided against it for roasts, ribs and poultry: simulated
  cooks gained next to nothing. `ThicknessFactor` scales τ, and `kFor` divides
  it back out of what is learned. Bone-in is a separate cut, not a field.
- `correct.go`: the correction model, a ridge regression over every cut
  (`TrainCorrection`) on replays of the latest cooks, each with parameters
  learned from the others (`ParamsFrom`). It is applied after `Calib`, before
  `settle`, and only when `Correction.On`: at least 12 cooks, and a clear win
  in leave-one-cook-out scoring. Keep that gate: forced on, it made some
  simulated histories worse. Change the features or their scaling and
  `CorrectionVersion` must go up. Never feed it the Combustion prediction.
  Stored in `correction_model`; retrained after every finish, delete or
  thickness edit, by `mise retrain`, and at startup when none is saved.
- `accuracy.go`: `ScoreCook` compares mise's and the probe's recorded
  predictions with the real finish, by phase. The web layer adds it to
  `/api/cooks` as `accuracy`. `learnCalibration` (called from `Learn`) turns
  mise's own past errors into `Params.Calib`. The manager records the probe's
  prediction (`DeviceView`, state key `combustion`) in every prediction row,
  with its set point (migration 005).
- `carryover.go`: pull temperature from `Preset.CarryoverC` (every preset has one),
  used only when `Profile.Carryover` is set (the cook's `carryover` column,
  toggled by `Manager.SetCarryover`). Then `Profile.TargetF` is the *final* (rested) temperature; `Plan` and `Run`
  replace it with the pull temperature (`PullTemp`) before estimating, so
  ETA, progress and `PhaseDone` all refer to the pull. `detectRest` finds the
  pull from the probe ambient (`Sample.AmbientF`) dropping and staying down;
  then `Run` returns `PhaseResting`. `Analyze` measures C from a peaked rest.
  If the ambient recovers within 20 minutes (`backOnHeat`: lifted off to wrap,
  lid left open) it was not the pull; the manager then clears the
  `TargetReachedAt` it had set (`Manager.reachedByPull`).
- `spritz.go`: spritz handling. Logged spritz dips are bridged with a straight
  line (`bridgeDips`) so they don't look like a stall or a wrap. The time a
  spritz costs is deliberately left in the fit and the learned params; a
  separate spritz forecast tested worse (see `TestSpritzLogging`).
- `learn.go`: `Analyze` turns a finished cook into a `CookAnalysis`. `Learn`
  shrinks a cut's params toward a prior. `LearnAnimal` learns factors shared by
  every cut of an animal. `PriorFor(preset, factors)` is the starting point for
  a cut with no cooks of its own. Bump `AnalysisVersion` when `Analyze`
  measures something new: the manager redoes older stored analyses.
  `Analyze` fits heating only up to `TargetReachedAt` (the pull).
- Tests build synthetic cooks with known hidden parameters (`synthCook`,
  `synthCookSpritz`) and assert that the model recovers them. When you change
  model behaviour, add or adjust a test of that kind instead of loosening
  bounds silently. If you must widen a bound, say so in your summary.
  `conduction_test.go` scores the model on a different physics (1D slab
  conduction with an evaporating surface), so it is not graded on its own
  assumptions; `replay_test.go` replays a real Combustion CSV (env-gated);
  `carryover_test.go` checks the carryover proportionality against a
  conduction rest. `mise calibrate` (cmd/mise/calibrate.go) reports how
  stored predictions did on real finished cooks.

Units: temps are °F everywhere above `combustion/` (which decodes °C).

Multiple probes: a cook's `probe_serial` is a comma-separated list (empty =
any probe). `cook.Manager.inUseLocked` returns the cook's fresh, inserted
probes, coldest first; the coldest drives the estimate and the stored
`core_f`. Each reading keeps per-probe temps in `probes_json` when the cook
has more than one probe. A probe that reports being in meat mid-cook joins
the cook (`joinCookLocked`), until the cook reaches its target. Per-sensor low/high/average for the sensor
panel live in `liveProbe.Stats`, reset at cook start (`State.Details`). Pit priority (`currentLocked`): Engine control temp, then the mean of live
Gauges (`liveGaugesLocked`: fresh, sensor present, not overheating), then the
mean probe ambient. Gauges are decoded in `combustion/gauge.go`. Keep the
single-probe UI unchanged: the multi-probe parts render only when
`current.probes` or a reading's `probes` has more than one entry.
The chart's estimated-finish-time line (right clock axis) comes from the stored predictions (one a minute):
`Manager.Predictions()`, `GET /api/predictions`, SSE `prediction`. Every series
toggles from its legend button (`.lg[data-series]`; hidden ones are kept in
localStorage `mise.hidden`). `docs/screenshot-*.png` (the README's picture)
is a replay of a real cook with a simulated Engine and simulated past cooks. The fan chart takes the temperature
chart's horizontal padding so their time axes line up.
Durations in `Params` and `Estimate` are minutes unless the field name ends in
`S` (seconds).

## Conventions and gotchas

- **Schema changes**: add a new `internal/store/migrations/00N_name.sql`. Never
  edit a migration that has shipped; user databases have already applied it.
- **Persistence**: user data lives in `data/mise.db` (Docker bind-mounts
  `./data:/data`). Don't change the journal mode or the default DB path without
  a migration story. Never commit `*.db`.
- **Windows**: `doubleClicked` (no arguments, alone in its console) picks
  `runDesktop`; from a terminal mise behaves as on any other system.
  `keepAwake` runs either way, only while a cook is on. Nothing here can be
  run on a Mac: check with `GOOS=windows CGO_ENABLED=0 go vet ./...`, and say
  so if it hasn't been tried on a real PC.
- **CGO**: the server must build with `CGO_ENABLED=0` (Docker). BLE on macOS
  needs cgo (CoreBluetooth); that is fine for `run`/`bridge`, but don't import
  `source/ble.go` code paths into anything the Docker build needs to link with
  cgo.
- **Concurrency**: `cook.Manager` guards its state with `m.mu`. Estimator calls
  happen under the lock, so keep them fast (one Run is a few ms).
- **UI**: no framework and no bundler. It uses the dataviz palette: meat = blue
  (slot 1), pit = orange (slot 2), fan = aqua (slot 3), with dark and light modes
  via `prefers-color-scheme`. Every chart has a crosshair tooltip and a table
  view. A global `[hidden]{display:none!important}` exists on purpose.
- **Domain context**: the owner cooks on a kamado, spritzes with apple cider
  vinegar and usually does not wrap. Spritzes cool the meat surface but barely
  move pit temp. Don't treat a spritz dip as a wrap or a stall.
- **Errors → HTTP status**: in `cook`, return `invalid(...)` for bad input and
  `conflict(...)` for "wrong state" (both match `cook.ErrInvalid` /
  `cook.ErrConflict` with `errors.Is`); a missing cook is `store.ErrNotFound`.
  `web.fail` maps these to 400 / 409 / 404, anything else to 500. JSON lists
  are `[]`, never `null`.
- **Bluetooth**: `BLE.Run` never gives up. `enable` retries, and `watchScan`
  restarts a scan that has heard nothing for a minute (macOS scans die silently
  when Bluetooth goes off and on). Stop or start the scan only while holding
  `scanMu`. `ble_test.go` drives it with a fake adapter.
- **Event stream**: a client too slow for a `point` or `prediction` is cut off,
  and the browser reconnects and reloads. The page redraws its charts on new
  data or when `chartKey` changes, not on every `state`: add anything new the
  charts take from the state to `chartKey`.
- **Shutdown**: `serve` cancels its workers and waits for them before the
  database closes; `web.Server.Close` ends `/api/events` streams. Keep new
  goroutines on that `WaitGroup`.
- `MISE_PASSWORD` enables basic auth for everything except `/healthz` and
  `/api/ingest` (the bridge uses `MISE_INGEST_TOKEN` as a bearer token).

## Before you finish

1. `gofmt -l .` is empty, and `go vet ./...` and `go test ./...` pass.
2. For UI changes, run `make sim` and look at the page in both light and dark.
3. Update README.md if you changed behaviour, config or the API.
