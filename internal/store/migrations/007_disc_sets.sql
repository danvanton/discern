-- Movies split across discs (DESIGN section 6, decisions D74-D81).
--
-- A set ties the discs of one movie together: one job per disc (D76),
-- found by movie and part count (D78). closed is '' while parts are still
-- coming, 'done' once the joined file is imported, 'cancelled' when the set
-- was cancelled (D80).
CREATE TABLE disc_sets (
    id         INTEGER PRIMARY KEY,
    tmdb_id    INTEGER NOT NULL,
    parts      INTEGER NOT NULL,
    closed     TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL            -- Unix time, milliseconds, UTC
) STRICT;

CREATE INDEX disc_sets_open ON disc_sets (tmdb_id) WHERE closed = '';

-- A job's place in a set: NULL for a disc that is the whole movie.
ALTER TABLE jobs ADD COLUMN set_id INTEGER REFERENCES disc_sets (id);
ALTER TABLE jobs ADD COLUMN part INTEGER;

-- One live disc per part number (D77): a second disc claiming a part that
-- is already in is refused, and the user chooses which to keep.
CREATE UNIQUE INDEX jobs_one_disc_per_part
    ON jobs (set_id, part)
    WHERE set_id IS NOT NULL AND state <> 'cancelled';

-- One part joins a set, the last to arrive (D76). Two parts verified at the
-- same moment on two drives can both find the set complete; only one gets
-- to join it.
CREATE UNIQUE INDEX jobs_one_joining_per_set
    ON jobs (set_id)
    WHERE state = 'joining';

-- A part waiting for the rest of its set, joining it, or importing the
-- joined file doesn't hold its drive: its disc is done, and the next disc
-- goes in the same drive. The list must match jobs.State.Active; a test
-- checks it. Importing holds the drive for a disc that is the whole movie.
DROP INDEX jobs_one_active_per_drive;
CREATE UNIQUE INDEX jobs_one_active_per_drive
    ON jobs (drive)
    WHERE state NOT IN ('done', 'failed', 'cancelled', 'waiting_for_set', 'joining')
      AND NOT (state = 'importing' AND set_id IS NOT NULL);
