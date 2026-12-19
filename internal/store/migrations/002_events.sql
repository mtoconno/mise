CREATE TABLE cook_events (
    cook_id INTEGER NOT NULL REFERENCES cooks (id) ON DELETE CASCADE,
    ts      INTEGER NOT NULL,
    kind    TEXT    NOT NULL,
    PRIMARY KEY (cook_id, kind, ts)
) WITHOUT ROWID;

CREATE TABLE animal_factors (
    animal       TEXT PRIMARY KEY,
    factors_json TEXT    NOT NULL,
    updated_at   INTEGER NOT NULL
);
