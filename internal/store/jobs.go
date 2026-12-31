package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// The store implements the engine's interface; this line makes the compiler
// check that.
var _ jobs.Store = (*Store)(nil)

// The set's part count comes from disc_sets: a job only stores its set and
// its part number.
const jobColumns = `id, drive, state, disc, movie, titles, selection, languages, failure, note, failed_in, strategy, target, edition, extras, progress, created_at, updated_at,
	set_id, part, (SELECT parts FROM disc_sets WHERE disc_sets.id = jobs.set_id)`

func (s *Store) CreateJob(ctx context.Context, drive string) (*jobs.Job, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // no-op after Commit
	res, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (drive, state, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		drive, jobs.Detected, ms(now), ms(now))
	if isUniqueViolation(err) {
		return nil, fmt.Errorf("%w: %s", jobs.ErrDriveBusy, drive)
	}
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := addEvent(ctx, tx, id, now, "", jobs.Detected, "", ""); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &jobs.Job{ID: id, Drive: drive, State: jobs.Detected, Titles: []int{}, CreatedAt: now, UpdatedAt: now}, nil
}

func (s *Store) Job(ctx context.Context, id int64) (*jobs.Job, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id)
	j, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %d", jobs.ErrNotFound, id)
	}
	return j, err
}

// inactiveStates are the states jobs.State.Active rejects. ActiveJobs builds
// its query from this list, so Go is the one source for it; the partial index
// in migrations/001_jobs.sql has to spell it out, and a test checks the two
// agree.
var inactiveStates = func() []any {
	var out []any
	for _, st := range jobs.AllStates() {
		if !st.Active() {
			out = append(out, st)
		}
	}
	return out
}()

// ActiveJobs reads every matching row before returning, so no query is left
// open on the store's single connection (see Open).
func (s *Store) ActiveJobs(ctx context.Context) ([]*jobs.Job, error) {
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(inactiveStates)), ", ")
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE state NOT IN (`+marks+`) ORDER BY id`, inactiveStates...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*jobs.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// RecentJobs returns up to limit jobs that are no longer active (done,
// failed or cancelled, and the parts waiting for or joining their set, which
// hold no drive), most recently changed first, for the dashboard's list.
func (s *Store) RecentJobs(ctx context.Context, limit int) ([]*jobs.Job, error) {
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(inactiveStates)), ", ")
	args := append(append([]any{}, inactiveStates...), limit)
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE state IN (`+marks+`) ORDER BY updated_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*jobs.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// RecordAttempt adds a rip attempt to the strategy history (decision D66).
func (s *Store) RecordAttempt(ctx context.Context, a jobs.Attempt) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO rip_attempts (disc, makemkv, strategy, result, job_id, at) VALUES (?, ?, ?, ?, ?, ?)`,
		a.Disc, a.MakeMKV, a.Strategy, a.Result, a.JobID, ms(s.now()))
	return err
}

