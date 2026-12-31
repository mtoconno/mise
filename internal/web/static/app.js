"use strict";

// ---------------------------------------------------------------------------
// State

// Settings kept in this browser. Reading them can fail (storage blocked, a
// damaged value) and must never stop the page.
function saved(key) {
  try { return localStorage.getItem(key); } catch { return null; }
}
function savedJSON(key) {
  try { return JSON.parse(saved(key)); } catch { return null; }
}
function save(key, value) {
  try { localStorage.setItem(key, value); } catch { /* not remembered, that's all */ }
}

// Lines the user has switched off in the legend. The older Est. done
// on/off setting carries over.
function loadHidden() {
  const keys = savedJSON("mise.hidden");
  const out = new Set(Array.isArray(keys) ? keys : []);
  if (saved("mise.trend") === "0" && saved("mise.hidden") == null) out.add("trend");
  return out;
}
function shown(series) { return !ui.hidden.has(series); }

const ui = {
  unit: saved("mise.unit") === "C" ? "C" : "F",
  probeDetail: saved("mise.probeDetail") === "1",
  state: null,
  series: [],      // live series
  preds: [],       // live estimate history (one a minute)
  // Lines switched off from the legend (meat, pit, set, target, pull, trend,
  // device, spritz), remembered between visits.
  hidden: loadHidden(),
  meats: [],
  past: null,      // {cook, readings, predictions} when viewing history
};

const $ = (id) => document.getElementById(id);
const SVGNS = "http://www.w3.org/2000/svg";

// ---------------------------------------------------------------------------
// Formatting

function toUnit(f) { return ui.unit === "C" ? (f - 32) * 5 / 9 : f; }
function fromUnit(v) { return ui.unit === "C" ? v * 9 / 5 + 32 : v; }
function fmtTemp(f, digits = 0) { return f == null ? "--" : toUnit(f).toFixed(digits); }
function deg() { return ui.unit === "C" ? "°C" : "°F"; }
// A temperature difference (a rise), not a temperature.
function fmtDelta(f, digits = 0) { return f == null ? "--" : (ui.unit === "C" ? f * 5 / 9 : f).toFixed(digits); }
// The pull temperature, when the cut has carryover worth acting on.
function pullOf(e) { return e && e.pull_f && e.carryover_f >= 0.5 ? e.pull_f : null; }

function fmtDur(sec) {
  if (sec == null || !isFinite(sec)) return "--";
  sec = Math.max(0, Math.round(sec));
  const mins = Math.round(sec / 60), h = Math.floor(mins / 60);
  return h ? `${h}h ${mins % 60}m` : `${mins}m`;
}
// Days ("tomorrow", "Sat") are judged against the server's clock, which is
// the clock the readings carry (the simulator's runs fast).
function serverNow() { return ui.state && ui.state.now ? new Date(ui.state.now) : new Date(); }
function fmtClock(t) {
  const d = new Date(t);
  const now = serverNow();
  const opts = { hour: "numeric", minute: "2-digit" };
  const s = d.toLocaleTimeString([], opts);
  const dayDiff = Math.round((new Date(d.toDateString()) - new Date(now.toDateString())) / 864e5);
  if (dayDiff === 1) return `${s} tomorrow`;
  if (dayDiff > 1 || dayDiff < 0) return `${d.toLocaleDateString([], { weekday: "short" })} ${s}`;
  return s;
}
// "12:41 – 1:59 AM tomorrow" when both ends share a day suffix.
function fmtRange(a, b) {
  const sa = fmtClock(a), sb = fmtClock(b);
  const suf = (x) => (x.match(/ (tomorrow)$/) || [""])[0];
  if (suf(sa) && suf(sa) === suf(sb)) return `${sa.slice(0, -suf(sa).length)} – ${sb}`;
  return `${sa} – ${sb}`;
}
function fmtDate(t) { return new Date(t).toLocaleDateString([], { month: "short", day: "numeric", year: "numeric" }); }
function meatName(id) { const m = ui.meats.find((x) => x.id === id); return m ? m.name : id; }

const PHASES = { waiting: "Planning", heating: "Heating", stall: "Stall", post_stall: "Past the stall", done: "Done", resting: "Resting" };
const FAN = { on: "Blowing", off: "Idle", paused: "Paused", lid_open: "Lid open", power_down: "Powered down" };

