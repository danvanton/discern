package jobs

import (
	"context"
	"errors"
)

// Store is what the engine needs from persistence. The interface lives here,
// with the code that uses it, and internal/store implements it with SQLite.
// The engine never sees SQL.
type Store interface {
	// CreateJob starts a job in Detected for a drive. It returns
	// ErrDriveBusy if the drive already has an active job.
	CreateJob(ctx context.Context, drive string) (*Job, error)
	// Job returns one job, or ErrNotFound.
	Job(ctx context.Context, id int64) (*Job, error)
	// ActiveJobs returns the jobs in an Active state, oldest first.
	ActiveJobs(ctx context.Context) ([]*Job, error)
	// Move saves j with its fields as they are now and its state changed to
	// to, and records the transition in the job's history, all in one
	// transaction. It only succeeds if the job is still in j.State in the
	// database (compare-and-swap); otherwise it returns ErrConflict. On
	// success it updates j.State and j.UpdatedAt.
	//
	// Move saves the fields the engine owns (scan, movie, titles, note,
	// failed-in). Progress is not one of them: it is only ever written by
	// SetProgress, so a Move made from an older copy of the job can't undo it.
	Move(ctx context.Context, j *Job, to State, note string) error
	// SetProgress records rip progress without adding to the history. It
	// returns ErrNotFound for an unknown job.
	SetProgress(ctx context.Context, id int64, progress float64) error
	// SaveExtras records how a job's extras went so far, and its Failure (a
	// stalled extra's diagnostics), without adding to the history. Only a
	// job in RippingExtras is changed; for any other it returns ErrConflict.
	SaveExtras(ctx context.Context, j *Job) error
	// Events returns a job's history, oldest first.
	Events(ctx context.Context, id int64) ([]Event, error)
	// RecordAttempt adds a rip attempt to the strategy history.
	RecordAttempt(ctx context.Context, a Attempt) error
	// LastResult returns the result of the latest attempt with this
	// strategy on this disc and MakeMKV version, or "" if there was none. A
	// failed attempt counts only if there is no other: a scratch or a full
	// disk doesn't undo what a stall said about the disc (decision D66).
	LastResult(ctx context.Context, disc, makemkv string, s Strategy) (string, error)

	// Sets of a multi-disc movie (decisions D76, D78). OpenSet returns the
	// open set for the movie with this many parts, starting one if there is
	// none (created then says so); two open sets for the movie, or one with
	// another part count, is ErrSetUnsure. Move saves a job's Part, and
	// fails with ErrPartTaken when another live job of the set already holds
	// that part number, or ErrSetJoining when another part is joining it
	// already.
	OpenSet(ctx context.Context, tmdbID, parts int) (set int64, created bool, err error)
	// SetJobs returns the set's jobs that aren't cancelled, by part number.
	SetJobs(ctx context.Context, set int64) ([]*Job, error)
	// WaitingJobs returns the parts waiting for the rest of their set or
	// joining it, oldest first: neither holds a drive, so ActiveJobs leaves
	// them out.
	WaitingJobs(ctx context.Context) ([]*Job, error)
	// CloseSet records that a set was imported or cancelled, so a new disc
	// of the movie starts a new set.
	CloseSet(ctx context.Context, set int64, cancelled bool) error
}

var (
	ErrNotFound  = errors.New("job not found")
	ErrConflict  = errors.New("job changed since it was read")
	ErrDriveBusy = errors.New("the drive already has an active job")
	ErrRunning   = errors.New("job is already running")
	// ErrNoRoom means staging hasn't the space for a backup (decision
	// D68): the job waits for the user rather than failing.
	ErrNoRoom = errors.New("not enough free space for backup + remux")
	// ErrNoMovie means a job was approved before its movie is known. The
	// import needs one; whoever shows the error says how to choose it.
	ErrNoMovie = errors.New("the job has no movie yet: the import needs to know which one it is")
	// ErrTargetHasMovie means a job was approved for a film its import
	// target already has (decision D105): the rip couldn't be imported.
	ErrTargetHasMovie = errors.New("the import target already has this film")
	// ErrNoTitles means a job was approved with no title picked.
	ErrNoTitles = errors.New("choose the title to rip")
	// ErrDiscChanged is returned by Steps.CheckDisc when the drive holds a
	// different disc from the one the job scanned.
	ErrDiscChanged = errors.New("the disc in the drive is not the one this job scanned")
	// Multi-disc sets (decisions D77, D78): a part number another disc of
	// the set already holds, a set that can't be told apart, and a second
	// part trying to join a set that is being joined.
	ErrPartTaken  = errors.New("another disc of this set already is that part")
	ErrSetUnsure  = errors.New("can't tell which set this disc belongs to")
	ErrSetJoining = errors.New("another part is joining the set")
)

// NotStarted marks a step's error from before its work began, such as a
// backup with no drive number (decision D72) or a rip whose MakeMKV
// settings couldn't be written. It says nothing about how the
// disc behaves, so the strategy history doesn't record it.
type NotStarted struct{ Err error }

func (e NotStarted) Error() string { return e.Err.Error() }
func (e NotStarted) Unwrap() error { return e.Err }
