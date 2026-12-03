-- Contact plans share a history even when all items are read-only. Distinguish
-- that history from identity reviews without rewriting sealed plans or receipts.
ALTER TABLE plan_versions ADD COLUMN contact_plan BOOLEAN NOT NULL DEFAULT 0;
UPDATE plan_versions SET contact_plan = 1
WHERE contact_preview OR jsm_read IN (
    SELECT id FROM snapshot_reads WHERE readers GLOB 'contacts@[0-9]*' AND instr(readers, ',') = 0
);
