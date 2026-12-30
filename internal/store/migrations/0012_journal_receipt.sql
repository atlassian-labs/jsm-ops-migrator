-- Evidence captured at the time of a successful call cannot be inferred
-- by looking up its target later. Older calls have no such evidence.
ALTER TABLE journal ADD COLUMN receipt BLOB;
