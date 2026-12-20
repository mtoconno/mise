-- The Combustion probe's own prediction is recorded beside mise's (never
-- mixed into it), with the temperature it was counting down to and its
-- state, so the two can be compared during and after the cook.
ALTER TABLE predictions ADD COLUMN device_set_point_f REAL;
ALTER TABLE predictions ADD COLUMN device_state TEXT;