function el(tag, attrs = {}, text) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text != null) e.textContent = text;
  return e;
}
function svg(tag, attrs = {}) {
  const e = document.createElementNS(SVGNS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  return e;
}
function fact(dl, k, v) { dl.append(el("dt", {}, k), el("dd", {}, v)); }

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body ? { "Content-Type": "application/json" } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  if (res.status === 204) return null;
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

// ---------------------------------------------------------------------------
// Rendering: tiles

function renderTiles() {
  const s = ui.state;
  if (!s) return;
  const c = s.current;

  // Connection pill.
  const pill = $("conn");
  pill.className = "pill " + (s.connected ? "pill-on" : s.last_reading ? "pill-stale" : "pill-off");
  const srcName = { ble: "Bluetooth", sim: "Simulator", bridge: "Bridge", none: "Ingest only" }[s.source] || s.source;
  $("conn-text").textContent = s.connected ? `Live · ${srcName}` : s.last_reading ? `No data for ${fmtDur((new Date(s.now) - new Date(s.last_reading)) / 1000)}` : `Waiting for devices · ${srcName}`;
  $("src-line").textContent = `Source: ${srcName}.`;

  // Pit.
  $("pit-val").textContent = fmtTemp(c.pit_f);
  const pitBits = [];
  if (c.setpoint_f != null) pitBits.push(`Set ${fmtTemp(c.setpoint_f)}${deg()}`);
  const gauges = (s.gauges || []).filter((g) => g.fresh);
  const gaugeName = (g) => (gauges.length > 1 && g.gauge_id ? `Gauge ${g.gauge_id}` : "Gauge");
  if (c.pit_source === "gauge") {
    const live = gauges.filter((g) => g.sensor_present && !g.overheating);
    pitBits.push(live.length > 1 ? `from ${live.length} Gauges (average)` : "from Gauge");
  }
  if (c.pit_source === "probe_ambient") pitBits.push("from probe ambient");
  // A Gauge that can't give the pit says why, since it's the better source.
  for (const g of gauges) {
    if (!g.sensor_present) pitBits.push(`⚠ ${gaugeName(g)} sensor unplugged`);
    else if (g.overheating) pitBits.push(`⚠ ${gaugeName(g)} sensor overheating`);
    if (g.battery_low) pitBits.push(`⚠ ${gaugeName(g)} battery low`);
  }
  if (c.lid_open) pitBits.push("⚠ Lid open");
  $("pit-sub").textContent = pitBits.join(" · ") || (c.pit_f == null ? "Waiting for data" : "");

  // Meat.
  $("meat-val").textContent = fmtTemp(c.meat_f);
  const cook = s.cook;
  const meatBits = [];
  if (s.probe && s.probe.battery_low) meatBits.push("⚠ Probe battery low");
  rememberProbeIds(s.probes);
  renderMeatProbes(c);
  renderProbeDetail(s);
  $("meat-sub").textContent = meatBits.join(" · ") || (c.meat_f == null ? "No probe yet" : "");
  $("meat-bar").style.width = `${Math.round((s.estimate ? s.estimate.progress : 0) * 100)}%`;

  // Fan.
  $("fan-val").textContent = c.fan_pct == null ? "--" : Math.round(c.fan_pct);
  if (c.fan_pct != null) {
    $("fan-sub").textContent = FAN[c.fan_state] || c.fan_state || "";
  } else if (s.engine) {
    $("fan-sub").textContent = "Engine seen; waiting for fan status";
  } else {
    $("fan-sub").textContent = "No Engine connected";
  }

  // Estimate.
  const e = s.estimate;
  const phase = $("phase");
  if (cook && e) {
    phase.hidden = false;
    phase.textContent = e.check_probe ? "Check the probe" : PHASES[e.phase] || e.phase;
    phase.className = "chip " + (e.check_probe ? "stall" : e.phase === "stall" ? "stall" : e.phase === "done" || e.phase === "resting" ? "done" : "");
    const pull = pullOf(e);
    if (e.phase === "resting") {
      // Off the heat: follow the carryover.
      const up = e.rest_peak_f - e.pulled_core_f;
      $("remain-val").textContent = "Resting";
      $("eta-line").textContent = `Pulled at ${fmtTemp(e.pulled_core_f, 1)}${deg()}, ${fmtClock(e.pulled_at)}`;
      $("range-line").textContent = e.rest_peaked
        ? `Peaked at ${fmtTemp(e.rest_peak_f, 1)}${deg()} (+${fmtDelta(up, 1)}${deg()}) · now ${fmtTemp(e.rest_core_f, 1)}${deg()}`
        : `Up ${fmtDelta(up, 1)}${deg()} so far · expect about +${fmtDelta(e.carryover_f)}${deg()}, to ${fmtTemp(e.pulled_core_f + e.carryover_f)}${deg()}`;
    } else if (e.phase === "done") {
      $("remain-val").textContent = pull != null ? "Pull now" : "Ready";
      const hit = cook.target_reached_at ? ` at ${fmtClock(cook.target_reached_at)}` : "";
      $("eta-line").textContent = pull != null
        ? `Hit ${fmtTemp(pull)}${deg()}${hit}; it should coast to ${fmtTemp(e.final_f)}${deg()} resting`
        : (hit ? `Hit target${hit}` : "Target reached");
      $("range-line").textContent = `Cook time ${fmtDur(s.elapsed_s)}`;
    } else {
      $("remain-val").textContent = fmtDur(e.remaining_s);
      $("eta-line").textContent = pull != null
        ? `Pull at ${fmtTemp(pull)}${deg()} around ${fmtClock(e.eta)}`
        : `Done around ${fmtClock(e.eta)}`;
      $("range-line").textContent = e.check_probe
        ? `No good core reading; going by the last one · elapsed ${fmtDur(s.elapsed_s)}`
        : e.settling
        ? `Planned for now; live estimate once the meat warms up · elapsed ${fmtDur(s.elapsed_s)}`
        : `Likely ${fmtRange(e.eta_early, e.eta_late)} · elapsed ${fmtDur(s.elapsed_s)}`;
    }
    renderDeviceLine(cook, e, s.combustion);
  } else {
    phase.hidden = true;
    $("remain-val").textContent = "--";
    $("device-line").hidden = true;
    $("eta-line").textContent = "Start a cook to get an estimate";
    $("range-line").textContent = "";
  }
}

// The Combustion probe's own prediction, under mise's: shown for
// comparison, never mixed into mise's estimate.
const DEVICE_STATES = { inserted: "waiting to predict", warming: "warming up", done: "says it's done", predicting: "predicting" };
function renderDeviceLine(cook, e, dv) {
  const line = $("device-line");
  if (!dv || e.phase === "done" || e.phase === "resting") { line.hidden = true; return; }
  const endF = pullOf(e) ?? cook.target_f;
  // It counts down to the set point in its own app, which may not be ours.
  const to = Math.abs(dv.set_point_f - endF) > 2.5 ? ` (to ${fmtTemp(dv.set_point_f)}${deg()})` : "";
  line.textContent = dv.remaining_s != null
    ? `Combustion${to}: ${fmtDur(dv.remaining_s)}, done ${fmtClock(dv.eta)}`
    : `Combustion${to}: ${DEVICE_STATES[dv.state] || dv.state}`;
  line.hidden = false;
}

// ---------------------------------------------------------------------------
// Rendering: side panels

function renderSide() {
  const s = ui.state;
  if (!s) return;
  const cook = s.cook;
  $("start-card").hidden = !!cook || !!ui.past;
  $("cook-card").hidden = !cook || !!ui.past;
  $("model-card").hidden = !cook || !s.estimate || !!ui.past;
  $("carry-card").hidden = !cook || !!ui.past;
  renderAccuracy();


  if (!cook) return;
  const f = $("cook-facts");
  f.replaceChildren();
  fact(f, "Cook", cook.name);
  fact(f, "Meat", `${meatName(cook.meat)}, ${cook.weight_lb} lb`);
  fact(f, "Started", fmtClock(cook.started_at));
  fact(f, "Pit plan", `${fmtTemp(cook.pit_f)}${deg()}`);
  if (cook.initial_estimate_s != null) fact(f, "Initial plan", fmtDur(cook.initial_estimate_s));
  if (cook.wrapped_at) fact(f, "Wrapped", fmtClock(cook.wrapped_at));
  const sp = s.spritzes || [];
  if (sp.length) fact(f, "Spritzes", `${sp.length} · last ${fmtClock(sp[sp.length - 1])}`);
  if (cook.probe_serial) {
    const sns = cook.probe_serial.split(",");
    fact(f, sns.length > 1 ? "Probes" : "Probe", sns.map(probeLabel).join(", "));
  }
  const usual = usualThickness(cook.meat);
  $("c-thick-row").hidden = !usual;
  if (usual && document.activeElement !== $("c-thick")) {
    $("c-thick").placeholder = `usually ${usual}`;
    $("c-thick").value = cook.thickness_in || "";
  }
  setCarrySwitch(!!cook.carryover);
  renderCarryover(cook, s.estimate);
  $("btn-wrap").disabled = !!cook.wrapped_at;
  $("btn-wrap").textContent = cook.wrapped_at ? "Wrapped" : "Mark wrapped";
  const ph = s.estimate && s.estimate.phase;
  $("finish-hint").textContent = ph === "resting"
    ? (s.estimate.rest_peaked
      ? "It has peaked. Finishing now saves the cook and learns your carryover from this rest."
      : "Leave the probe in until the temperature peaks so mise can learn your carryover, then finish.")
    : ph === "done" && pullOf(s.estimate) != null
      ? "Take it off and rest it with the probe in, keeping the cook running; finish once it peaks."
      : cook.target_reached_at
        ? "Target reached. Finishing saves this cook and retrains the model for this meat."
        : "Finishing before the target is reached keeps the cook but it won't train the model.";

  const e = s.estimate;
  if (!e) return;
  const m = $("model-facts");
  m.replaceChildren();
  if (e.phase === "done" || e.phase === "resting") {
    $("model-card").hidden = true;
    return;
  }
  fact(m, "Confidence", e.confidence);
  if (e.calibration) {
    const pct = Math.round((e.calibration - 1) * 100);
    fact(m, "Self-correction", `${pct > 0 ? "+" : ""}${pct}% (learned from past cooks)`);
  }
  const cm = s.correction;
  if (cm) {
    const pct = Math.round(((e.correction || 1) - 1) * 100);
    fact(m, "Correction model", cm.on ? `On, ${pct > 0 ? "+" : ""}${pct}% now`
      : cm.n_cooks < cm.need ? `Learning, ${cm.n_cooks} of ${cm.need} cooks`
        : `Learning, no better yet (${cm.n_cooks} cooks)`);
  }
  fact(m, "Heating rate now", `${e.rate_f_per_hour >= 0 ? "+" : ""}${(ui.unit === "C" ? e.rate_f_per_hour * 5 / 9 : e.rate_f_per_hour).toFixed(1)}${deg()}/h`);
  if (e.stall_temp_f) {
    fact(m, e.stall_temp_observed ? "Stall temp" : "Estimated stall temp",
      `${e.stall_temp_observed ? "" : "~"}${fmtTemp(e.stall_temp_f)}${deg()}`);
  } else {
    fact(m, "Estimated stall temp", "No stall expected");
  }

  const w = $("warnings");
  w.replaceChildren(...(e.warnings || []).map((t) => el("li", {}, t)));
}

// Past cooks: how far off each prediction was, phase by phase.
const ACC_PHASES = { "": "Whole cook", heating: "Heating", stall: "Stall", post_stall: "After the stall" };
function accCell(sc) {
  if (!sc || !sc.n) return el("td", { class: "num muted" }, "–");
  const td = el("td", { class: "num" }, `${sc.mean_abs_pct.toFixed(0)}%`);
  // Say which way it missed when it mostly missed one way.
  if (Math.abs(sc.bias_pct) >= sc.mean_abs_pct * 0.6 && sc.mean_abs_pct >= 3) {
    td.append(el("span", { class: "muted" }, sc.bias_pct > 0 ? " long" : " short"));
  }
  return td;
}
function renderAccuracy() {
  const a = ui.past && ui.past.cook.accuracy;
  $("acc-card").hidden = !a;
  if (!a) return;
  const rows = [a.overall, ...(a.phases || [])];
  $("acc-body").replaceChildren(...rows.map((r) => {
    const tr = el("tr");
    tr.append(el("th", { scope: "row" }, ACC_PHASES[r.phase] || r.phase), accCell(r.mise), accCell(r.combustion));
    return tr;
  }));
  let hint = "Average miss in the time left, checked every minute against when it actually finished. "
    + "mise corrects itself from its own misses; the Combustion probe's are for comparison only.";
  if (a.combustion_other_target_f) {
    hint += ` The probe was counting down to ${fmtTemp(a.combustion_other_target_f)}${deg()} for part of the cook, which isn't where it ended, so those minutes aren't scored.`;
  }
  $("acc-hint").textContent = hint;
}

// The Carryover card's body, shown while its switch is on: where to pull it,
// and once it's off the heat, how the rest is going.
function renderCarryover(cook, e) {
  const f = $("carry-facts");
  f.replaceChildren();
  if (!cook.carryover || !e) return;
  const hint = $("carry-hint");
  fact(f, "Target after resting", `${fmtTemp(cook.target_f)}${deg()}`);
  if (e.phase === "resting") {
    const up = e.rest_peak_f - e.pulled_core_f;
    fact(f, "Pulled at", `${fmtTemp(e.pulled_core_f, 1)}${deg()}, ${fmtClock(e.pulled_at)}`);
    fact(f, "Expected rise", `about +${fmtDelta(e.carryover_f, 1)}${deg()}`);
    fact(f, e.rest_peaked ? "Peaked at" : "Highest so far", `${fmtTemp(e.rest_peak_f, 1)}${deg()} (+${fmtDelta(up, 1)}${deg()})`);
    fact(f, "Now", `${fmtTemp(e.rest_core_f, 1)}${deg()}`);
    hint.textContent = e.rest_peaked
      ? "It has peaked. Finishing the cook now saves this rest, so the next pull temperature uses your real carryover."
      : "Leave the probe in while it rests; the core is still climbing.";
    return;
  }
  const pull = pullOf(e);
  if (pull == null) {
    fact(f, "Pull at", "the target");
    hint.textContent = "The pit is too close to the target for the meat to coast up after it comes off.";
    return;
  }
  fact(f, "Pull at", `${fmtTemp(pull)}${deg()}`);
  fact(f, "Expected rise", `+${fmtDelta(e.carryover_f, 1)}${deg()} (pit ${fmtTemp(e.pit_forecast_f)}${deg()})`);
  hint.textContent = e.phase === "done"
    ? "Take it off now and rest it with the probe in, keeping the cook running, so mise can watch the rise."
    : "The hotter the pit, the more it coasts, so the pull temperature follows the pit. The time remaining counts down to the pull.";
}

// The switch on the Carryover card: on expands the card to show where to
// pull it; off folds it away.
function setCarrySwitch(on) {
  const sw = $("sw-carry"), body = $("carry-body");
  sw.setAttribute("aria-checked", String(on));
  body.dataset.open = String(on);
  body.inert = !on;
}

$("sw-carry").addEventListener("click", async (ev) => {
  const sw = ev.currentTarget;
  const on = sw.getAttribute("aria-checked") !== "true";
  setCarrySwitch(on); // flip at once, like a native switch
  sw.disabled = true;
  try {
    ui.state = await api("POST", "/api/cook/carryover", { on });
    renderTiles(); renderSide(); drawCharts();
  } catch (err) {
    setCarrySwitch(!on);
    alert(err.message);
  } finally {
    sw.disabled = false;
  }
});

// ---------------------------------------------------------------------------
// Charts

function seriesForChart() {
  if (ui.past) return ui.past.readings;
  return ui.series;
}

function niceStep(range, target) {
  const raw = range / target;
  const mag = Math.pow(10, Math.floor(Math.log10(raw)));
  const n = raw / mag;
  return (n < 1.5 ? 1 : n < 3 ? 2 : n < 7 ? 5 : 10) * mag;
}

function timeTicks(t0, t1, width) {
  const span = t1 - t0;
  const maxTicks = Math.max(2, Math.floor(width / 90));
  const steps = [5, 10, 15, 30, 60, 120, 180, 240, 360].map((m) => m * 60e3);
  const step = steps.find((s) => span / s <= maxTicks) || 720 * 60e3;
  const ticks = [];
  for (let t = Math.ceil(t0 / step) * step; t <= t1; t += step) ticks.push(t);
  return ticks;
}

const charts = {}; // id -> {xScale, yScale, pts, pad, w, h}

// "Probe 2" from the probe's own ID, remembered after the probe goes quiet;
// else the serial's tail.
const probeIds = { ...savedJSON("mise.probeIds") };
function rememberProbeIds(probes) {
  let changed = false;
  for (const p of probes || []) {
    if (p.probe_id && probeIds[p.serial] !== p.probe_id) { probeIds[p.serial] = p.probe_id; changed = true; }
  }
  if (changed) save("mise.probeIds", JSON.stringify(probeIds));
}
function probeLabel(serial) {
  const imported = /^probe-(\d+)$/.exec(serial); // stand-ins in imported cooks
  if (imported) return `Probe ${imported[1]}`;
  return probeIds[serial] ? `Probe ${probeIds[serial]}` : `Probe …${serial.slice(-4)}`;
}

// Serials of every probe that appears in a series' per-probe temperatures
// (empty for single-probe cooks), in a stable order.
function probeSerialsIn(pts) {
  const set = new Set();
  for (const p of pts) if (p.probes) for (const k of Object.keys(p.probes)) set.add(k);
  return [...set].sort((a, b) => probeLabel(a).localeCompare(probeLabel(b), undefined, { numeric: true }));
}

function linePath(pts, xs, ys, key) {
  let d = "", pen = false, prevT = null;
  for (const p of pts) {
    const v = p[key];
    if (v == null || (prevT != null && p._t - prevT > 5 * 60e3)) { pen = false; }
    if (v != null) {
      d += (pen ? "L" : "M") + xs(p._t).toFixed(1) + "," + ys(v).toFixed(1);
      pen = true;
    }
    prevT = p._t;
  }
  return d;
}

// The estimate's history for the finish-time line: when each stored
// snapshot (one a minute) said the cook would be done, plus the live
// estimate at the latest reading. eta/lo/hi are clock times in ms.
function trendPoints() {
  const pt = (t, e) => ({ _t: t, eta: t + e.remaining_s * 1000, lo: t + (e.p10_s || e.remaining_s) * 1000, hi: t + (e.p90_s || e.remaining_s) * 1000 });
  const raw = (ui.past ? ui.past.predictions : ui.preds) || [];
  const out = raw.filter((p) => p.remaining_s > 0 && p.phase !== "done" && p.phase !== "resting")
    .map((p) => pt(new Date(p.t).getTime(), p));
  const e = !ui.past && ui.state && ui.state.estimate;
  const last = ui.series[ui.series.length - 1];
  if (e && last && e.remaining_s > 0 && e.phase !== "done" && e.phase !== "resting") {
    const t = new Date(last.t).getTime();
    if (!out.length || t > out[out.length - 1]._t) out.push(pt(t, e));
  }
  return out;
}

// The Combustion probe's own finish-time history: from the snapshots, plus
// its live prediction at the latest reading. Gaps (not predicting) stay
// gaps.
function deviceTrendPoints() {
  const raw = (ui.past ? ui.past.predictions : ui.preds) || [];
  const out = raw.filter((p) => p.device_remaining_s > 0 && p.phase !== "done" && p.phase !== "resting")
    .map((p) => { const t = new Date(p.t).getTime(); return { _t: t, eta: t + p.device_remaining_s * 1000, sp: p.device_set_point_f }; });
  const dv = !ui.past && ui.state && ui.state.combustion;
  const e = !ui.past && ui.state && ui.state.estimate;
  const last = ui.series[ui.series.length - 1];
  if (dv && dv.remaining_s > 0 && last && e && e.phase !== "done" && e.phase !== "resting") {
    const t = new Date(last.t).getTime();
    if (!out.length || t > out[out.length - 1]._t) out.push({ _t: t, eta: t + dv.remaining_s * 1000, sp: dv.set_point_f });
  }
  return out;
}

// Clock-time ticks (local time) for the finish-time axis.
function clockTicks(lo, hi, maxTicks) {
  const steps = [5, 10, 15, 30, 60, 120, 180, 240, 360, 480, 720].map((m) => m * 60e3);
  const step = steps.find((s) => (hi - lo) / s <= maxTicks) || 1440 * 60e3;
  const tzo = new Date(lo).getTimezoneOffset() * 60e3;
  const out = [];
  for (let t = Math.ceil((lo - tzo) / step) * step + tzo; t <= hi; t += step) out.push(t);
  return out;
}

function nearestPoint(pts, ts) {
  let best = null, bd = Infinity;
  for (const p of pts) { const d = Math.abs(p._t - ts); if (d < bd) { bd = d; best = p; } }
  return bd <= 5 * 60e3 ? best : null;
}

// Where a finished carryover cook was taken off: its core reading when it
// reached the pull temperature (null if that was as good as the target).
function pastPull(cook, pts) {
  if (!cook.carryover || !cook.target_reached_at) return null;
  const p = nearestPoint(pts.filter((q) => q.core_f != null), new Date(cook.target_reached_at).getTime());
  return p && p.core_f <= cook.target_f - 0.5 ? p.core_f : null;
}

function drawTempChart() {
  const host = $("chart");
  const W = host.clientWidth, H = host.clientHeight;
  const trendAll = trendPoints(), dtrendAll = deviceTrendPoints();
  // The legend offers a finish-time line whenever there is one to show.
  $("lk-trend-item").hidden = !trendAll.length;
  $("lk-device-item").hidden = !dtrendAll.length;
  const trend = shown("trend") ? trendAll : [];
  const dtrend = shown("device") ? dtrendAll : [];
  const anyTrend = trend.length > 0 || dtrend.length > 0;
  // Room on the right for the time axis when a finish-time line is on.
  const pad = { l: 44, r: anyTrend ? 142 : 56, t: anyTrend ? 24 : 12, b: 24 };
  const pts = seriesForChart().map((p) => ({ ...p, _t: new Date(p.t).getTime() }));
  const root = svg("svg", { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none" });
  host.replaceChildren(root);
  if (pts.length < 2) {
    const t = svg("text", { x: W / 2, y: H / 2, "text-anchor": "middle", class: "empty" });
    t.textContent = ui.state && ui.state.connected ? "Collecting data…" : "Waiting for readings from your thermometer";
    root.append(t);
    charts.temp = null;
    return;
  }
  const cook = ui.past ? ui.past.cook : ui.state && ui.state.cook;
  const est = ui.past ? null : ui.state && ui.state.estimate;

  let t0 = pts[0]._t, t1 = pts[pts.length - 1]._t;
  // Leave room to show the predicted finish if it is near.
  let showEta = false;
  if (est && est.phase !== "done" && est.phase !== "resting" && cook) {
    const eta = new Date(est.eta).getTime();
    if (eta - t1 < (t1 - t0) * 0.6 + 30 * 60e3) { t1 = Math.max(t1, new Date(est.eta_late).getTime()); showEta = true; }
  }
  t1 = Math.max(t1, t0 + 10 * 60e3);

  // With several probes in the meat, draw one line per probe instead of the
  // single (coldest) meat line.
  const serials = probeSerialsIn(pts);
  const multi = serials.length > 1;
  const meatKeys = multi ? serials.map((sn) => "probe:" + sn) : ["core_f"];
  if (multi) {
    for (const p of pts) {
      for (const sn of serials) p["probe:" + sn] = p.probes ? (p.probes[sn] ?? null) : null;
      // Readings saved without per-probe temps (from older versions) still
      // draw, as the plain meat line.
      p["meat:plain"] = p.probes ? null : p.core_f;
    }
    if (pts.some((p) => p["meat:plain"] != null)) meatKeys.push("meat:plain");
  }
  const pullF = ui.past ? pastPull(cook, pts) : pullOf(est);
  $("lk-pull-item").hidden = pullF == null;
  // Scale to the lines that are on, so hiding the pit zooms in on the meat.
  const rangeOf = (all) => {
    const out = [];
    const keys = [...(all || shown("meat") ? meatKeys : []), ...(all || shown("pit") ? ["pit_f"] : []), ...(all || shown("set") ? ["setpoint_f"] : [])];
    for (const p of pts) for (const k of keys) if (p[k] != null) out.push(toUnit(p[k]));
    if (cook && (all || shown("target"))) out.push(toUnit(cook.target_f));
    if (pullF != null && (all || shown("pull"))) out.push(toUnit(pullF));
    return out;
  };
  let vals = rangeOf(false);
  if (!vals.length) vals = rangeOf(true);
  if (!vals.length || W <= pad.l + pad.r || H <= pad.t + pad.b) {
    // No temperatures yet, or the chart is hidden / too small to draw.
    if (vals.length === 0 && W > 0) {
      const t = svg("text", { x: W / 2, y: H / 2, "text-anchor": "middle", class: "empty" });
      t.textContent = "Collecting data…";
      root.append(t);
    }
    charts.temp = null;
    return;
  }
  let lo = Math.min(...vals), hi = Math.max(...vals);
  const step = niceStep(Math.max(hi - lo, 20), 5);
  lo = Math.floor((lo - 5) / step) * step; hi = Math.ceil((hi + 5) / step) * step;

  const xs = (t) => pad.l + (t - t0) / (t1 - t0) * (W - pad.l - pad.r);
  const ys = (v) => pad.t + (1 - (toUnit(v) - lo) / (hi - lo)) * (H - pad.t - pad.b);
  const ysRaw = (u) => pad.t + (1 - (u - lo) / (hi - lo)) * (H - pad.t - pad.b);

  for (let v = lo; v <= hi + 1e-9; v += step) {
    const y = ysRaw(v);
    root.append(svg("line", { x1: pad.l, x2: W - pad.r, y1: y, y2: y, class: "gridline" }));
    const t = svg("text", { x: pad.l - 8, y: y + 4, "text-anchor": "end", class: "axis-text" });
    t.textContent = Math.round(v) + "°";
    root.append(t);
  }
  for (const tk of timeTicks(t0, t1, W - pad.l - pad.r)) {
    const t = svg("text", { x: xs(tk), y: H - 6, "text-anchor": "middle", class: "axis-text" });
    t.textContent = new Date(tk).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
    root.append(t);
  }

  // Stall band.
  if (est && est.stall_started_at) {
    const a = new Date(est.stall_started_at).getTime();
    const b = est.stall_ended_at ? new Date(est.stall_ended_at).getTime() : pts[pts.length - 1]._t;
    root.append(svg("rect", { x: xs(a), y: pad.t, width: Math.max(1, xs(b) - xs(a)), height: H - pad.t - pad.b, class: "stall-band" }));
    const t = svg("text", { x: xs(a) + 4, y: pad.t + 12, class: "axis-text" });
    t.textContent = "stall";
    root.append(t);
  }
  // The estimated finish time over the cook, on its own clock axis at the
  // right: a flat line is a steady estimate; a rise means it slipped later.
  let yr = null;
  // A past cook also shows when it really finished: both lines should end
  // up there.
  const finished = ui.past && ui.past.cook.target_reached_at ? new Date(ui.past.cook.target_reached_at).getTime() : null;
  if (anyTrend) {
    // Just the lines: the likely range (hours wide on a long cook) would
    // flatten them; the tooltip and the estimate card give the range.
    const etas = [...trend, ...dtrend].map((p) => p.eta);
    if (finished) etas.push(finished);
    let lo = Math.min(...etas), hi = Math.max(...etas);
    // Keep the scale in proportion to the cook: at least 2 h, or 30% of the
    // cook, so a 20-minute wobble on a 12-hour cook looks like one.
    const first = Math.min(...[...trend, ...dtrend].map((p) => p._t));
    const cookLen = (finished || Math.max(...etas)) - first;
    const span = Math.max(hi - lo, 2 * 3600e3, 0.3 * cookLen) * 1.08;
    const mid = (lo + hi) / 2;
    lo = mid - span / 2; hi = mid + span / 2;
    const plotH = H - pad.t - pad.b;
    yr = (t) => pad.t + (1 - (Math.min(Math.max(t, lo), hi) - lo) / (hi - lo)) * plotH;
    const ax = W - 6;
    for (const tk of clockTicks(lo, hi, Math.max(2, Math.floor(plotH / 45)))) {
      const t = svg("text", { x: ax, y: yr(tk) + 4, "text-anchor": "end", class: "axis-text" });
      t.textContent = new Date(tk).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
      root.append(t);
    }
    const title = svg("text", { x: ax, y: 11, "text-anchor": "end", class: "axis-text axis-title" });
    title.textContent = "est. done";
    root.append(title);
    if (finished) {
      const y = yr(finished);
      // A stub at the right edge, where both lines end up: a full-width
      // rule would run through the temperature lines on the other axis.
      root.append(svg("line", { x1: W - pad.r - 70, x2: W - pad.r, y1: y, y2: y, class: "line line-actual" }));
      const t = svg("text", { x: W - pad.r - 4, y: y - 5, "text-anchor": "end", class: "axis-text line-name" });
      t.textContent = `finished ${new Date(finished).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}`;
      root.append(t);
    }
    const path = (ps) => {
      let d = "", prev = null;
      for (const p of ps) {
        d += (prev != null && p._t - prev <= 5 * 60e3 ? "L" : "M") + xs(p._t).toFixed(1) + "," + yr(p.eta).toFixed(1);
        prev = p._t;
      }
      return d;
    };
    if (dtrend.length) root.append(svg("path", { d: path(dtrend), class: "line line-device" }));
    if (trend.length) root.append(svg("path", { d: path(trend), class: "line line-trend" }));
  }

  // Predicted finish window.
  if (showEta) {
    const a = new Date(est.eta_early).getTime(), b = new Date(est.eta_late).getTime(), m = new Date(est.eta).getTime();
    root.append(svg("rect", { x: xs(a), y: pad.t, width: Math.max(1, xs(b) - xs(a)), height: H - pad.t - pad.b, class: "eta-band" }));
    root.append(svg("line", { x1: xs(m), x2: xs(m), y1: pad.t, y2: H - pad.b, class: "eta-mark" }));
    const t = svg("text", { x: xs(m), y: pad.t + 12, "text-anchor": "middle", class: "axis-text" });
    t.textContent = "est. done";
    root.append(t);
  }
  const showTarget = cook && shown("target"), showPull = pullF != null && shown("pull");
  if (showTarget || showPull) {
    const y = ys(cook.target_f);
    if (showTarget) root.append(svg("line", { x1: pad.l, x2: W - pad.r, y1: y, y2: y, class: "line line-target" }));
    // With carryover, the pull line sits below the target; name both at the
    // left edge, clear of the end labels (the legend is hidden on small
    // screens).
    if (showPull) {
      const yp = ys(pullF);
      root.append(svg("line", { x1: pad.l, x2: W - pad.r, y1: yp, y2: yp, class: "line line-pull" }));
      const near = showTarget && Math.abs(yp - y) < 13;
      const lp = svg("text", { x: pad.l + 4, y: near ? yp + 12 : yp - 4, class: "axis-text line-name" });
      lp.textContent = "pull";
      root.append(lp);
      if (showTarget) {
        const lt = svg("text", { x: pad.l + 4, y: y - 4, class: "axis-text line-name" });
        lt.textContent = "target";
        root.append(lt);
      }
    }
  }
  if (shown("set")) root.append(svg("path", { d: linePath(pts, xs, ys, "setpoint_f"), class: "line line-set" }));
  if (shown("pit")) root.append(svg("path", { d: linePath(pts, xs, ys, "pit_f"), class: "line line-pit" }));
  if (shown("meat")) meatKeys.forEach((k, i) => root.append(svg("path", { d: linePath(pts, xs, ys, k), class: "line " + (i === 0 || k === "meat:plain" ? "line-meat" : "line-meat2") })));

  // Spritz markers: an open dot on the meat line with a faint stem down.
  const spritzes = shown("spritz") ? (ui.past ? ui.past.spritzes : ui.state && ui.state.spritzes) || [] : [];
  for (const iso of spritzes) {
    const ts = new Date(iso).getTime();
    if (ts < t0 || ts > t1) continue;
    const p = nearestPoint(pts, ts);
    if (!p || p.core_f == null) continue;
    const x = xs(ts), y = ys(p.core_f);
    root.append(svg("line", { x1: x, x2: x, y1: y + 5, y2: H - pad.b, class: "spritz-stem" }));
    const c = svg("circle", { cx: x, cy: y, r: 5, class: "spritz-mark" });
    const title = svg("title", {});
    title.textContent = "Spritz at " + fmtClock(iso);
    c.append(title);
    root.append(c);
  }

  // Direct end labels (nudged apart if they collide).
  const last = pts[pts.length - 1];
  const labels = [];
  if (!shown("meat")) { /* no meat labels */ } else if (multi && last.probes) {
    serials.forEach((sn) => { const v = last["probe:" + sn]; if (v != null) labels.push({ y: ys(v), text: `${fmtTemp(v)}° ${probeLabel(sn).toLowerCase()}` }); });
  } else if (last.core_f != null) labels.push({ y: ys(last.core_f), text: `${fmtTemp(last.core_f)}° meat` });
  if (last.pit_f != null && shown("pit")) labels.push({ y: ys(last.pit_f), text: `${fmtTemp(last.pit_f)}° pit` });
  // Name the finish-time line at "now" only while the cook is still going.
  if (yr && est && est.phase !== "done" && est.phase !== "resting") {
    const hm = (t) => new Date(t).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
    const tl = trend[trend.length - 1];
    if (tl) labels.push({ y: yr(tl.eta), text: `done ${hm(tl.eta)}` });
    const dl = dtrend[dtrend.length - 1];
    // Only while it is still predicting (its last point is current).
    if (dl && last && Math.abs(dl._t - last._t) <= 3 * 60e3) labels.push({ y: yr(dl.eta), text: `Combustion ${hm(dl.eta)}` });
  }
  labels.sort((a, b) => a.y - b.y);
  for (let i = 1; i < labels.length; i++) if (labels[i].y - labels[i - 1].y < 15) labels[i].y = labels[i - 1].y + 15;
  const lx = xs(last._t) + 6;
  for (const l of labels) {
    const t = svg("text", { x: Math.min(lx, W - pad.r + 4), y: l.y + 4, class: "end-label" });
    t.textContent = l.text;
    root.append(t);
  }

  const cross = svg("line", { y1: pad.t, y2: H - pad.b, class: "crosshair", visibility: "hidden" });
  const meatDots = (shown("meat") ? meatKeys : []).map((k, i) => [svg("circle", { r: 4.5, class: i === 0 || k === "meat:plain" ? "dot-meat" : "dot-meat2", visibility: "hidden" }), k]);
  const dp = svg("circle", { r: 4.5, class: "dot-pit", visibility: "hidden" });
  const dt = svg("circle", { r: 4.5, class: "dot-trend", visibility: "hidden" });
  const dd = svg("circle", { r: 4.5, class: "dot-device", visibility: "hidden" });
  root.append(cross, ...meatDots.map(([d]) => d), dp, dt, dd);
  charts.temp = { host, xs, ys, pts, pad, W, H, t0, t1, cross, serials: multi ? serials : [], dots: [...meatDots, ...(shown("pit") ? [[dp, "pit_f"]] : [])],
    trend, dtrend, yr, trendDot: dt, deviceDot: dd };
}

function drawFanChart() {
  const host = $("fan-chart");
  const W = host.clientWidth, H = host.clientHeight;
  const tc = charts.temp;
  // Same left/right padding as the temperature chart, so the times line up.
  const pad = { l: 44, r: tc ? tc.pad.r : 56, t: 8, b: 18 };
  const pts = seriesForChart().map((p) => ({ ...p, _t: new Date(p.t).getTime() }));
  const root = svg("svg", { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none" });
  host.replaceChildren(root);
  if (W <= pad.l + pad.r || H <= pad.t + pad.b) { charts.fan = null; return; }
  if (!tc || !pts.some((p) => p.fan_pct != null)) {
    const t = svg("text", { x: W / 2, y: H / 2 + 4, "text-anchor": "middle", class: "empty" });
    t.textContent = "No fan data (needs a Combustion Engine)";
    root.append(t);
    charts.fan = null;
    return;
  }
  const xs = (t) => pad.l + (t - tc.t0) / (tc.t1 - tc.t0) * (W - pad.l - pad.r);
  const ys = (v) => pad.t + (1 - v / 100) * (H - pad.t - pad.b);
  for (const v of [0, 50, 100]) {
    root.append(svg("line", { x1: pad.l, x2: W - pad.r, y1: ys(v), y2: ys(v), class: "gridline" }));
    const t = svg("text", { x: pad.l - 8, y: ys(v) + 4, "text-anchor": "end", class: "axis-text" });
    t.textContent = v + "%";
    root.append(t);
  }
  const d = linePath(pts, xs, ys, "fan_pct");
  const fanPts = pts.filter((p) => p.fan_pct != null);
  if (fanPts.length > 1) {
    const area = d + `L${xs(fanPts[fanPts.length - 1]._t).toFixed(1)},${ys(0)}L${xs(fanPts[0]._t).toFixed(1)},${ys(0)}Z`;
    if (!d.slice(1).includes("M")) root.append(svg("path", { d: area, class: "area-fan" }));
  }
  root.append(svg("path", { d, class: "line line-fan" }));
  const last = fanPts[fanPts.length - 1];
  if (last) {
    const t = svg("text", { x: Math.min(xs(last._t) + 6, W - pad.r + 4), y: ys(last.fan_pct) + 4, class: "end-label" });
    t.textContent = `${Math.round(last.fan_pct)}%`;
    root.append(t);
  }
  const cross = svg("line", { y1: pad.t, y2: H - pad.b, class: "crosshair", visibility: "hidden" });
  const df = svg("circle", { r: 4.5, class: "dot-fan", visibility: "hidden" });
  root.append(cross, df);
  charts.fan = { host, xs, ys, pts, cross, dots: [[df, "fan_pct"]] };
}

function drawTable() {
  const body = $("data-table").querySelector("tbody");
  const pts = seriesForChart();
  const rows = [];
  const stride = Math.max(1, Math.floor(pts.length / 300));
  for (let i = pts.length - 1; i >= 0; i -= stride) {
    const p = pts[i];
    const tr = el("tr");
    tr.append(
      el("td", {}, new Date(p.t).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })),
      el("td", { class: "num" }, p.core_f == null ? "–" : fmtTemp(p.core_f, 1) + deg() +
        (p.probes && Object.keys(p.probes).length > 1
          ? " (" + Object.entries(p.probes).map(([sn, v]) => `${probeLabel(sn)} ${fmtTemp(v, 1)}`).join(", ") + ")" : "")),
      el("td", { class: "num" }, p.pit_f == null ? "–" : fmtTemp(p.pit_f, 1) + deg()),
      el("td", { class: "num" }, p.setpoint_f == null ? "–" : fmtTemp(p.setpoint_f) + deg()),
      el("td", { class: "num" }, p.fan_pct == null ? "–" : Math.round(p.fan_pct) + "%"),
    );
    rows.push(tr);
  }
  body.replaceChildren(...rows);
}

let drawPending = false;
function drawCharts() {
  if (drawPending) return;
  drawPending = true;
  requestAnimationFrame(() => {
    drawPending = false;
    drawTempChart();
    drawFanChart();
    if (hover) showHover(); // the crosshair was redrawn with the chart
    if ($("data-table").closest("details").open) drawTable();
  });
}

// Crosshair + one tooltip listing every series at the hovered time.
function nearest(pts, t) {
  let lo = 0, hi = pts.length - 1;
  while (hi - lo > 1) { const mid = (lo + hi) >> 1; if (pts[mid]._t < t) lo = mid; else hi = mid; }
  return Math.abs(pts[lo]._t - t) < Math.abs(pts[hi]._t - t) ? pts[lo] : pts[hi];
}

let hover = null; // where the pointer is over a chart: {chart, x, y}
function onHover(ev) {
  hover = { chart: ev.currentTarget, x: ev.clientX, y: ev.clientY };
  showHover();
}
function showHover() {
  const tc = charts.temp;
  const tip = $("tooltip");
  if (!tc) return;
  const rect = hover.chart.getBoundingClientRect();
  const x = hover.x - rect.left;
  const t = tc.t0 + (x - tc.pad.l) / (tc.W - tc.pad.l - tc.pad.r) * (tc.t1 - tc.t0);
  if (t < tc.pts[0]._t - 60e3 || t > tc.pts[tc.pts.length - 1]._t + 60e3) { hideHover(); return; }
  const p = nearest(tc.pts, t);
  for (const c of [charts.temp, charts.fan]) {
    if (!c) continue;
    const cx = c.xs(p._t);
    c.cross.setAttribute("x1", cx); c.cross.setAttribute("x2", cx); c.cross.setAttribute("visibility", "visible");
    for (const [dot, key] of c.dots) {
      if (p[key] == null) { dot.setAttribute("visibility", "hidden"); continue; }
      dot.setAttribute("cx", cx); dot.setAttribute("cy", c.ys(p[key])); dot.setAttribute("visibility", "visible");
    }
  }
  tip.replaceChildren(el("div", { class: "tt-time" }, new Date(p.t).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })));
  const row = (cls, name, val) => {
    const r = el("div", { class: "tt-row" });
    const n = el("span", { class: "tt-name" });
    n.append(el("i", { class: "lk " + cls }), document.createTextNode(name));
    r.append(n, el("b", {}, val));
    tip.append(r);
  };
  const sns = (charts.temp && charts.temp.serials) || [];
  if (!shown("meat")) { /* hidden */ } else if (sns.length > 1 && p.probes) {
    sns.forEach((sn, i) => { if (p.probes[sn] != null) row(i === 0 ? "lk-meat" : "lk-meat2", probeLabel(sn), fmtTemp(p.probes[sn], 1) + deg()); });
  } else if (p.core_f != null) row("lk-meat", "Meat", fmtTemp(p.core_f, 1) + deg());
  if (p.pit_f != null && shown("pit")) row("lk-pit", "Pit", fmtTemp(p.pit_f, 1) + deg());
  if (p.setpoint_f != null && shown("set")) row("lk-set", "Set point", fmtTemp(p.setpoint_f) + deg());
  if (p.fan_pct != null) row("lk-fan", "Fan", Math.round(p.fan_pct) + "%");
  // The estimate at that time, from the time-left line.
  const tc2 = charts.temp;
  tc2.trendDot.setAttribute("visibility", "hidden");
  tc2.deviceDot.setAttribute("visibility", "hidden");
  if (tc2.yr && tc2.trend.length) {
    const tp = nearest(tc2.trend, p._t);
    if (Math.abs(tp._t - p._t) <= 3 * 60e3) {
      row("lk-trend", "Est. done", fmtClock(tp.eta));
      tip.append(el("div", { class: "muted" }, `likely ${fmtRange(tp.lo, tp.hi)}`));
      tc2.trendDot.setAttribute("cx", tc2.xs(tp._t)); tc2.trendDot.setAttribute("cy", tc2.yr(tp.eta));
      tc2.trendDot.setAttribute("visibility", "visible");
    }
  }
  if (tc2.yr && tc2.dtrend.length) {
    const dp2 = nearest(tc2.dtrend, p._t);
    if (Math.abs(dp2._t - p._t) <= 3 * 60e3) {
      row("lk-device", "Combustion", fmtClock(dp2.eta));
      tc2.deviceDot.setAttribute("cx", tc2.xs(dp2._t)); tc2.deviceDot.setAttribute("cy", tc2.yr(dp2.eta));
      tc2.deviceDot.setAttribute("visibility", "visible");
    }
  }
  if (p.lid_open) tip.append(el("div", { class: "warn-text" }, "Lid open"));
  const pt = new Date(p.t).getTime();
  const sps = (ui.past ? ui.past.spritzes : ui.state && ui.state.spritzes) || [];
  const near = sps.find((x) => Math.abs(new Date(x).getTime() - pt) <= 3 * 60e3);
  if (near && shown("spritz")) tip.append(el("div", { class: "muted" }, "Spritz at " + fmtClock(near)));
  tip.hidden = false;
  const card = $("chart").closest(".card").getBoundingClientRect();
  // Keep the tooltip inside the card: flip left of / above the cursor near
  // the right or bottom edge.
  let left = hover.x - card.left + 14;
  if (left + tip.offsetWidth > card.width - 8) left = hover.x - card.left - tip.offsetWidth - 14;
  let top = hover.y - card.top + 14;
  if (top + tip.offsetHeight > card.height - 8) top = hover.y - card.top - tip.offsetHeight - 14;
  tip.style.left = Math.max(8, left) + "px";
  tip.style.top = Math.max(8, top) + "px";
}
function hideHover() {
  $("tooltip").hidden = true;
  for (const c of [charts.temp, charts.fan]) {
    if (!c) continue;
    c.cross.setAttribute("visibility", "hidden");
    for (const [dot] of c.dots) dot.setAttribute("visibility", "hidden");
    if (c.trendDot) c.trendDot.setAttribute("visibility", "hidden");
    if (c.deviceDot) c.deviceDot.setAttribute("visibility", "hidden");
  }
}

// ---------------------------------------------------------------------------
// History & model tables

async function loadHistory() {
  const cooks = await api("GET", "/api/cooks");
  const body = $("history-body");
  if (!cooks.length) {
    body.replaceChildren(el("tr", {}, null));
    body.firstChild.append(el("td", { colspan: 12, class: "muted" }, "No finished cooks yet. Your history appears here and trains the model."));
    return;
  }
  body.replaceChildren(...cooks.map((c) => {
    const tr = el("tr", { tabindex: 0 });
    const avgPit = c.analysis ? fmtTemp(c.analysis.avg_pit_f) + deg() : "–";
    const err = c.plan_err_pct == null ? "–" : `${c.plan_err_pct > 0 ? "+" : ""}${c.plan_err_pct.toFixed(0)}%`;
    const liveErr = (sc) => (sc && sc.n ? `${sc.mean_abs_pct.toFixed(0)}%` : "–");
    const acc = c.accuracy && c.accuracy.overall;
    const status = c.status === "discarded" ? "Discarded"
      : !c.target_reached_at ? "Not finished"
      : c.source === "sim" ? "Simulated"
      : c.skip_learning ? "Imported" // view and compare only
      : !c.analysis ? "Not learned" // too little usable data
      : c.source === "import" ? "Imported, learned"
      : "Learned";
    const del = el("button", { class: "btn btn-ghost", type: "button", "aria-label": "Delete cook" }, "Delete");
    del.addEventListener("click", async (ev) => {
      ev.stopPropagation();
      if (!confirm(`Delete "${c.name}" and its data? The model will retrain without it.`)) return;
      try {
        await api("DELETE", `/api/cooks/${c.id}`);
        await loadHistory();
      } catch (err) { alert("Couldn't delete the cook: " + err.message); }
    });
    const tdDel = el("td"); tdDel.append(del);
    // A plain download link: the server names the file and sends the CSV.
    const exp = el("a", { class: "btn btn-ghost", href: `/api/cooks/${c.id}/export.csv`, download: "", "aria-label": `Export "${c.name}" as CSV` }, "Export");
    exp.addEventListener("click", (ev) => ev.stopPropagation()); // don't open the cook too
    exp.addEventListener("keydown", (ev) => ev.stopPropagation());
    const tdExp = el("td"); tdExp.append(exp);
    tr.append(
      el("td", {}, fmtDate(c.started_at)),
      el("td", {}, c.name),
      el("td", {}, meatName(c.meat)),
      el("td", { class: "num" }, `${c.weight_lb} lb`),
      el("td", { class: "num" }, avgPit),
      el("td", { class: "num" }, c.actual_s == null ? "–" : fmtDur(c.actual_s)),
      el("td", { class: "num" }, err),
      el("td", { class: "num" }, liveErr(acc && acc.mise)),
      el("td", { class: "num" }, liveErr(acc && acc.combustion)),
      el("td", {}, status),
      tdExp,
      tdDel,
    );
    const open = () => viewPast(c.id);
    tr.addEventListener("click", open);
    tr.addEventListener("keydown", (ev) => { if (ev.key === "Enter") open(); });
    return tr;
  }));
}

async function loadMeats() {
  ui.meats = await api("GET", "/api/meats");
  $("f-meat").replaceChildren(...ui.meats.map((m) => el("option", { value: m.id }, m.name)));
  applyMeatDefaults();
}

async function viewPast(id) {
  let d;
  try { d = await api("GET", `/api/cooks/${id}`); } catch (err) { alert("Couldn't open that cook: " + err.message); return; }
  d.readings = d.readings || [];
  d.predictions = d.predictions || [];
  d.spritzes = d.spritzes || [];
  ui.past = d;
  $("viewing-past").hidden = false;
  $("past-name").textContent = `${d.cook.name} (${fmtDate(d.cook.started_at)})`;
  $("past-export").href = `/api/cooks/${d.cook.id}/export.csv`;
  renderSide();
  drawCharts();
  window.scrollTo({ top: 0, behavior: "smooth" });
}
$("back-live").addEventListener("click", () => {
  ui.past = null;
  $("viewing-past").hidden = true;
  renderSide();
  drawCharts();
});

// ---------------------------------------------------------------------------
// Start form

// How thick a cut usually is, for the cuts where measuring it helps the
// estimate; undefined for the rest.
function usualThickness(id) {
  const m = ui.meats.find((x) => x.id === id);
  return m && m.thickness_in;
}

function applyMeatDefaults() {
  const m = ui.meats.find((x) => x.id === $("f-meat").value);
  if (!m) return;
  $("f-weight").value = m.default_weight_lb;
  $("f-thick-row").hidden = !m.thickness_in;
  $("f-thick").value = "";
  $("f-thick").placeholder = m.thickness_in ? `usually ${m.thickness_in}` : "";
  $("f-target").value = Math.round(toUnit(m.target_f));
  $("f-pit").value = Math.round(toUnit(m.pit_f));
  updatePlan();
}

// A probe drawn small, tip on the left, with its eight sensors; the one it
// reads as its core (the coldest point along it) is filled in the probe's
// chart colour.
function probeGlyph(coreSensor, cls) {
  const g = svg("svg", { viewBox: "0 0 76 12", width: 76, height: 12, class: "probe-glyph", "aria-hidden": "true" });
  g.append(svg("path", { d: "M1 6 L9 2.5 H72 a3.5 3.5 0 0 1 0 7 H9 Z", class: "probe-body" }));
  g.append(svg("rect", { x: 60, y: 2.5, width: 15.5, height: 7, rx: 3.5, class: "probe-handle" }));
  for (let i = 1; i <= 8; i++) {
    const x = 9 + (i - 1) * 7.3;
    g.append(i === coreSensor
      ? svg("circle", { cx: x, cy: 6, r: 3.6, class: "probe-core " + cls })
      : svg("circle", { cx: x, cy: 6, r: 1.1, class: "probe-sensor" }));
  }
  return g;
}

const ordinal = (n) => n + (["th", "st", "nd", "rd"][n % 10 > 3 || Math.floor(n / 10) === 1 ? 0 : n % 10] || "th");

// The expanded Meat tile: every sensor of every probe, laid out like the
// probe itself (T1 at the tip ... T8 at the handle), with the low, high and
// average of each since the cook started.
function setProbeDetail(open) {
  ui.probeDetail = open;
  save("mise.probeDetail", open ? "1" : "0");
  $("btn-probe-detail").setAttribute("aria-expanded", String(open));
  $("btn-probe-detail").title = open ? "Hide sensors" : "Show every sensor";
  $("meat-tile").classList.toggle("is-open", open);
  $("probe-detail").hidden = !open;
  placeProbeNotch();
  if (ui.state) renderProbeDetail(ui.state);
}

// Point the panel's notch at the Meat tile it opened from.
function placeProbeNotch() {
  const panel = $("probe-detail");
  if (panel.hidden) return;
  const t = $("meat-tile").getBoundingClientRect();
  const p = panel.getBoundingClientRect();
  panel.style.setProperty("--notch-x", `${Math.round(t.left + t.width / 2 - p.left)}px`);
}

function tempParts(f) {
  if (f == null || !isFinite(f)) return ["--", ""];
  const [w, d] = fmtTemp(f, 1).split(".");
  return [w, d == null ? "" : d];
}

function renderProbeDetail(s) {
  if (!ui.probeDetail) return;
  const ds = s.probe_details || [];
  const body = $("pd-body");
  if (ds.length === 0) {
    body.replaceChildren(el("p", { class: "muted pd-empty" }, "No probe heard in the last minute."));
    $("pd-since").textContent = "";
    return;
  }
  const since = ds.map((d) => new Date(d.since)).sort((a, b) => a - b)[0];
  $("pd-since").textContent = `▼ low · ▲ high · μ average, since ${s.cook ? "the cook started" : fmtClock(since)}`;
  const many = ds.length > 1;
  body.replaceChildren(...ds.map((d, i) => {
    const name = d.probe_id ? `Probe ${d.probe_id}` : `Probe …${d.serial.slice(-4)}`;
    const status = d.not_inserted ? "Not inserted"
      : s.cook && !d.in_cook ? "Not in this cook"
      : many && d.driving ? "In the meat · coldest" : "In the meat";
    const head = el("div", { class: "pd-head" });
    head.append(probeGlyph(d.core_sensor, i === 0 ? "c1" : "c2"), el("strong", {}, name), el("span", { class: "muted" }, status));
    if (d.battery_low) head.append(el("span", { class: "probe-badge muted-badge" }, "⚠ Battery low"));
    const grid = el("div", { class: "pd-grid" });
    for (let k = 0; k < 8; k++) {
      const n = k + 1;
      const role = n === d.core_sensor ? "core" : n === d.ambient_sensor ? "ambient" : n === d.surface_sensor ? "surface" : "";
      const cell = el("div", { class: "pd-cell" + (role ? " role-" + role : "") });
      const top = el("div", { class: "pd-top" });
      top.append(el("span", { class: "pd-t" }, `T${n}`));
      if (role) top.append(el("span", { class: "pd-role" }, { core: "Core", surface: "Surface", ambient: "Ambient" }[role]));
      const [w, frac] = tempParts(d.temps_f[k]);
      const val = el("div", { class: "pd-val" });
      val.append(document.createTextNode(w));
      if (frac) val.append(el("sup", {}, frac));
      const stats = el("dl", { class: "pd-stats" });
      for (const [sym, label, v] of [["▼", "Low", d.min_f[k]], ["▲", "High", d.max_f[k]], ["μ", "Average", d.mean_f[k]]]) {
        const dt = el("dt", { title: label });
        dt.append(el("span", { "aria-hidden": "true" }, sym), el("span", { class: "vh" }, label));
        stats.append(dt, el("dd", {}, fmtTemp(v)));
      }
      const main = el("div", { class: "pd-main" });
      main.append(val, stats);
      cell.append(top, main);
      grid.append(cell);
    }
    const block = el("div", { class: "pd-probe" });
    block.append(head, grid);
    return block;
  }));
}

// The probe rows in the Meat tile: one quiet line for a single probe, a
// line per probe (temperature, core sensor, which is coldest) for several.
function renderMeatProbes(c) {
  const box = $("meat-probes");
  const many = c.probes && c.probes.length > 1;
  const rows = many
    ? c.probes.slice().sort((a, b) => (a.probe_id || 9) - (b.probe_id || 9))
    : c.meat_f != null ? [{ serial: c.probe_serial, probe_id: c.probe_id, core_sensor: c.core_sensor, driving: true }] : [];
  box.replaceChildren(...rows.map((p, i) => {
    const name = p.probe_id ? `Probe ${p.probe_id}` : `…${(p.serial || "").slice(-4)}`;
    const row = el("div", { class: "probe-row" + (many && p.driving ? " is-driving" : "") });
    if (p.core_sensor) {
      row.title = `${name} reads its core at T${p.core_sensor}, the ${ordinal(p.core_sensor)} sensor from the tip`;
    }
    row.append(el("span", { class: "probe-name" }, many ? `P${p.probe_id || "?"}` : name));
    if (many) row.append(el("span", { class: "probe-temp" }, `${fmtTemp(p.core_f)}°`));
    if (p.core_sensor) {
      row.append(probeGlyph(p.core_sensor, i === 0 || !many ? "c1" : "c2"), el("span", { class: "probe-t" }, `T${p.core_sensor}`));
    }
    if (c.not_inserted) {
      if (!many || i === 0) row.append(el("span", { class: "probe-badge muted-badge" }, "Not in meat"));
    } else if (many && p.driving) row.append(el("span", { class: "probe-badge" }, "Coldest"));
    return row;
  }));
}

function formRequest() {
  return {
    meat: $("f-meat").value,
    weight_lb: parseFloat($("f-weight").value),
    thickness_in: parseFloat($("f-thick").value) || 0,
    target_f: fromUnit(parseFloat($("f-target").value)),
    pit_f: fromUnit(parseFloat($("f-pit").value)),
    name: $("f-name").value,
  };
}

let planTimer = null;
function updatePlan() {
  clearTimeout(planTimer);
  planTimer = setTimeout(async () => {
    const box = $("plan-box");
    try {
      const e = await api("POST", "/api/plan", formRequest());
      box.replaceChildren();
      box.append(document.createTextNode("Estimated cook: "), el("strong", {}, fmtDur(e.remaining_s)));
      box.append(el("br"), document.createTextNode(`Likely ${fmtDur(e.p10_s)} to ${fmtDur(e.p90_s)}. If you start now, done around ${fmtClock(e.eta)}.`));
      if (e.stall_expected_min > 0) box.append(el("br"), document.createTextNode(`Includes about ${fmtDur(e.stall_expected_min * 60)} of stall.`));
      if (pullOf(e) != null) {
        box.append(el("br"), document.createTextNode("Pull at "), el("strong", {}, `${fmtTemp(e.pull_f)}${deg()}`),
          document.createTextNode(`: it should coast about ${fmtDelta(e.carryover_f)}${deg()} to ${fmtTemp(e.final_f)}${deg()} while resting.`));
      }
      for (const w of e.warnings || []) box.append(el("br"), el("span", { class: "warn-text" }, w));
    } catch (err) {
      box.textContent = err.message;
    }
  }, 200);
}

$("f-meat").addEventListener("change", applyMeatDefaults);
for (const id of ["f-weight", "f-thick", "f-target", "f-pit"]) $(id).addEventListener("input", updatePlan);

$("start-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  $("start-err").textContent = "";
  try {
    await api("POST", "/api/cooks", formRequest());
    ui.series = [];
    $("f-name").value = "";
    await refresh();
  } catch (err) {
    $("start-err").textContent = err.message;
  }
});

