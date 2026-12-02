-- Keep the review the operator last opened separate from the latest version
-- of each kind. Existing version numbers, hashes and approvals stay valid.
ALTER TABLE plan_versions ADD COLUMN contact_preview BOOLEAN NOT NULL DEFAULT 0;
ALTER TABLE plan_versions ADD COLUMN last_selected INTEGER NOT NULL DEFAULT 0;
UPDATE plan_versions SET last_selected = version;
-- Earlier read-only contact previews used these snapshot formats. Later
-- contact writers need their own explicit kind, including zero-call plans.
UPDATE plan_versions SET contact_preview = 1 WHERE calls = 0 AND jsm_read IN (
    SELECT id FROM snapshot_reads WHERE readers IN ('contacts@0','contacts@1','contacts@2','contacts@3','contacts@4')
);
