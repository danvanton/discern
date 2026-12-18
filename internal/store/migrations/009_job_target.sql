-- Import targets (decisions D96, D104): where a job imports, 'radarr' or
-- 'library', taken when the job is approved or auto-import decides to rip
-- it. '' before then. Every job approved before this migration was
-- Radarr's; one still waiting takes its target when it is approved.
ALTER TABLE jobs ADD COLUMN target TEXT NOT NULL DEFAULT '';
UPDATE jobs SET target = 'radarr'
    WHERE state NOT IN ('detected', 'scanning', 'identifying', 'selecting', 'needs_you');
