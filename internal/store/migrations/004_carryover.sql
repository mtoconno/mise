-- Whether the cook ends at a pull temperature below the target, leaving the
-- carryover while resting to finish it (1), or at the target itself (0).
ALTER TABLE cooks ADD COLUMN carryover INTEGER NOT NULL DEFAULT 0;