// LastResult returns the latest attempt's result for a disc, MakeMKV
// version and strategy, or "" if there was none; a failed one only if there
// is no other.
func (s *Store) LastResult(ctx context.Context, disc, makemkv string, st jobs.Strategy) (string, error) {
	var result string
	err := s.db.QueryRowContext(ctx,
		`SELECT result FROM rip_attempts WHERE disc = ? AND makemkv = ? AND strategy = ?
		ORDER BY result = ?, id DESC LIMIT 1`, // failed attempts last
		disc, makemkv, st, jobs.AttemptFailed).Scan(&result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return result, err
}

// OpenSet finds the open set for a movie with this many parts, or starts
// one (decision D78), in one transaction so two discs can't start two sets.
func (s *Store) OpenSet(ctx context.Context, tmdbID, parts int) (int64, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id, parts FROM disc_sets WHERE tmdb_id = ? AND closed = '' ORDER BY id`, tmdbID)
	if err != nil {
		return 0, false, err
	}
	type open struct {
		id    int64
		parts int
	}
	var found []open
	for rows.Next() {
		var o open
		if err := rows.Scan(&o.id, &o.parts); err != nil {
			rows.Close()
			return 0, false, err
		}
		found = append(found, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	switch {
	case len(found) > 1:
		return 0, false, fmt.Errorf("%w: TMDb %d has %d open sets", jobs.ErrSetUnsure, tmdbID, len(found))
	case len(found) == 1 && found[0].parts != parts:
		return 0, false, fmt.Errorf("%w: TMDb %d's open set has %d parts, not %d", jobs.ErrSetUnsure, tmdbID, found[0].parts, parts)
	case len(found) == 1:
		return found[0].id, false, nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO disc_sets (tmdb_id, parts, created_at) VALUES (?, ?, ?)`, tmdbID, parts, ms(s.now()))
	if err != nil {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	return id, true, tx.Commit()
}

// SetJobs returns a set's jobs that aren't cancelled, by part number.
func (s *Store) SetJobs(ctx context.Context, set int64) ([]*jobs.Job, error) {
	return s.jobsWhere(ctx, `set_id = ? AND state <> ? ORDER BY part, id`, set, jobs.Cancelled)
}

// WaitingJobs returns the parts waiting for the rest of their set or
// joining it.
func (s *Store) WaitingJobs(ctx context.Context) ([]*jobs.Job, error) {
	return s.jobsWhere(ctx, `state IN (?, ?) ORDER BY id`, jobs.WaitingForSet, jobs.Joining)
}

// CloseSet marks a set imported or cancelled.
func (s *Store) CloseSet(ctx context.Context, set int64, cancelled bool) error {
	closed := "done"
	if cancelled {
		closed = "cancelled"
	}
	_, err := s.db.ExecContext(ctx, `UPDATE disc_sets SET closed = ? WHERE id = ?`, closed, set)
	return err
}

// jobsWhere reads every job matching where, reading all rows before it
// returns, so no query is left open on the store's single connection.
func (s *Store) jobsWhere(ctx context.Context, where string, args ...any) ([]*jobs.Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*jobs.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Ping checks the database answers, for the health check.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// TrialTally counts the trial discs the user has approved (decision D62):
// those approved as Discern would have done, and the jobs approved
// otherwise. It reads the saved selections' "trial" and "agreed" fields.
func (s *Store) TrialTally(ctx context.Context) (jobs.TrialTally, error) {
	var t jobs.TrialTally
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, json_extract(selection, '$.agreed') FROM jobs
		WHERE json_extract(selection, '$.trial') = 1 AND json_extract(selection, '$.agreed') IS NOT NULL
		ORDER BY id DESC`)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var agreed bool
		if err := rows.Scan(&id, &agreed); err != nil {
			return t, err
		}
		if agreed {
			t.Agreed++
		} else {
			t.Differed = append(t.Differed, id)
		}
	}
	return t, rows.Err()
}

func (s *Store) Move(ctx context.Context, j *jobs.Job, to jobs.State, note string) error {
	disc, err := jsonOrNull(j.Disc)
	if err != nil {
		return err
	}
	movie, err := jsonOrNull(j.Movie)
	if err != nil {
		return err
	}
	titles, err := json.Marshal(nonNil(j.Titles))
	if err != nil {
		return err
	}
	selection, err := jsonOrNull(j.Selection)
	if err != nil {
		return err
	}
	langs, err := jsonOrNull(j.Languages)
	if err != nil {
		return err
	}
	failure, err := jsonOrNull(j.Failure)
	if err != nil {
		return err
	}
	extras, err := extrasJSON(j.Extras)
	if err != nil {
		return err
	}
	var set, part sql.NullInt64
	if j.Part != nil {
		set = sql.NullInt64{Int64: j.Part.Set, Valid: true}
		part = sql.NullInt64{Int64: int64(j.Part.Number), Valid: true}
	}
	now := s.now()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// "AND state = ?" is the compare-and-swap: the update only happens if
	// nobody moved the job since j was read.
	// Progress is deliberately not written here: only SetProgress writes it,
	// so a Move from an older copy of the job can't undo a newer value.
	res, err := tx.ExecContext(ctx, `UPDATE jobs
		SET state = ?, disc = ?, movie = ?, titles = ?, selection = ?, languages = ?, failure = ?, note = ?, failed_in = ?,
		    strategy = ?, target = ?, edition = ?, extras = ?, set_id = ?, part = ?, updated_at = ?
		WHERE id = ? AND state = ?`,
		to, disc, movie, string(titles), selection, langs, failure, j.Note, j.FailedIn, j.Strategy, j.Target, j.Edition, extras, set, part, ms(now),
		j.ID, j.State)
	if isUniqueViolation(err) {
		// Three unique indexes guard jobs; SQLite names the columns of the
		// one that refused.
		switch msg := err.Error(); {
		case strings.Contains(msg, "jobs.part"):
			return fmt.Errorf("%w: part %d", jobs.ErrPartTaken, part.Int64)
		case strings.Contains(msg, "jobs.set_id"):
			return fmt.Errorf("%w: set %d", jobs.ErrSetJoining, set.Int64)
		}
		return fmt.Errorf("%w: %s", jobs.ErrDriveBusy, j.Drive)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = ?)`, j.ID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %d", jobs.ErrNotFound, j.ID)
		}
		return fmt.Errorf("%w: job %d is no longer %s", jobs.ErrConflict, j.ID, j.State)
	}
	if err := addEvent(ctx, tx, j.ID, now, j.State, to, note, eventDetail(j, to)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	j.State, j.UpdatedAt = to, now
	return nil
}

func (s *Store) SetProgress(ctx context.Context, id int64, progress float64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET progress = ?, updated_at = ? WHERE id = ?`,
		progress, ms(s.now()), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: %d", jobs.ErrNotFound, id)
	}
	return nil
}

// SaveExtras writes how a job's extras went, with the diagnostics of one
// that stalled, only while it rips them: the
// state is part of the condition, as in Move, so a job that has moved on
// isn't changed.
func (s *Store) SaveExtras(ctx context.Context, j *jobs.Job) error {
	extras, err := extrasJSON(j.Extras)
	if err != nil {
		return err
	}
	failure, err := jsonOrNull(j.Failure)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET extras = ?, failure = ?, updated_at = ? WHERE id = ? AND state = ?`,
		extras, failure, ms(s.now()), j.ID, jobs.RippingExtras)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: job %d isn't ripping extras", jobs.ErrConflict, j.ID)
	}
	return nil
}

