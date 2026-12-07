-- What a plan version was made with: who grants JSM access, the stakeholders
-- to include, the side that was read and the kind of plan. The review starts
-- a new plan from it, so that planning again repeats the plan on screen. It is
-- sealed, as the plan is. NULL identifies a version made before plans
-- recorded it.
ALTER TABLE plan_versions ADD COLUMN made_with BLOB;
