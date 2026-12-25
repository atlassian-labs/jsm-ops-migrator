-- Run engine: a plan can reuse either side, and more snapshots can arrive before apply.
-- Older runs have no reliable boundary. Require new reads after upgrade
-- before using their activation evidence to recheck a schedule.
ALTER TABLE runs ADD COLUMN last_read_at_start INTEGER NOT NULL DEFAULT 0;
UPDATE runs SET last_read_at_start = (SELECT COALESCE(MAX(id), 0) FROM snapshot_reads);