$("c-thick").addEventListener("change", async () => {
  const cook = ui.state && ui.state.cook;
  if (!cook) return;
  try {
    await api("PATCH", `/api/cooks/${cook.id}`, { thickness_in: parseFloat($("c-thick").value) || 0 });
    await refresh();
  } catch (err) {
    $("c-thick").value = cook.thickness_in || "";
    alert(err.message);
  }
});

let undoTimer = null;
$("btn-spritz").addEventListener("click", async () => {
  const b = $("btn-spritz");
  b.disabled = true;
  try {
    const before = ((ui.state && ui.state.spritzes) || []).length;
    await api("POST", "/api/cook/spritz");
    await refresh();
    const sp = (ui.state && ui.state.spritzes) || [];
    const added = sp.length > before;
    // A tap within 2 minutes of the last spritz is treated as a double tap.
    $("spritz-msg").textContent = added ? "Spritz added at" : "Already added a spritz at";
    $("spritz-time").textContent = sp.length ? fmtClock(sp[sp.length - 1]) : "";
    $("spritz-undo").hidden = false;
    if (added || !undoTimer) {
      clearTimeout(undoTimer);
      undoTimer = setTimeout(() => { $("spritz-undo").hidden = true; undoTimer = null; }, 15000);
    }
  } catch (err) { alert(err.message); } finally { b.disabled = false; }
});
$("btn-undo-spritz").addEventListener("click", async () => {
  clearTimeout(undoTimer);
  undoTimer = null;
  $("spritz-undo").hidden = true;
  try { await api("DELETE", "/api/cook/spritz"); await refresh(); } catch (err) { alert(err.message); }
});
$("btn-wrap").addEventListener("click", async () => {
  try { await api("POST", "/api/cook/wrap"); await refresh(); } catch (err) { alert(err.message); }
});
$("btn-finish").addEventListener("click", async () => {
  const s = ui.state;
  const msg = s.cook && s.cook.target_reached_at
    ? "Finish this cook? It will be saved and used to improve future estimates."
    : "The target temperature hasn't been reached. Finish anyway? (It will be saved but won't train the model.)";
  if (!confirm(msg)) return;
  try { await api("POST", "/api/cook/finish", { discard: false }); await afterFinish(); } catch (err) { alert(err.message); }
});
$("btn-discard").addEventListener("click", async () => {
  if (!confirm("Discard this cook? It is kept in history but never used for learning.")) return;
  try { await api("POST", "/api/cook/finish", { discard: true }); await afterFinish(); } catch (err) { alert(err.message); }
});
async function afterFinish() {
  ui.series = [];
  await Promise.all([refresh(), loadHistory()]);
}

