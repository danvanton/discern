-- Which cut the job's title is ("Director's Cut"), confirmed or typed on
-- approval (decision D110). '' for none, and for every job before this
-- migration.
ALTER TABLE jobs ADD COLUMN edition TEXT NOT NULL DEFAULT '';
