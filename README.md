# mise

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshot-dark.png">
  <img alt="The mise dashboard partway through a beef plate rib cook: pit at 251°F, meat at 189°F, fan at 17%, and 1h 3m remaining just after the stall. The chart shows the pit, meat and fan traces, plus how the mise and Combustion done-time estimates moved during the cook. Below, a table of four past cooks lists each one's time to target and how far off the plan, mise and Combustion were." src="docs/screenshot-light.png">
</picture>

<sub>A real plate rib cook, replayed. The Engine (set point and fan) and the past cooks are simulated.</sub>

A single-page barbecue dashboard for [Combustion Inc.](https://combustion.inc) thermometers. It shows live pit temperature, meat temperature and fan speed. It also estimates how long the cook has left and when it will be done, and it gets more accurate with every cook you finish.

- **Live readings** from the Predictive Probe, plus fan speed from the Combustion Engine, over Bluetooth LE.
- **Cook-time estimate**, with a likely range, the stall detected as it happens, and a finish time. The chart can show how the estimated finish time has moved over the cook (**Est. done**, on a right-hand clock axis: flat means steady). Click any item in the chart's legend (Meat, Pit, Set point, Target, Est. done, Combustion, Spritz, ...) to hide or show that line; the scale follows the lines that are on, and the choice is remembered.
- **Carryover** (turn on the switch on the **Carryover** card, under the current cook): the target becomes where the meat should end up after resting, and mise tells you the temperature to pull it at.
- **History** of every cook in a local SQLite file. Each finished cook retrains the model for that meat. **Export** saves any cook as a CSV file you can share.

## Quick start

On Windows, [download mise.exe](#windows) instead. Otherwise you need Go 1.27+ (`brew install go`).

```sh
make sim     # simulated pit and probe at 60x speed: a 12-hour cook takes 12 minutes
make run     # the real thing: reads your Combustion devices over Bluetooth
```

Open <http://localhost:8080>, pick the meat, weight and pit temperature, and press **Start cook**. For steaks, ribeyes (boneless and bone-in are separate cuts) and salmon you can also enter the thickness, 0.5 to 2.5 in, measured at the thickest part without the bone. It is optional, and you can add it during the cook. When the meat hits its target, press **Finish cook** to save it and retrain the model.

On macOS the first `make run` asks for Bluetooth permission for your terminal app (System Settings → Privacy & Security → Bluetooth). If you see a "can't use Bluetooth yet" error, turn Bluetooth on or grant the permission. mise keeps trying, though macOS may ask you to reopen the terminal app after you grant it. If Bluetooth drops out during a cook, mise picks it up again within about a minute of it coming back.

## Windows

On Windows mise is one file, with nothing to install: **[download mise.exe](https://github.com/mtoconno/mise/releases/latest/download/mise.exe)**. It has not been tried on a real Windows PC yet, so please [report any problems](https://github.com/mtoconno/mise/issues).

1. Put `mise.exe` in a folder of its own, such as `Documents\mise`. Your cooks are saved beside it, in a `data` folder.
2. Turn on Bluetooth, and keep the PC within Bluetooth range of the thermometer.
3. Double-click `mise.exe`. If Windows says it protected your PC, that is because the file isn't signed: click **More info**, then **Run anyway**.
4. If Windows asks about network access, allow **private networks** to open the dashboard from your phone too. Otherwise click **Cancel**; mise still works on this PC.
5. The dashboard opens in your browser. Leave the black mise window open while you cook, and close it when you're done.

During a cook, mise keeps the PC from going to sleep by itself. Closing a laptop's lid still puts it to sleep, so leave it open and plugged in. If you close the browser page, double-click `mise.exe` again to bring it back.

## Where the data lives

Everything is stored in one SQLite file, `data/mise.db`, in this folder. Nothing runs in the background: the file just sits on disk between cooks.

- **Running natively** (`make run`): the app writes straight to `data/mise.db`.
- **Running in Docker**: `docker-compose.yml` bind-mounts `./data` into the container at `/data`. The container writes to the same file on your disk, so history survives stopping, rebuilding or deleting the container. It is the same file a native run uses.
- **Backups** are optional, since the file is already on your disk. For a consistent copy while the app is running, `make backup` writes a timestamped copy to `backups/`. When the app is stopped, copying the file works too.

Don't point two running copies of mise (say, a native one and a Docker one) at the same file simultaneously.

## Sharing cooks

**Export** (in Past cooks, or on a past cook's banner) saves one cook as a CSV file: a block describing the cook, then every reading with mise's and the Combustion probe's predictions. It opens in any spreadsheet. Probe serial numbers are left out; your notes are included.

To load cooks someone sent you:

```sh
go run ./cmd/mise import ~/Downloads/mise-2026-12-19-*.csv           # view and compare only
go run ./cmd/mise import -learn ~/Downloads/mise-2026-12-19-*.csv    # ...and let them train your model
```

Imported cooks appear in Past cooks (status **Imported**) with their charts and prediction scores. By default they don't train your model, because someone else's grill, climate and habits can cook very differently from yours. With `-learn` they count like your own cooks, and mise retrains straight away. If the dashboard is running, restart it to use the new model. A cook already in your history (same meat and start time) is skipped unless you pass `-force`. Simulated cooks stay marked as simulated. To change your mind about `-learn`, delete the imported cook and import it again.

## Docker

```sh
make docker-up            # = docker compose up -d --build
open http://localhost:8080
```

The image is a small static binary on distroless (no shell), running as a non-root user. On a **Linux** host the container user (uid 65532) needs write access to the mounted folder: `sudo chown -R 65532:65532 data`. Docker Desktop on macOS handles this for you.

By default the container's port is published on `127.0.0.1` only, so nothing else on your network can reach the dashboard. To open it to your network (another device, or a bridge on a different machine), set `MISE_BIND=0.0.0.0` in `.env` and set `MISE_PASSWORD` as well. A reverse proxy on the same host can reach `127.0.0.1` without this.

Containers on macOS can't reach Bluetooth, so the Docker setup expects readings from a **bridge** (next section). To try the container without hardware, use `MISE_SOURCE=sim docker compose up --build`.

## Hosting on a server, with a Bluetooth bridge

Bluetooth only reaches ~30-50 m, so a server elsewhere can't hear the thermometer. Instead, run the same binary in `bridge` mode on any machine near the grill (your Mac, a Raspberry Pi), and it forwards readings over HTTPS:

```sh
# on the server: in .env next to docker-compose.yml
MISE_INGEST_TOKEN=<long random string>     # e.g. openssl rand -hex 32
MISE_PASSWORD=<dashboard password>          # basic auth for the web UI

# near the grill
go run ./cmd/mise bridge -server https://bbq.example.com -token <same token>
```

The bridge queues readings while the server is unreachable or erroring, and retries. A batch the server rejects outright (wrong token, malformed or far-future readings) is logged and dropped, so one bad reading can't block the rest. Put the server behind HTTPS (Caddy, nginx, a Cloudflare tunnel); the event stream at `/api/events` must not be buffered by the proxy.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `MISE_ADDR` | `:8080` | Listen address |
| `MISE_DB` | `data/mise.db` | SQLite file (created if missing) |
| `MISE_SOURCE` | `ble` (`none` in Docker) | `ble`, `sim`, or `none` (bridge/ingest only) |
| `MISE_BLE_CONNECT` | `true` | Connect to an Engine/MeatNet node for fan speed and the probe's own prediction. With `false`, only temperatures are read, from advertisements |
| `MISE_SIM_SPEED` | `60` | Simulator speed-up |
| `MISE_SIM_PROBES` | `1` | Simulated probes in the meat (2 to try the two-probe view) |
| `MISE_LEARN_FROM_SIM` | `false` | Let simulated cooks train the model |
| `MISE_INGEST_TOKEN` | (unset) | Enables `POST /api/ingest` for bridges |
| `MISE_PASSWORD` | (unset) | Enables HTTP basic auth on the dashboard (any username) |
| `MISE_LOG_LEVEL` | `info` | `debug` for request logs |
| `MISE_BIND` | `127.0.0.1` | Docker Compose only: host address the port is published on. `0.0.0.0` exposes it to your network (set `MISE_PASSWORD`) |

## How the data gets in

There is no cloud API: Combustion devices speak Bluetooth LE ([spec](https://github.com/combustion-inc/combustion-documentation)).

- **Temperatures** are decoded from advertisements, which every probe broadcasts and MeatNet nodes repeat. That needs no connection.
- **Fan speed** exists only in the Engine's *Engine Status* (0x70) message, so mise connects to the Engine (or any MeatNet node) and listens on its UART service. The same connection delivers *Probe Status* (0x45), which includes the probe's own time-to-done prediction.
- **Pit temperature** comes from the first of these that is available:
  1. the Engine's control temperature;
  2. a **Giant Grill Gauge**, from its own advertisement or the Gauge Status (0x60) message a node relays (several Gauges are averaged; one whose sensor is unplugged or overheating is skipped, and the Pit tile says why);
  3. the average of the probes' virtual ambient sensors. These sit near the meat, where evaporation cools the air, so they read lower than the pit; a Gauge is the better source.
- **One probe or several.** One probe is the default. If more than one probe is in the meat (for example, both ends of a brisket), the cook uses every probe that reports being in the meat when it starts, and a probe pushed in later joins it (until the cook reaches its target). The cook follows the **coldest** one: the estimate, the Meat tile's big number and the done check all use it. The tile lists each probe with the sensor it reads as its core (T1–T6 from the tip; the probe picks the coldest point along its length), and the chart draws a line per probe. Probes that report "not inserted" are set aside while another probe is in the meat; if none is, the tile still shows the ones it can hear.
- **Probe sensors.** The expand button in the Meat tile's corner opens a panel with all eight sensors of each probe (T1 at the tip to T8 at the handle): the live reading and the low, high and average since the cook started, with the core, surface and ambient sensors marked. Add `#sensors` to the URL to open it directly.

Nodes accept up to 4 connections and probes 3, so mise can run alongside the Combustion phone app.

## How the estimate works

The physics model, live fitting and learning live in [internal/estimator](internal/estimator/).

1. **Physics prior.** Meat heats by Newton's law, `dT/dt = (T_pit − T) / τ(T)`. The time constant scales with the square of the cut's thickness (`k · weight^α`: α ≈ ⅔ for compact roasts, smaller for flat cuts like ribs). For steaks and salmon the weight says little about that, so a thickness you enter adjusts it (roughly `thickness^1.2`). It also grows as the meat warms, since surface evaporation builds with temperature: `τ(T) ∝ 1 + γ·(T − 100°F)`. Collagen-heavy cuts (brisket, shoulder, ribs) **stall**: they plateau somewhere in a 150-182°F band and creep only a few degrees until the evaporation eases (how many is learned from your cooks). Stall length is modelled from the weight, the pit temperature and whether the meat is wrapped (wrapping shortens it to about 60%). After the stall the surface has dried, so heating follows its own curve: how fast it goes, and whether it slows down or picks up toward the target, are both learned from your cooks.
2. **Live fit.** Every 15 seconds the observed heating rate is regressed against the pit-to-meat gap to update τ for *this* piece of meat. The regression is regularised toward the prior, weights recent data more, and skips the first ~30-45 min while heat is still penetrating to the centre. The stall is located from the data when the meat climbs at under half the rate the model expects, and the fit then excludes just that interval. Stretches that span a lid opening (the Engine's lid flag, or a pit dip of more than 30°F) are left out of the fit. Heating after the stall is allowed its own pace (some cuts speed up once the surface dries, others slow down as bark forms or the collagen renders), learned per cut, and once the stall is over the readings since then are fitted on their own (weighted to the last half hour) so a cook that slows down for the last stretch gets a longer estimate as soon as the slowdown shows. Once a stall runs longer than expected, the time it still has left is drawn from what long stalls are like, not pinned to a floor. A Monte Carlo run over the remaining uncertainty gives the median and a 10-90% range. Until the meat is 30-50% of the way to done, the finish time leans on the plan made at the start (the first hour of readings is mostly heat soaking in). The finish time shown is steadied: each update moves it part of the way toward the new estimate (about 20 minutes to catch up, faster near the end), so a spritz or one noisy fit doesn't jerk it around. With an Engine, the pit forecast is its set point plus however far off it your pit has been running. Without an Engine, the pit forecast is the median probe-ambient reading over the last 15 minutes, leaving out lid openings: readings that fell 30°F or more below the pit of the previous few minutes, until it recovers (a slower, deliberate turn-down is followed). If the probe comes out of the meat, or is left exposed as the meat shrinks, the core reading jumps toward the pit temperature: mise ignores those readings, counts down from the last good one and asks you to check the probe, instead of calling the cook done.
3. **Spritzing.** Press **Add spritz** each time you spritz or mop (a second tap within 2 minutes is ignored; **Undo** removes a mis-tap). A spritz cools the surface, so the probe's core reading dips for a few minutes. The fit replaces each logged dip with a straight line from just before the spritz to where the temperature recovers, and a stall can't be detected right after a spritz. Without this, a dip can look like the start of the stall or a wrap. The minutes a spritz costs are *not* subtracted: if you spritz regularly, that is part of how fast meat cooks on your pit, and both the live fit and the learned parameters include it. On simulated cooks, adding a separate spritz forecast on top made estimates worse. Spritzes show as open dots on the meat line.
4. **Combustion's prediction, kept separate.** mise's estimate never uses the probe's own prediction. The two are shown side by side: the probe's appears under mise's in the time-remaining tile, and as a dashed **Combustion** line next to mise's **Est. done** line on the chart. Both are recorded every minute (with the temperature the probe is counting down to, which is whatever you set in the Combustion app). Once a cook is finished, both are scored against when it really finished: the **Prediction accuracy** card on a past cook shows each one's average miss in the time left, phase by phase. The history table shows the whole-cook figures. The probe's minutes are left out of its score when it was counting down to a different temperature than the cook ended at.
5. **Carryover** (optional, per cook). Off the heat, the hotter outer layers keep feeding the centre, so the core climbs for a while. The rise is a share of the pit-to-core gap at the pull (`rise = C × (pit − core)`), so a 450°F roast coasts much further than the same roast at 225°F. C is set per cut (smaller for thin cuts like ribs and wings) and learned from your rests. Low-and-slow cuts finish close to the pit temperature, so a shoulder or brisket coasts only a degree or two; a steak or bird a few degrees. The estimate counts down to the pull temperature, which is recomputed with the live pit. Leave the probe in and the cook running while the meat rests: mise sees the pull when the probe's ambient sensor drops, shows the rise, and once it peaks, finishing the cook teaches it your carryover. Resting habits (tented or not) are shared across cuts of the same meat.
6. **Learning.** Finishing a cook that reached its target refits k, γ and the stall length from that cook's whole curve. Each cut's parameters become a recency-weighted average of your cooks, shrunk toward the defaults (worth two cooks), so one odd cook can't throw it off. Cuts of the same meat (beef, pork, poultry, lamb, fish) share what they learn: if your beef cooks run 20% faster than the defaults, a beef cut you've never cooked starts from that too. mise also corrects itself: its own recorded predictions are scored against what actually happened, phase by phase (heating, stall, after the stall). If it has run 20% short in the stall over your cooks, later stall estimates are lengthened to match (shown as **Self-correction** under Estimate Confidence). The correction is learned from the uncorrected model, so it never feeds on itself. It is shrunk toward none (worth three cooks) and kept within -40% to +60%. The Combustion prediction plays no part in it. Finished cooks also train a small **correction model** that looks for patterns across every cut, such as big pieces or hot pits running long. It only learns until it has 12 cooks. From then on it adjusts your estimates (by at most about -30% to +40%), but only while it is clearly closer than the plain estimate on cooks it was not trained on; otherwise it keeps learning. Estimate Confidence shows how far along it is. mise retrains on its own whenever a cook is finished or deleted. To relearn everything from history by hand (after upgrading mise, say), run `go run ./cmd/mise retrain` (or `make retrain`), then restart the dashboard if it's running.

Discarded cooks and cooks that never reached their target stay in history but don't train the model. Deleting a cook retrains without it.

## API

| Method & path | |
|---|---|
| `GET /api/state` | Live snapshot: readings, current cook, mise's estimate and (`combustion`) the probe's own prediction |
| `GET /api/events` | Server-sent events: `state`, `point` and `prediction` |
| `GET /api/series` | Data points for the current cook |
| `GET /api/predictions` | The current cook's prediction history, one a minute: mise's estimate and, separately, the Combustion probe's |
| `POST /api/plan` | Pre-cook estimate for `{meat, weight_lb, target_f, pit_f}`, plus `thickness_in` for steaks, ribeyes and salmon |
| `POST /api/cooks` | Start a cook |
| `POST /api/cook/wrap` | Mark the current cook wrapped |
| `POST /api/cook/spritz`, `DELETE /api/cook/spritz` | Log a spritz now; undo the last one |
| `POST /api/cook/carryover` | `{on: bool}`; end the cook at the pull temperature (on) or the target (off) |
| `POST /api/cook/finish` | `{discard: bool}`; finish the current cook and retrain |
| `GET /api/cooks`, `GET/PATCH/DELETE /api/cooks/{id}` | History |
| `GET /api/cooks/{id}/export.csv` | Download a cook as CSV (the **Export** button in Past cooks and on a past cook's banner): a block describing the cook, then one row per reading with mise's and the Combustion probe's predictions. Probe serial numbers are left out |
| `GET /api/meats` | The cuts and their defaults |
| `POST /api/ingest` | Bridge readings (bearer token) |

## Development

```sh
make test    # decoder, estimator (synthetic cooks with hidden truth), store
go run ./cmd/mise calibrate   # how past estimates did: error and P10-P90 coverage at 25/50/75/90% of each cook
go run ./cmd/mise import FILE.csv   # load an exported cook (see Sharing cooks)
go run ./cmd/mise retrain           # relearn the model from history (also happens on finish/delete); restart the dashboard after
MISE_REPLAY_CSV=export.csv MISE_REPLAY_MEAT=beef_plate_ribs MISE_REPLAY_WEIGHT=4.5 MISE_REPLAY_TARGET=203 \
  go test ./internal/estimator -run Replay -v   # replay a Combustion app CSV export through the estimator
```

To publish a release, push a version tag from an up-to-date `main`. GitHub then runs the tests, builds `mise.exe` and attaches it to a new release (`.github/workflows/release.yml`):

```sh
git switch main && git pull
git tag v0.1.0
git push origin v0.1.0
```

Layout: `cmd/mise` (entry point and the `import`/`calibrate` commands), `internal/cookcsv` (the export file format), `internal/combustion` (BLE packet decoding), `internal/source` (Bluetooth and simulator), `internal/estimator` (model), `internal/cook` (live state, cook lifecycle, learning), `internal/store` (SQLite), `internal/web` (HTTP API and the embedded page).