// ---------------------------------------------------------------------------
// Units

function setUnit(u, rerender = true) {
  // Convert what's typed in the form (keeping the user's own values).
  const inF = {};
  for (const id of ["f-target", "f-pit"]) {
    const v = parseFloat($(id).value);
    if (Number.isFinite(v)) inF[id] = fromUnit(v); // in the old unit
  }
  ui.unit = u;
  save("mise.unit", u);
  $("unit-f").classList.toggle("on", u === "F");
  $("unit-c").classList.toggle("on", u === "C");
  for (const n of document.querySelectorAll(".u-deg")) n.textContent = deg();
  for (const [id, f] of Object.entries(inF)) $(id).value = Math.round(toUnit(f));
  if (!rerender) return;
  renderTiles(); renderSide(); drawCharts(); loadHistory().catch(() => {});
  if (ui.meats.length) updatePlan();
}
$("unit-f").addEventListener("click", () => setUnit("F"));
$("unit-c").addEventListener("click", () => setUnit("C"));

// ---------------------------------------------------------------------------
// Live updates

async function refresh() {
  const [state, series, preds] = await Promise.all([api("GET", "/api/state"), api("GET", "/api/series"), api("GET", "/api/predictions")]);
  ui.state = state;
  ui.series = series || [];
  ui.preds = preds || [];
  renderTiles(); renderSide(); drawCharts();
}

