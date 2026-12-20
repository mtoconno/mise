-- Cooks imported from someone else's export are kept for viewing and
-- comparison but, unless asked, don't train this install's model.
ALTER TABLE cooks ADD COLUMN skip_learning INTEGER NOT NULL DEFAULT 0;