// extrasJSON stores no extras as SQL NULL.
func extrasJSON(extras []jobs.Extra) (sql.NullString, error) {
	if len(extras) == 0 {
		return sql.NullString{}, nil
	}
	return jsonOrNull(&extras)
}

func (s *Store) Events(ctx context.Context, id int64) ([]jobs.Event, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT job_id, at, from_state, to_state, note FROM job_events WHERE job_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []jobs.Event
	for rows.Next() {
		var e jobs.Event
		var at int64
		if err := rows.Scan(&e.JobID, &at, &e.From, &e.To, &e.Note); err != nil {
			return nil, err
		}
		e.At = fromMs(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// eventDetail is what j's move to a state is counted under in the metrics
// (decision D119): why it failed, or how sure the selector was.
func eventDetail(j *jobs.Job, to jobs.State) string {
	switch {
	case to == jobs.Failed && j.Failure != nil:
		return j.Failure.Kind
	case j.State == jobs.Selecting && (to == jobs.NeedsYou || to == jobs.Ripping) && j.Selection != nil:
		return string(j.Selection.Confidence)
	}
	return ""
}

func addEvent(ctx context.Context, tx *sql.Tx, id int64, at time.Time, from, to jobs.State, note, detail string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO job_events (job_id, at, from_state, to_state, note, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		id, ms(at), from, to, note, detail)
	return err
}

// scanJob reads one row in jobColumns order. *sql.Row and *sql.Rows both
// have this Scan method.
func scanJob(row interface{ Scan(...any) error }) (*jobs.Job, error) {
	var j jobs.Job
	var disc, movie, selection, langs, failure, extras sql.NullString
	var titles string
	var created, updated int64
	var set, part, parts sql.NullInt64
	if err := row.Scan(&j.ID, &j.Drive, &j.State, &disc, &movie, &titles, &selection, &langs, &failure,
		&j.Note, &j.FailedIn, &j.Strategy, &j.Target, &j.Edition, &extras, &j.Progress, &created, &updated, &set, &part, &parts); err != nil {
		return nil, err
	}
	if set.Valid {
		j.Part = &jobs.Part{Set: set.Int64, Number: int(part.Int64), Of: int(parts.Int64)}
	}
	if !j.State.Valid() {
		return nil, fmt.Errorf("job %d has unknown state %q", j.ID, j.State)
	}
	if disc.Valid {
		j.Disc = new(makemkv.Disc)
		if err := json.Unmarshal([]byte(disc.String), j.Disc); err != nil {
			return nil, fmt.Errorf("job %d disc: %w", j.ID, err)
		}
	}
	if movie.Valid {
		j.Movie = new(jobs.Movie)
		if err := json.Unmarshal([]byte(movie.String), j.Movie); err != nil {
			return nil, fmt.Errorf("job %d movie: %w", j.ID, err)
		}
	}
	if err := json.Unmarshal([]byte(titles), &j.Titles); err != nil {
		return nil, fmt.Errorf("job %d titles: %w", j.ID, err)
	}
	if selection.Valid {
		j.Selection = new(jobs.Selection)
		if err := json.Unmarshal([]byte(selection.String), j.Selection); err != nil {
			return nil, fmt.Errorf("job %d selection: %w", j.ID, err)
		}
	}
	if langs.Valid {
		j.Languages = new(lang.Choice)
		if err := json.Unmarshal([]byte(langs.String), j.Languages); err != nil {
			return nil, fmt.Errorf("job %d languages: %w", j.ID, err)
		}
	}
	if failure.Valid {
		j.Failure = new(jobs.Failure)
		if err := json.Unmarshal([]byte(failure.String), j.Failure); err != nil {
			return nil, fmt.Errorf("job %d failure: %w", j.ID, err)
		}
	}
	if extras.Valid {
		if err := json.Unmarshal([]byte(extras.String), &j.Extras); err != nil {
			return nil, fmt.Errorf("job %d extras: %w", j.ID, err)
		}
	}
	j.CreatedAt, j.UpdatedAt = fromMs(created), fromMs(updated)
	return &j, nil
}

// jsonOrNull stores a nil pointer as SQL NULL and anything else as JSON.
func jsonOrNull[T any](v *T) (sql.NullString, error) {
	if v == nil {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func nonNil(t []int) []int {
	if t == nil {
		return []int{}
	}
	return t
}

func isUniqueViolation(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}

// Times are stored as Unix milliseconds in UTC: sortable, compact, and free
// of time-zone text.
func ms(t time.Time) int64     { return t.UnixMilli() }
func fromMs(v int64) time.Time { return time.UnixMilli(v).UTC() }

func msDuration(v int64) time.Duration { return time.Duration(v) * time.Millisecond }