// What the charts take from the live state, apart from the readings: they
// are redrawn when this changes, not on every update (one a second).
function chartKey(s) {
  const min = (t) => (t ? Math.round(new Date(t).getTime() / 60e3) : null);
  const c = s.cook, e = s.estimate, d = s.combustion;
  return JSON.stringify([s.connected, s.spritzes,
    c && [c.id, c.target_f],
    e && [e.phase, min(e.eta), min(e.eta_early), min(e.eta_late), pullOf(e), e.stall_started_at, e.stall_ended_at],
    d && min(d.eta)]);
}

let es = null;
let reconnectTimer = null;
let hadCook = null; // the last cook heard of (0: none), kept across reconnects
let drawnKey = "";
function connect() {
  clearTimeout(reconnectTimer);
  if (es) es.close();
  es = new EventSource("/api/events");
  es.addEventListener("state", (ev) => {
    const s = JSON.parse(ev.data);
    const cookId = s.cook ? s.cook.id : 0;
    if (hadCook !== null && hadCook !== cookId) { refresh(); loadHistory(); }
    hadCook = cookId;
    ui.state = s;
    renderTiles(); renderSide();
    const key = chartKey(s);
    if (!ui.past && key !== drawnKey) drawCharts();
    drawnKey = key;
  });
  es.addEventListener("point", (ev) => {
    const p = JSON.parse(ev.data);
    // Skip a point already in the series (it can arrive while refresh() is
    // fetching the same data after a reconnect).
    const last = ui.series[ui.series.length - 1];
    if (last && new Date(p.t).getTime() <= new Date(last.t).getTime()) return;
    ui.series.push(p);
    if (!ui.state || !ui.state.cook) {
      const cut = Date.now() - 3 * 3600e3;
      while (ui.series.length && new Date(ui.series[0].t).getTime() < cut && ui.state && ui.state.source !== "sim") ui.series.shift();
    }
    if (!ui.past) drawCharts();
  });
  es.addEventListener("prediction", (ev) => {
    const p = JSON.parse(ev.data);
    const last = ui.preds[ui.preds.length - 1];
    if (!last || new Date(p.t).getTime() > new Date(last.t).getTime()) ui.preds.push(p);
    if (!ui.past) drawCharts();
  });
  es.onerror = () => {
    $("conn").className = "pill pill-off";
    if (es.readyState === EventSource.CLOSED) {
      // The browser gave up (e.g. the server returned an error): retry ourselves.
      $("conn-text").textContent = "Disconnected; retrying…";
      reconnectTimer = setTimeout(connect, 5000);
    } else {
      $("conn-text").textContent = "Reconnecting to server…";
    }
  };
  es.onopen = () => refresh().catch(() => {});
}

