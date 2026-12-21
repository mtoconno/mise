-- How thick the meat is at its thickest part, bone not counted, in inches.
-- 0: not measured.
ALTER TABLE cooks ADD COLUMN thickness_in REAL NOT NULL DEFAULT 0;

-- The correction model learned from every cook (one row).
CREATE TABLE correction_model (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    model_json TEXT    NOT NULL,
    updated_at INTEGER NOT NULL
);
