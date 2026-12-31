-- Extras: titles kept beside the film (DESIGN section 5, decisions
-- D121-D126), as a JSON list of what the user approved and how each went.
-- NULL for a job without any, as every job before this migration.
ALTER TABLE jobs ADD COLUMN extras TEXT;