// A phone or laptop that was asleep may hold a connection that is dead or far
// behind: start a new one, which reloads everything.
let hiddenAt = 0;
document.addEventListener("visibilitychange", () => {
  if (document.hidden) hiddenAt = Date.now();
  else if (hiddenAt && Date.now() - hiddenAt > 30e3) connect();
});

for (const id of ["chart", "fan-chart"]) {
  $(id).addEventListener("pointermove", onHover);
  $(id).addEventListener("pointerleave", () => { hover = null; hideHover(); });
}
$("data-table").closest("details").addEventListener("toggle", drawTable);
new ResizeObserver(() => drawCharts()).observe($("chart"));

// Full-screen chart: the browser's fullscreen where available, else (e.g.
// iPhone Safari) the card fills the window. Esc or the button exits.
function setExpanded(on) {
  const card = $("chart-card");
  if (card.classList.contains("expanded") === on) return;
  card.classList.toggle("expanded", on);
  document.body.classList.toggle("chart-open", on);
  const b = $("btn-expand");
  b.setAttribute("aria-pressed", String(on));
  $("expand-label").textContent = on ? "Exit full screen" : "Full screen";
  $("tooltip").hidden = true;
  if (on && card.requestFullscreen && !document.fullscreenElement) {
    card.requestFullscreen().catch(() => {}); // overlay still works if refused
  } else if (!on && document.fullscreenElement) {
    document.exitFullscreen().catch(() => {});
  }
}
// Legend toggles: each item switches its line on or off.
for (const b of document.querySelectorAll(".legend .lg")) {
  b.setAttribute("aria-pressed", String(shown(b.dataset.series)));
  b.addEventListener("click", () => {
    const k = b.dataset.series;
    if (ui.hidden.has(k)) ui.hidden.delete(k); else ui.hidden.add(k);
    save("mise.hidden", JSON.stringify([...ui.hidden]));
    b.setAttribute("aria-pressed", String(shown(k)));
    hideHover();
    drawCharts();
  });
}
$("btn-expand").addEventListener("click", () => setExpanded(!$("chart-card").classList.contains("expanded")));
$("btn-probe-detail").addEventListener("click", () => setProbeDetail(!ui.probeDetail));
$("pd-close").addEventListener("click", () => { setProbeDetail(false); $("btn-probe-detail").focus(); });
window.addEventListener("resize", placeProbeNotch);
document.addEventListener("fullscreenchange", () => { if (!document.fullscreenElement) setExpanded(false); });
document.addEventListener("keydown", (ev) => { if (ev.key === "Escape") setExpanded(false); });

(async function init() {
  setUnit(ui.unit, false);
  setProbeDetail(ui.probeDetail || location.hash === "#sensors");
  try {
    await loadMeats();
    await Promise.all([refresh(), loadHistory()]);
  } catch (err) {
    $("conn").className = "pill pill-off";
    $("conn-text").textContent = "Can't reach the server";
    console.error(err);
  }
  connect(); // keeps retrying, and refreshes once connected
})();
