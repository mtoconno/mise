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
make docker      # image (distroless, CGO_ENABLED=0, MISE_SOURCE=none)
gofmt -l .       # must print nothing
```

Fast manual testing: `MISE_SOURCE=sim MISE_SIM_SPEED=600 MISE_DB=/tmp/x.db go run ./cmd/mise`.
Add `MISE_LEARN_FROM_SIM=true` when you want simulated cooks to train the model
(they are excluded by default).

## Layout

| Path | Responsibility |
|---|---|
| `cmd/mise/main.go` | Entry point, env config, subcommands `serve` (default), `bridge` (BLE on one machine → POST to a server elsewhere), `health` |
| `internal/combustion/` | Pure decoders for the Combustion BLE protocol: probe adverts, MeatNet node UART framing (CA FE sync, CRC-16-CCITT), Probe Status 0x45, Engine Status 0x70, Gauge adverts and Gauge Status 0x60. No I/O. Has tests. |
| `internal/telemetry/` | `Reading`, the device-neutral sample in °F that everything downstream uses |
| `internal/source/` | Where readings come from. `ble.go` (tinygo bluetooth: scan adverts, connect to a node, subscribe to UART), `sim.go` (a physical simulator with PI fan control, stall, lid opens and spritzes), `source.go` (interfaces) |
| `internal/store/` | SQLite via `modernc.org/sqlite` (pure Go). Migrations embedded from `migrations/NNN_*.sql` and applied in order. Tables: cooks, readings, predictions, model_params, cook_events, animal_factors |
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
  fit (`fitAndDetect`) and Monte Carlo P10/P50/P90. It blends in the probe's own
  prediction only after the stall. `Plan` is the pre-cook estimate.
- `spritz.go`: spritz handling. Logged spritz dips are bridged with a straight
  line (`bridgeDips`) so they don't look like a stall or a wrap. The time a
  spritz costs is deliberately left in the fit and the learned params; a
  separate spritz forecast tested worse (see `TestSpritzLogging`).
- `learn.go`: `Analyze` turns a finished cook into a `CookAnalysis`. `Learn`
  shrinks a cut's params toward a prior. `LearnAnimal` learns factors shared by
  every cut of an animal. `PriorFor(preset, factors)` is the starting point for
  a cut with no cooks of its own.
- Tests build synthetic cooks with known hidden parameters (`synthCook`,
  `synthCookSpritz`) and assert that the model recovers them. When you change
  model behaviour, add or adjust a test of that kind instead of loosening
  bounds silently. If you must widen a bound, say so in your summary.

Units: temps are °F everywhere above `combustion/` (which decodes °C).

Multiple probes: a cook's `probe_serial` is a comma-separated list (empty =
any probe). `cook.Manager.inUseLocked` returns the cook's fresh, inserted
probes, coldest first; the coldest drives the estimate and the stored
`core_f`. Each reading keeps per-probe temps in `probes_json` when the cook
has more than one probe. A probe that reports being in meat mid-cook joins
the cook (`joinCookLocked`). Per-sensor low/high/average for the sensor
panel live in `liveProbe.Stats`, reset at cook start (`State.Details`). Pit priority (`currentLocked`): Engine control temp, then the mean of live
Gauges (`liveGaugesLocked`: fresh, sensor present, not overheating), then the
mean probe ambient. Gauges are decoded in `combustion/gauge.go`. Keep the
single-probe UI unchanged: the multi-probe parts render only when
`current.probes` or a reading's `probes` has more than one entry.
Durations in `Params` and `Estimate` are minutes unless the field name ends in
`S` (seconds).

## Conventions and gotchas

- **Schema changes**: add a new `internal/store/migrations/00N_name.sql`. Never
  edit a migration that has shipped; user databases have already applied it.
- **Persistence**: user data lives in `data/mise.db` (Docker bind-mounts
  `./data:/data`). Don't change the journal mode or the default DB path without
  a migration story. Never commit `*.db`.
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
- **Shutdown**: `serve` cancels its workers and waits for them before the
  database closes; `web.Server.Close` ends `/api/events` streams. Keep new
  goroutines on that `WaitGroup`.
- `MISE_PASSWORD` enables basic auth for everything except `/healthz` and
  `/api/ingest` (the bridge uses `MISE_INGEST_TOKEN` as a bearer token).

## Before you finish

1. `gofmt -l .` is empty, and `go vet ./...` and `go test ./...` pass.
2. For UI changes, run `make sim` and look at the page in both light and dark.
3. Update README.md if you changed behaviour, config or the API.
