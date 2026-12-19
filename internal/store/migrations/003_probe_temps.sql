-- Per-probe core temperatures for cooks using more than one probe in the same
-- meat (JSON object: serial -> core F). core_f stays the coldest probe, which
-- drives the estimate. NULL for single-probe points.
ALTER TABLE readings ADD COLUMN probes_json TEXT;
