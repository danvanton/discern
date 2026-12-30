package store

import (
	"context"

	"github.com/danvanton/discern/internal/jobs"
)

// What the metrics page counts (decision D118). Jobs, their history and the
// rip attempts are never deleted, so counts made from them only go up, as a
// Prometheus counter must, and a restart doesn't reset them.

// Transitions returns every move in every job's history, with how long the
// job was in the state it left.
func (s *Store) Transitions(ctx context.Context) ([]jobs.Transition, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT from_state, to_state, detail,
		at - lag(at, 1, at) OVER (PARTITION BY job_id ORDER BY id)
		FROM job_events ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []jobs.Transition
	for rows.Next() {
		var t jobs.Transition
		var after int64
		if err := rows.Scan(&t.From, &t.To, &t.Detail, &after); err != nil {
			return nil, err
		}
		t.After = msDuration(after)
		out = append(out, t)
	}
	return out, rows.Err()
}

// StateCounts returns how many jobs are in each state; a state without jobs
// is left out.
func (s *Store) StateCounts(ctx context.Context) (map[jobs.State]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT state, count(*) FROM jobs GROUP BY state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[jobs.State]int{}
	for rows.Next() {
		var st jobs.State
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// AttemptCounts returns how many rip attempts there were by strategy and
// result: the keys have only those two fields set.
func (s *Store) AttemptCounts(ctx context.Context) (map[jobs.Attempt]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT strategy, result, count(*) FROM rip_attempts GROUP BY strategy, result`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[jobs.Attempt]int{}
	for rows.Next() {
		var a jobs.Attempt
		var n int
		if err := rows.Scan(&a.Strategy, &a.Result, &n); err != nil {
			return nil, err
		}
		out[a] = n
	}
	return out, rows.Err()
}
