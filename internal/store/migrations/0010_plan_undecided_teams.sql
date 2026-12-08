-- The menu and the next-step hint read this count without unlocking the
-- sealed plan. NULL is a plan made before the count was kept.
ALTER TABLE plan_versions ADD COLUMN undecided_teams INTEGER;
