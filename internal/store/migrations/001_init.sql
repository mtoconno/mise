CREATE TABLE cooks (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    name               TEXT    NOT NULL DEFAULT '',
    meat               TEXT    NOT NULL,
    weight_lb          REAL    NOT NULL,
    target_f           REAL    NOT NULL,
    pit_f              REAL    NOT NULL,
    probe_serial       TEXT    NOT NULL DEFAULT '',
    source             TEXT    NOT NULL DEFAULT 'ble',
    status             TEXT    NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'completed', 'discarded')),
    notes              TEXT    NOT NULL DEFAULT '',
    started_at         INTEGER NOT NULL,
    wrapped_at         INTEGER,
    target_reached_at  INTEGER,
    ended_at           INTEGER,
    initial_estimate_s REAL,
    analysis_json      TEXT
);
CREATE UNIQUE INDEX cooks_one_active ON cooks (status) WHERE status = 'active';
CREATE INDEX cooks_meat ON cooks (meat, status, started_at);

CREATE TABLE readings (
    cook_id    INTEGER NOT NULL REFERENCES cooks (id) ON DELETE CASCADE,
    ts         INTEGER NOT NULL,
    pit_f      REAL,
    core_f     REAL,
    surface_f  REAL,
    ambient_f  REAL,
    setpoint_f REAL,
    fan_pct    REAL,
    lid_open   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (cook_id, ts)
) WITHOUT ROWID;

CREATE TABLE predictions (
    cook_id            INTEGER NOT NULL REFERENCES cooks (id) ON DELETE CASCADE,
    ts                 INTEGER NOT NULL,
    core_f             REAL    NOT NULL,
    progress           REAL    NOT NULL,
    phase              TEXT    NOT NULL,
    remaining_s        REAL    NOT NULL,
    p10_s              REAL    NOT NULL,
    p90_s              REAL    NOT NULL,
    model_remaining_s  REAL    NOT NULL,
    device_remaining_s REAL,
    PRIMARY KEY (cook_id, ts)
) WITHOUT ROWID;

CREATE TABLE model_params (
    meat        TEXT PRIMARY KEY,
    params_json TEXT    NOT NULL,
    updated_at  INTEGER NOT NULL
);
