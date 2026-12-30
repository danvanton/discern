-- What a history event is counted under in the metrics (decision D119): the
-- failure's kind when a job failed, the selector's confidence when the
-- titles were chosen, '' otherwise. A job keeps only its latest failure and
-- selection, so only the latest event of each can be filled in for jobs from
-- before this migration; the others are counted as unknown.
ALTER TABLE job_events ADD COLUMN detail TEXT NOT NULL DEFAULT '';
UPDATE job_events SET detail = COALESCE((SELECT json_extract(failure, '$.kind') FROM jobs
        WHERE jobs.id = job_events.job_id AND jobs.state = 'failed'), '')
    WHERE to_state = 'failed'
      AND id = (SELECT max(id) FROM job_events e WHERE e.job_id = job_events.job_id AND e.to_state = 'failed');
UPDATE job_events SET detail = COALESCE((SELECT json_extract(selection, '$.confidence') FROM jobs
        WHERE jobs.id = job_events.job_id), '')
    WHERE from_state = 'selecting' AND to_state IN ('needs_you', 'ripping')
      AND id = (SELECT max(id) FROM job_events e WHERE e.job_id = job_events.job_id
                AND e.from_state = 'selecting' AND e.to_state IN ('needs_you', 'ripping'));
