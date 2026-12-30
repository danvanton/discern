package store

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/jobs"
)

// The history says how long each state lasted, and why a job failed or how
// sure the selector was, even after a retry clears the job's own copy.
func TestTransitions(t *testing.T) {
	s, _ := openTest(t)
	clock := time.UnixMilli(1_800_000_000_000)
	s.now = func() time.Time { return clock }
	j, _ := s.CreateJob(ctx, "/dev/sr0")
	move := func(j *jobs.Job, after time.Duration, to jobs.State) {
		t.Helper()
		clock = clock.Add(after)
		if err := s.Move(ctx, j, to, ""); err != nil {
			t.Fatal(err)
		}
	}
	move(j, time.Second, jobs.Scanning)
	j.Selection = &jobs.Selection{Confidence: jobs.High}
	move(j, 4*time.Minute, jobs.Selecting)
	move(j, 0, jobs.NeedsYou)
	j.Failure = &jobs.Failure{Kind: jobs.KindRipHung}
	move(j, time.Hour, jobs.Failed)
	j.Failure = nil
	move(j, time.Minute, jobs.Ripping)
	clock = clock.Add(time.Hour)
	other, err := s.CreateJob(ctx, "/dev/sr1") // its first event follows another job's
	if err != nil {
		t.Fatal(err)
	}
	move(other, time.Second, jobs.Cancelled)

	got, err := s.Transitions(ctx)
	want := []jobs.Transition{
		{To: jobs.Detected},
		{From: jobs.Detected, To: jobs.Scanning, After: time.Second},
		{From: jobs.Scanning, To: jobs.Selecting, After: 4 * time.Minute},
		{From: jobs.Selecting, To: jobs.NeedsYou, Detail: "high"},
		{From: jobs.NeedsYou, To: jobs.Failed, Detail: jobs.KindRipHung, After: time.Hour},
		{From: jobs.Failed, To: jobs.Ripping, After: time.Minute},
		{To: jobs.Detected},
		{From: jobs.Detected, To: jobs.Cancelled, After: time.Second},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("transitions (err %v):\n%+v\nwant\n%+v", err, got, want)
	}

	states, err := s.StateCounts(ctx)
	if err != nil || !reflect.DeepEqual(states, map[jobs.State]int{jobs.Ripping: 1, jobs.Cancelled: 1}) {
		t.Errorf("states %v, err %v", states, err)
	}
}

func TestAttemptCounts(t *testing.T) {
	s, _ := openTest(t)
	for _, a := range []jobs.Attempt{
		{Disc: "a", Strategy: jobs.Direct, Result: jobs.AttemptStalled, JobID: 1},
		{Disc: "a", Strategy: jobs.Backup, Result: jobs.AttemptOK, JobID: 1},
		{Disc: "b", Strategy: jobs.Backup, Result: jobs.AttemptOK, JobID: 2},
	} {
		if err := s.RecordAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.AttemptCounts(ctx)
	want := map[jobs.Attempt]int{
		{Strategy: jobs.Direct, Result: jobs.AttemptStalled}: 1,
		{Strategy: jobs.Backup, Result: jobs.AttemptOK}:      2,
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("attempts %v, err %v; want %v", got, err, want)
	}
}

// Migration 011 fills in what the jobs still know: a failed job's kind and
// the last selection's confidence, on the latest event of each only.
func TestEventDetailIsFilledInForOldJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	files, _ := fs.Glob(migrations, "migrations/*.sql")
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range files[:10] {
		body, _ := migrations.ReadFile(f)
		exec(string(body))
	}
	exec(`PRAGMA user_version = 10;
		INSERT INTO jobs (id, drive, state, selection, failure, created_at, updated_at) VALUES
			(1, '/dev/sr0', 'failed', '{"confidence":"medium"}', '{"kind":"rip-hung"}', 0, 0),
			(2, '/dev/sr0', 'done', NULL, '{"kind":"","diagnostics":"job-2"}', 0, 0);
		INSERT INTO job_events (id, job_id, at, from_state, to_state) VALUES
			(1, 1, 0, 'scanning', 'failed'), (2, 1, 0, 'selecting', 'needs_you'), (3, 1, 0, 'ripping', 'failed'),
			(4, 2, 0, 'ripping', 'failed'), (5, 2, 0, 'selecting', 'needs_you'), (6, 2, 0, 'importing', 'done');`)
	db.Close()

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Transitions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, tr := range got {
		details = append(details, tr.Detail)
	}
	if want := []string{"", "medium", "rip-hung", "", "", ""}; !reflect.DeepEqual(details, want) {
		t.Errorf("details %q, want %q", details, want)
	}
}
