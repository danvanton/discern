package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
)

// Steps does the actual work of each state. The engine decides which step
// runs and records the outcome; Steps knows how (MakeMKV, Radarr, the
// filesystem). Tests use a fake.
//
// Every step must be safe to run again after a crash: Scan, Identify, Select
// and Verify only read; Rip gets an empty folder each time; Import must check
// whether its work is already done before doing it (Radarr may already have
// the file).
type Steps interface {
	// CheckDisc confirms that the disc in j's drive is still the one j
	// scanned, returning ErrDiscChanged if not. The engine calls it before
	// every rip: the user may have swapped discs while the job waited for
	// approval, or while Discern was stopped.
	CheckDisc(ctx context.Context, j *Job) error
	Scan(ctx context.Context, j *Job) (*makemkv.Disc, error)
	Identify(ctx context.Context, j *Job) (*Movie, error)
	Select(ctx context.Context, j *Job) (Selection, error)
	// Rip saves j.Titles into dir, which the engine has just emptied.
	Rip(ctx context.Context, j *Job, dir string, progress func(float64)) error
	Verify(ctx context.Context, j *Job, dir string) error
	Import(ctx context.Context, j *Job, dir string) (note string, err error)

	// The Backup + remux strategy (DESIGN section 9.3).
	//
	// Fallback reports whether j can take it: nil, an error wrapping
	// ErrNoRoom when the staging filesystem holding dir is short of space
	// (the job then waits for the user), or why it can't (a DVD, no
	// mkvmerge).
	Fallback(ctx context.Context, j *Job, dir string) error
	// Backup copies the disc into dir, which the engine has just emptied.
	Backup(ctx context.Context, j *Job, dir string, progress func(float64)) error
	// Remux builds j.Titles' MKVs in dir from the backup in backupDir. It
	// returns a note when the language rule couldn't be followed exactly.
	Remux(ctx context.Context, j *Job, backupDir, dir string, progress func(float64)) (string, error)

	// Join appends the MKV of each part, in partDirs in part order, into one
	// file in out, which the engine has just emptied (decisions D79, D81).
	// It fails without joining when the parts' tracks don't line up, with an
	// error wrapping ErrNoRoom when staging is short of space, and when the
	// joined file isn't as long as the parts together.
	Join(ctx context.Context, j *Job, partDirs []string, out string, progress func(float64)) error

	// Extra keeps one extra of j, whose film is imported (decisions
	// D121-D126): it rips the title into dir, which the engine has just
	// removed, from the backup in backupDir, making that first if it isn't
	// there, or, with "", from the disc; then checks the file and moves it
	// into the film's folder. ErrExtraThere
	// says the folder has it already, and AllExtras wraps an error that
	// every other extra would meet too.
	Extra(ctx context.Context, j *Job, x Extra, backupDir, dir string, progress func(float64)) error
}

// backupFolder is the backup's folder inside a job's staging folder.
const backupFolder = "backup"

// joinedFolder holds a set's joined file, in the staging folder of the
// part that joins it, apart from that part's own file.
const joinedFolder = "joined"

// Engine moves jobs through their states, one step at a time, saving after
// each.
type Engine struct {
	store   Store
	steps   Steps
	staging string // each job rips into <staging>/<job id>
	log     *slog.Logger

	// ProgressEvery limits how often rip progress is written to the store.
	ProgressEvery time.Duration
	// MakeMKVVersion keys the strategy history (decision D66): a new
	// version tries Direct again. "" for a development makemkvcon.
	MakeMKVVersion string

	// Target, if set, returns the import target a job takes when it is
	// approved or auto-import rips it (decision D104), or why that target
	// isn't ready, which refuses the approval. Unset, jobs take Radarr.
	Target func(ctx context.Context) (Target, error)
	// Has, if set, says why target t can't take the movie because it
	// already has it, or "" (decision D105): Approve refuses then, before
	// an hour of ripping. An error (the target couldn't be asked) refuses
	// too.
	Has func(ctx context.Context, t Target, m Movie) (string, error)

	mu      sync.Mutex
	running map[int64]*run
}

type run struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewEngine returns an engine. A nil log means slog.Default().
func NewEngine(store Store, steps Steps, stagingRoot string, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	return &Engine{
		store:         store,
		steps:         steps,
		staging:       stagingRoot,
		log:           log,
		ProgressEvery: time.Second,
		running:       map[int64]*run{},
	}
}

// StagingDir is where a job's rip lives until it is imported.
func (e *Engine) StagingDir(id int64) string {
	return filepath.Join(e.staging, strconv.FormatInt(id, 10))
}

// Run takes the job from its current state as far as it can go: to Done, to
// Failed, or to NeedsYou to wait for the user. A step that fails puts the
// job in Failed; that is an outcome, not an error, so Run returns nil.
//
// Run returns an error when it could not record progress (the store failed)
// or when ctx was cancelled. Then the job stays in the state it was in, and
// running it again later carries on from there. That is how a shutdown
// mid-rip resumes after a restart.
func (e *Engine) Run(ctx context.Context, id int64) error {
	ctx, r, err := e.register(ctx, id)
	if err != nil {
		return err
	}
	defer e.unregister(id, r)

	for {
		// Read without ctx's cancellation: after an import that finished
		// despite a cancel, the job is Done, and Run should say so rather
		// than report an interruption.
		j, err := e.store.Job(context.WithoutCancel(ctx), id)
		if err != nil {
			return err
		}
		if j.State == NeedsYou || j.State == Failed || j.State.Terminal() {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.step(ctx, j); err != nil && !errors.Is(err, errStop) {
			if errors.Is(err, errWaiting) {
				return nil // a part waits for the rest of its set
			}
			return err
		}
	}
}

// step runs the work of j's current state and moves it to the next one.
func (e *Engine) step(ctx context.Context, j *Job) error {
	switch j.State {
	case Detected:
		return e.move(ctx, j, Scanning, "")

	case Scanning:
		disc, err := e.steps.Scan(ctx, j)
		if err != nil {
			return e.fail(ctx, j, "scan", err)
		}
		j.Disc = disc
		return e.move(ctx, j, Identifying, fmt.Sprintf("%d titles", len(disc.Titles)))

	case Identifying:
		if j.Disc == nil {
			return e.fail(ctx, j, "identify", errors.New("no scan to identify the disc from"))
		}
		movie, err := e.steps.Identify(ctx, j)
		if ctx.Err() != nil {
			return ctx.Err() // interrupted: the restart looks it up again
		}
		// A failed lookup doesn't cost the scan (decision D115): the job
		// goes on without a movie. The note takes the reason to Select,
		// which holds, also after a restart in between.
		j.Movie, j.Note = movie, ""
		if err != nil {
			j.Movie, j.Note = nil, "the movie lookup failed: "+err.Error()
		}
		return e.move(ctx, j, Selecting, j.Note)

	case Selecting:
		sel, err := e.steps.Select(ctx, j)
		if err != nil {
			return e.fail(ctx, j, "select", err)
		}
		if err := checkTitles(j.Disc, sel.Titles); err != nil {
			return e.fail(ctx, j, "select", err)
		}
		j.Titles, j.Note, j.Selection, j.Edition = sel.Titles, sel.Reason, &sel, ""
		// TheDiscDB's movie fills in one the disc's name didn't find; when
		// both are known and differ, the selector holds (decision D47).
		if j.Movie == nil && sel.Movie != nil {
			j.Movie = sel.Movie
		}
		if sel.Auto && len(sel.Titles) > 0 {
			if j.Movie == nil {
				// selector.Unsure needs a movie, so this shouldn't happen;
				// if it does, the job says why it waits.
				j.Note = "not ripped on its own: there is no movie to import it as"
				return e.move(ctx, j, NeedsYou, j.Note)
			}
			t, err := e.target(ctx)
			if err != nil {
				j.Note = "not ripped on its own: " + err.Error()
				return e.move(ctx, j, NeedsYou, j.Note)
			}
			j.Target, j.Edition = t, sel.Editions[sel.Titles[0]]
			// The note says so on the job's page, not only in its history.
			j.Note = "ripped without asking (auto-import): " + sel.Reason
			return e.move(ctx, j, Ripping, j.Note)
		}
		return e.move(ctx, j, NeedsYou, sel.Reason)

	case Ripping:
		// A fresh attempt starts at 0, before the disc check: that can take
		// minutes (a rescan after a restart), and the pages must not show the
		// last attempt's progress, or a time left worked out from it.
		if err := e.store.SetProgress(ctx, j.ID, 0); err != nil {
			return err
		}
		// The Backup + remux route, chosen by the user (decision D69), or
		// because Direct stalled on this disc before (decision D66). Its
		// own step checks the disc.
		if j.Strategy == Backup {
			return e.move(ctx, j, BackingUp, "backup + remux")
		}
		// A chosen Direct is the user's call: only an unset strategy
		// follows the history.
		if j.Strategy == Unset && e.stalledBefore(ctx, j) {
			j.Strategy = Backup
			return e.move(ctx, j, BackingUp, "a rip of this disc stalled before with this MakeMKV version: backup + remux")
		}
		if err := e.checkDisc(ctx, j); err != nil {
			return err
		}
		dir := e.StagingDir(j.ID)
		// Start from an empty folder every time: whatever a crashed attempt
		// left is never trusted. This is what makes the step safe to rerun.
		if err := e.clearStaging(j.ID); err != nil {
			return e.fail(ctx, j, "clear staging", err)
		}
		if err := e.steps.Rip(ctx, j, dir, e.progressWriter(j.ID)); err != nil {
			var dog *makemkv.WatchdogError
			if ctx.Err() == nil && errors.As(err, &dog) && dog.Verdict == makemkv.Stalled {
				// The fallback's case (decision D64): data came in and
				// nothing came out. The diagnostics bundle stays with the
				// job; the Backup step checks the route can be taken.
				e.record(ctx, j, Direct, AttemptStalled)
				j.Strategy, j.Failure = Backup, keepBundle(describe("rip", err))
				return e.move(ctx, j, Stalled, "the rip stalled: trying backup + remux")
			}
			if ctx.Err() == nil && !errors.As(err, new(NotStarted)) {
				e.record(ctx, j, Direct, AttemptFailed)
			}
			return e.fail(ctx, j, "rip", err)
		}
		e.record(ctx, j, Direct, AttemptOK)
		if err := e.store.SetProgress(ctx, j.ID, 1); err != nil {
			return err
		}
		return e.move(ctx, j, Verifying, "")

	case Stalled:
		return e.move(ctx, j, BackingUp, "")

	case BackingUp:
		if err := e.store.SetProgress(ctx, j.ID, 0); err != nil {
			return err
		}
		if err := e.steps.Fallback(ctx, j, e.staging); err != nil {
			if errors.Is(err, ErrNoRoom) {
				// Freeing space is the user's to do (decision D68); approving
				// again takes either route.
				j.Note = err.Error()
				return e.move(ctx, j, NeedsYou, j.Note)
			}
			// Retry tries Direct again: the route can't help this disc.
			j.Strategy = Direct
			return e.failIn(ctx, j, Ripping, "backup + remux", err)
		}
		if err := e.checkDisc(ctx, j); err != nil {
			return err
		}
		dir := e.StagingDir(j.ID)
		// Empty, as for a rip: a stalled rip's partial file, or a crashed
		// backup, is never trusted.
		if err := e.clearStaging(j.ID); err != nil {
			return e.fail(ctx, j, "clear staging", err)
		}
		if err := e.steps.Backup(ctx, j, filepath.Join(dir, backupFolder), e.progressWriter(j.ID)); err != nil {
			if ctx.Err() == nil && !errors.As(err, new(NotStarted)) {
				e.record(ctx, j, Backup, AttemptFailed)
			}
			return e.fail(ctx, j, "backup", err)
		}
		return e.move(ctx, j, Remuxing, "")

	case Remuxing:
		if err := e.store.SetProgress(ctx, j.ID, 0); err != nil {
			return err
		}
		dir := e.StagingDir(j.ID)
		// The backup is complete (the job got this far); a crashed remux's
		// MKVs are not, so they go.
		if err := removeMKVs(dir); err != nil {
			return e.fail(ctx, j, "clear staging", err)
		}
		note, err := e.steps.Remux(ctx, j, filepath.Join(dir, backupFolder), dir, e.progressWriter(j.ID))
		if err != nil {
			if ctx.Err() == nil {
				e.record(ctx, j, Backup, AttemptFailed)
			}
			return e.fail(ctx, j, "remux", err)
		}
		e.record(ctx, j, Backup, AttemptOK)
		if err := e.store.SetProgress(ctx, j.ID, 1); err != nil {
			return err
		}
		if note != "" {
			j.Note = note
		}
		return e.move(ctx, j, Verifying, note)

	case Verifying:
		if err := e.steps.Verify(ctx, j, e.StagingDir(j.ID)); err != nil {
			return e.fail(ctx, j, "verify", err)
		}
		// A backup is up to 100 GB: it goes once its MKVs are verified, not
		// after the import, unless extras are still to be made from it.
		if err := e.keepBackup(j); err != nil {
			return e.fail(ctx, j, "verify", fmt.Errorf("moving the backup aside for the extras: %w", err))
		}
		if j.Part != nil {
			// A part waits for the rest of its set, then the last to arrive
			// joins it (decision D76).
			// The pages say "Part 1 of 2: waiting for the other discs" from
			// the state itself; the note is the history's.
			j.Note = ""
			note := fmt.Sprintf("part %d of %d: waiting for the other parts", j.Part.Number, j.Part.Of)
			if err := e.move(ctx, j, WaitingForSet, note); err != nil {
				return err
			}
			return e.joinIfComplete(ctx, j)
		}
		return e.move(ctx, j, Importing, "")

	case WaitingForSet:
		return e.joinIfComplete(ctx, j)

	case Joining:
		if err := e.store.SetProgress(ctx, j.ID, 0); err != nil {
			return err
		}
		parts, err := e.store.SetJobs(ctx, j.Part.Set)
		if err != nil {
			return err
		}
		// Fail closed: exactly parts 1 to Of, the others waiting.
		if len(parts) != j.Part.Of {
			return e.fail(ctx, j, "join", fmt.Errorf("the set has %d of its %d parts", len(parts), j.Part.Of))
		}
		var dirs []string
		for i, p := range parts {
			switch {
			case p.Part.Number != i+1:
				return e.fail(ctx, j, "join", fmt.Errorf("the set has no part %d", i+1))
			case p.ID != j.ID && p.State != WaitingForSet:
				return e.fail(ctx, j, "join", fmt.Errorf("part %d (job %d) is %s, not waiting", p.Part.Number, p.ID, p.State))
			}
			dirs = append(dirs, e.StagingDir(p.ID))
		}
		out := filepath.Join(e.StagingDir(j.ID), joinedFolder)
		// A crashed join's file is never trusted; the parts are kept until
		// the joined file is verified.
		if err := os.RemoveAll(out); err != nil {
			return e.fail(ctx, j, "clear staging", err)
		}
		if err := e.steps.Join(ctx, j, dirs, out, e.progressWriter(j.ID)); err != nil {
			// Tracks that differ or too little room fail the join: nothing is
			// joined, and Retry joins again (decisions D79, D81).
			return e.fail(ctx, j, "join", err)
		}
		if err := e.store.SetProgress(ctx, j.ID, 1); err != nil {
			return err
		}
		// The parts are one film: any part's edition is the film's, when this
		// one has none.
		for _, p := range parts {
			if j.Edition == "" {
				j.Edition = p.Edition
			}
		}
		j.Note = fmt.Sprintf("joined %d discs into one file", len(parts))
		return e.move(ctx, j, Importing, j.Note)

	case Importing:
		// An import that has started finishes even if Discern is shutting
		// down or the user cancels (the Importer bounds it with its own
		// timeouts). Stopping halfway could leave Radarr and Discern
		// disagreeing about where the file is.
		ictx := context.WithoutCancel(ctx)
		dir := e.StagingDir(j.ID)
		if j.Part != nil {
			dir = filepath.Join(dir, joinedFolder)
		}
		note, err := e.steps.Import(ictx, j, dir)
		if err != nil {
			return e.fail(ictx, j, "import", err)
		}
		if note != "" && j.Note != "" {
			j.Note += ". " + note // beside "joined 2 discs into one file", say
		} else if note != "" {
			j.Note = note
		}
		if len(j.Extras) > 0 {
			// The film is in; now its extras (decision D125).
			return e.move(ictx, j, RippingExtras, note)
		}
		if err := e.move(ictx, j, Done, note); err != nil {
			return err
		}
		e.removeStaging(j.ID)
		if j.Part != nil {
			e.finishSet(ictx, j)
		}
		return nil

	case RippingExtras:
		return e.ripExtras(ctx, j)
	}
	return fmt.Errorf("job %d: no step for state %s", j.ID, j.State)
}

// move checks the transition against the table and saves it.
func (e *Engine) move(ctx context.Context, j *Job, to State, note string) error {
	if !CanMove(j.State, to) {
		return &TransitionError{From: j.State, To: to}
	}
	from := j.State
	if err := e.store.Move(ctx, j, to, note); err != nil {
		return err
	}
	e.log.Info("job moved", "job", j.ID, "drive", j.Drive, "from", from, "to", to, "note", note)
	return nil
}

// fail records a failed step. If the step failed because ctx was cancelled
// (shutdown or Cancel), the job is left as it is instead: it didn't fail, it
// was interrupted.
func (e *Engine) fail(ctx context.Context, j *Job, what string, err error) error {
	return e.failIn(ctx, j, j.State, what, err)
}

// failIn is fail with the state Retry should resume in.
func (e *Engine) failIn(ctx context.Context, j *Job, resumeIn State, what string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	j.FailedIn = resumeIn
	j.Note = fmt.Sprintf("%s failed: %v", what, err)
	j.Failure = describe(what, err)
	return e.move(ctx, j, Failed, j.Note)
}

// Approval is the user's answer to a job in NeedsYou.
type Approval struct {
	// Titles is the title to rip. The import files one per movie, so more
	// than one is refused (decision D113).
	Titles []int
	// Edition is the chosen title's cut, "" for none (decision D110).
	Edition string
	// Movie, if not nil, replaces the identified movie: the user corrected
	// it. A job can't be approved without a movie, because the import
	// needs one.
	Movie *Movie
	// Languages, if not nil, is this disc's own track choice (decision
	// D34); nil leaves the Settings page's choice in charge.
	Languages *lang.Choice
	Strategy  Strategy
	// Part, if not nil, makes the disc part Number of Of of its movie
	// (decisions D75-D78): it joins the movie's open set, or starts one;
	// its Set is filled in by Approve. A zero Part says the disc is the
	// whole movie, and takes it out of any set. nil keeps the part a job
	// already has: a part back in NeedsYou (a backup short of room) stays
	// in its set.
	Part *Part
	// Extras are the titles to keep beside the film (decisions D121-D124);
	// their results are ignored. A disc of a set can't give any yet.
	Extras []Extra
}

// Approve is the user's answer in NeedsYou: rip this title.
//
// A part number another disc of the set holds is refused (ErrPartTaken,
// naming that job), unless that disc failed: then the new disc replaces it,
// and only the failed job is cancelled (decision D77).
func (e *Engine) Approve(ctx context.Context, id int64, a Approval) error {
	titles, movie, part := a.Titles, a.Movie, a.Part
	edition := strings.TrimSpace(a.Edition)
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.State != NeedsYou {
		return fmt.Errorf("job %d is %s, not waiting for approval", id, j.State)
	}
	if len(titles) == 0 {
		return ErrNoTitles
	}
	if err := checkTitles(j.Disc, titles); err != nil {
		return err
	}
	if len(titles) > 1 {
		// Refused here, not at the import: that is an hour of ripping later.
		return errors.New("choose one title: Discern imports one file per movie")
	}
	if err := CheckEdition(edition); err != nil {
		return err
	}
	if err := checkExtras(j.Disc, titles[0], a.Extras); err != nil {
		return err
	}
	if movie != nil {
		if err := movie.Validate(); err != nil {
			return err
		}
		j.Movie = movie
	}
	if j.Movie == nil {
		return ErrNoMovie
	}
	target, err := e.target(ctx)
	if err != nil {
		return err
	}
	if j.Movie.TMDbID == 0 && target == TargetRadarr {
		return errors.New("Radarr needs the movie's TMDb id: choose it with the search, or import into the library")
	}
	if e.Has != nil {
		why, err := e.Has(ctx, target, *j.Movie)
		if err != nil {
			return err
		}
		if why != "" {
			return targetHasError(why)
		}
	}
	// The set's film is imported once its last disc is in, when this one is
	// long out of the drive.
	if len(a.Extras) > 0 && ((part == nil && j.Part != nil) || (part != nil && *part != (Part{}))) {
		return errors.New("extras can't be kept from a disc of a movie split across discs yet: untick them, or untick that the disc is a part")
	}
	j.Target = target
	opened := int64(0) // a set this approval started, closed again if it fails
	switch {
	case part != nil && *part == (Part{}):
		j.Part = nil
	case part != nil:
		if err := part.Validate(); err != nil {
			return err
		}
		if j.Movie.TMDbID == 0 {
			// A set is found by its film's id (decision D78).
			return errors.New("a movie split across discs needs its TMDb id, to find its other discs")
		}
		set, created, err := e.store.OpenSet(ctx, j.Movie.TMDbID, part.Of)
		if err != nil {
			return err
		}
		if created {
			opened = set
		}
		j.Part = &Part{Set: set, Number: part.Number, Of: part.Of}
	}
	j.Edition = edition
	if j.Part != nil {
		if err := e.takePart(ctx, j); err != nil {
			return e.dropSet(ctx, opened, err)
		}
	}
	if sel := j.Selection; sel != nil && sel.Trial {
		agreed := sel.Movie != nil && sel.Movie.TMDbID == j.Movie.TMDbID && sameTitles(sel.Titles, titles)
		sel.Agreed = &agreed
	}
	j.Titles, j.Note, j.Languages, j.Strategy = slices.Clone(titles), "", a.Languages, a.Strategy
	j.Extras = nil
	for _, x := range a.Extras {
		j.Extras = append(j.Extras, Extra{Title: x.Title, Name: strings.TrimSpace(x.Name), Kind: x.Kind})
	}
	into := "Radarr"
	if j.Target == TargetLibrary {
		into = "the library"
	}
	note := fmt.Sprintf("approved title %d", titles[0])
	if edition != "" {
		note += " (" + edition + ")"
	}
	note += " into " + into
	if j.Part != nil {
		note += fmt.Sprintf(" as part %d of %d", j.Part.Number, j.Part.Of)
	}
	if a.Strategy == Backup {
		note += " with backup + remux"
	}
	switch n := len(j.Extras); {
	case n == 1:
		note += ", and 1 extra"
	case n > 1:
		note += fmt.Sprintf(", and %d extras", n)
	}
	return e.dropSet(ctx, opened, e.move(ctx, j, Ripping, note))
}

// targetHasError is ErrTargetHasMovie in the target's own words ("the
// library already has Alien (1979)").
type targetHasError string

func (e targetHasError) Error() string        { return string(e) }
func (e targetHasError) Is(target error) bool { return target == ErrTargetHasMovie }

// target is the import target a job takes now (decision D104).
func (e *Engine) target(ctx context.Context) (Target, error) {
	if e.Target == nil {
		return TargetRadarr, nil
	}
	t, err := e.Target(ctx)
	if err != nil {
		return "", fmt.Errorf("the import target isn't ready: %w", err)
	}
	if err := t.Validate(); err != nil {
		return "", err
	}
	return t, nil
}

// takePart checks that j's part number is free in its set: held by no other
// disc, or by one that failed, which j replaces (decision D77). The parts
// are one film, so it refuses one that names another edition than the rest
// (decision D114): the halves may be from different cuts.
func (e *Engine) takePart(ctx context.Context, j *Job) error {
	parts, err := e.store.SetJobs(ctx, j.Part.Set)
	if err != nil {
		return err
	}
	for _, p := range parts {
		if p.ID != j.ID && p.Part.Number != j.Part.Number && j.Edition != "" && p.Edition != "" && !strings.EqualFold(p.Edition, j.Edition) {
			return fmt.Errorf("part %d (job %d) is the %q edition and this disc is %q: give both the same name, or cancel the set if they are different cuts",
				p.Part.Number, p.ID, p.Edition, j.Edition)
		}
	}
	for _, p := range parts {
		if p.ID == j.ID || p.Part.Number != j.Part.Number {
			continue
		}
		if p.State != Failed {
			return fmt.Errorf("%w: job %d is part %d", ErrPartTaken, p.ID, p.Part.Number)
		}
		if err := e.cancelOne(ctx, p.ID, fmt.Sprintf("replaced by job %d", j.ID)); err != nil {
			return fmt.Errorf("replacing job %d: %w", p.ID, err)
		}
	}
	return nil
}

// dropSet closes set, if not 0, when err isn't nil: an approval that started
// a set and then failed mustn't leave it open with no disc in it.
func (e *Engine) dropSet(ctx context.Context, set int64, err error) error {
	if err != nil && set != 0 {
		if cerr := e.store.CloseSet(context.WithoutCancel(ctx), set, true); cerr != nil {
			e.log.Warn("closing an empty set", "set", set, "err", cerr)
		}
	}
	return err
}

// Retry puts a failed job back to the step that failed. Steps after the scan
// resume where they stopped; a failed scan, identify or select starts over.
// It returns ErrDriveBusy if another job has the drive by now.
func (e *Engine) Retry(ctx context.Context, id int64) error {
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.State != Failed {
		return fmt.Errorf("job %d is %s, not failed", id, j.State)
	}
	to := Detected
	switch j.FailedIn {
	case Ripping, BackingUp, Remuxing, Verifying, Joining, Importing:
		to = j.FailedIn
	default:
		// A fresh scan may find another disc: everything the approval chose
		// is chosen again. A target left here would tell the review page
		// that its edition was answered too.
		j.Strategy, j.Part, j.Target, j.Edition, j.Extras = Unset, nil, "", "", nil
	}
	j.FailedIn, j.Note, j.Failure = "", "", keepBundle(j.Failure)
	return e.move(ctx, j, to, "retry")
}

// RetryWithBackup puts a job that failed ripping back to rip with the
// Backup + remux strategy (decision D69): the choice on the failure page
// for a rip that failed for any reason, not only a stall.
func (e *Engine) RetryWithBackup(ctx context.Context, id int64) error {
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.State != Failed || j.FailedIn != Ripping {
		return fmt.Errorf("job %d didn't fail ripping", id)
	}
	j.FailedIn, j.Note, j.Failure, j.Strategy = "", "", keepBundle(j.Failure), Backup
	return e.move(ctx, j, Ripping, "retry with backup + remux")
}

// Cancel stops a job. If it is running, its step is interrupted first (an
// import is the exception: it finishes, and the job ends up Done). The
// staging folder is removed. A job on its extras stops there and ends Done:
// its film is imported (decision D125).
//
// Cancel takes the job's run slot for itself while it works, so a Run that
// starts at the same moment gets ErrRunning instead of starting a step on a
// job that is being cancelled.
//
// Cancelling a part of a set cancels the whole set (decision D80): every
// part, and their files. Once a part is importing the joined file, the set
// can't be cancelled.
func (e *Engine) Cancel(ctx context.Context, id int64) error {
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.Part == nil {
		return e.cancelOne(ctx, id, "cancelled by user")
	}
	parts, err := e.store.SetJobs(ctx, j.Part.Set)
	if err != nil {
		return err
	}
	for _, p := range parts {
		if p.State == Importing || p.State == Done {
			return fmt.Errorf("job %d is importing this set's joined file (or did): the set can't be cancelled", p.ID)
		}
	}
	return e.cancelSet(ctx, j.Part.Set)
}

// cancelSet cancels every part of a set that is still going, then closes
// it. A joining part goes first: cancelled, it can't move on to import, and
// if it got to Importing already, its cancel fails (an import can't be
// cancelled) before any other part is touched.
func (e *Engine) cancelSet(ctx context.Context, set int64) error {
	parts, err := e.store.SetJobs(ctx, set)
	if err != nil {
		return err
	}
	slices.SortStableFunc(parts, func(a, b *Job) int {
		return boolInt(b.State == Joining || b.State == Importing) - boolInt(a.State == Joining || a.State == Importing)
	})
	for _, p := range parts {
		if !p.State.Terminal() {
			if err := e.cancelOne(ctx, p.ID, "cancelled by user"); err != nil {
				return fmt.Errorf("cancelling job %d of the set: %w", p.ID, err)
			}
		}
	}
	return e.store.CloseSet(ctx, set, true)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// cancelOne is Cancel for one job, with reason as its note.
func (e *Engine) cancelOne(ctx context.Context, id int64, reason string) error {
	for {
		e.mu.Lock()
		r := e.running[id]
		if r == nil {
			mine := &run{cancel: func() {}, done: make(chan struct{})}
			e.running[id] = mine
			e.mu.Unlock()
			defer e.unregister(id, mine)
			return e.cancelIdle(ctx, id, reason)
		}
		e.mu.Unlock()
		r.cancel()
		select {
		case <-r.done: // the run has stopped; take the slot on the next turn
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Withdraw cancels a job that is waiting for the user because its disc was
// taken out (decision D58), with note as the reason. It reports whether it
// did: a job in any other state is left alone, since a rip checks its disc
// itself. A waiting job is never being run, so Withdraw doesn't take the
// job's run slot (an approval's run must be able to start at once); the
// move is a compare-and-swap from NeedsYou, so an approval that lands first
// wins.
func (e *Engine) Withdraw(ctx context.Context, id int64, note string) (bool, error) {
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return false, err
	}
	if j.State != NeedsYou {
		return false, nil
	}
	if err := e.cancel(ctx, j, note); err != nil {
		if errors.Is(err, ErrConflict) {
			return false, nil // approved meanwhile
		}
		return false, err
	}
	// A part waiting after a backup found no room still belongs to its set
	// (decision D80).
	if j.Part != nil {
		if err := e.cancelSet(ctx, j.Part.Set); err != nil {
			return true, err
		}
	}
	return true, nil
}

// cancelIdle cancels a job nobody is running.
func (e *Engine) cancelIdle(ctx context.Context, id int64, reason string) error {
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.State.Terminal() {
		return fmt.Errorf("job %d is already %s", id, j.State)
	}
	if j.State == RippingExtras {
		failWaiting(j, "stopped before it was finished")
		if err := e.store.SaveExtras(ctx, j); err != nil {
			return err
		}
		return e.finishExtras(ctx, j)
	}
	return e.cancel(ctx, j, reason)
}

// cancel moves j to Cancelled with reason as its note, keeping only a
// diagnostics bundle of any failure, and removes its staging folder.
func (e *Engine) cancel(ctx context.Context, j *Job, reason string) error {
	j.Failure, j.Note = keepBundle(j.Failure), reason
	if err := e.move(ctx, j, Cancelled, reason); err != nil {
		return err
	}
	e.removeStaging(j.ID)
	return nil
}

// ResumableJobs lists the jobs to run again after a restart: every active
// job except those waiting for the user, and the parts waiting for their
// set, which may have been complete when Discern stopped.
func (e *Engine) ResumableJobs(ctx context.Context) ([]int64, error) {
	active, err := e.store.ActiveJobs(ctx)
	if err != nil {
		return nil, err
	}
	waiting, err := e.store.WaitingJobs(ctx)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, j := range append(active, waiting...) {
		if j.State != NeedsYou {
			ids = append(ids, j.ID)
		}
	}
	return ids, nil
}

// joinIfComplete moves j, a part waiting for its set, on when the set is
// ready: to Joining when every part is in and waiting (j arrived last, or
// Discern stopped before it could join), or to Done when another part has
// already joined and imported the set. Otherwise j goes on waiting
// (errWaiting).
func (e *Engine) joinIfComplete(ctx context.Context, j *Job) error {
	parts, err := e.store.SetJobs(ctx, j.Part.Set)
	if err != nil {
		return err
	}
	have := map[int]bool{}
	for _, p := range parts {
		switch p.State {
		case Done:
			return e.finishPart(ctx, j, p.ID)
		case WaitingForSet:
			have[p.Part.Number] = true
		}
	}
	if len(have) < j.Part.Of {
		return errWaiting
	}
	err = e.move(ctx, j, Joining, fmt.Sprintf("all %d parts are in: joining them", j.Part.Of))
	if errors.Is(err, ErrSetJoining) || errors.Is(err, ErrConflict) {
		return errWaiting // another part got there first
	}
	return err
}

// finishSet ends the other parts of j's set, now that j imported the joined
// file. A part this misses (a crash) ends at its next run (joinIfComplete).
func (e *Engine) finishSet(ctx context.Context, j *Job) {
	parts, err := e.store.SetJobs(ctx, j.Part.Set)
	if err != nil {
		e.log.Warn("finishing the set", "job", j.ID, "err", err)
		return
	}
	for _, p := range parts {
		if p.ID != j.ID && p.State == WaitingForSet {
			if err := e.finishPart(ctx, p, j.ID); err != nil {
				e.log.Warn("finishing a part of the set", "job", p.ID, "err", err)
			}
		}
	}
	if err := e.store.CloseSet(ctx, j.Part.Set, false); err != nil {
		e.log.Warn("closing the set", "job", j.ID, "err", err)
	}
}

// finishPart ends a waiting part whose set job joiner has joined and
// imported, and removes its file.
func (e *Engine) finishPart(ctx context.Context, p *Job, joiner int64) error {
	p.Note = fmt.Sprintf("joined into job %d", joiner)
	if err := e.move(ctx, p, Done, p.Note); err != nil {
		return err
	}
	e.removeStaging(p.ID)
	return nil
}

// register records that a job is running, so it is never run twice at once
// and Cancel can interrupt it.
func (e *Engine) register(ctx context.Context, id int64) (context.Context, *run, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[id] != nil {
		return nil, nil, fmt.Errorf("%w: %d", ErrRunning, id)
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &run{cancel: cancel, done: make(chan struct{})}
	e.running[id] = r
	return ctx, r, nil
}

func (e *Engine) unregister(id int64, r *run) {
	e.mu.Lock()
	delete(e.running, id)
	e.mu.Unlock()
	r.cancel()
	close(r.done)
}

// progressWriter returns a progress callback that saves at most once per
// ProgressEvery, plus the final value.
func (e *Engine) progressWriter(id int64) func(float64) {
	var last time.Time
	return func(p float64) {
		if p < 1 && time.Since(last) < e.ProgressEvery {
			return
		}
		last = time.Now()
		// Background context: progress is saved even while a cancelled rip
		// winds down; it is one small write.
		if err := e.store.SetProgress(context.Background(), id, p); err != nil {
			e.log.Warn("saving progress failed", "job", id, "err", err)
		}
	}
}

// clearStaging removes everything the job has in staging: its folder, and a
// backup kept for its extras.
func (e *Engine) clearStaging(id int64) error {
	return errors.Join(os.RemoveAll(e.StagingDir(id)), os.RemoveAll(e.extrasBackup(id)))
}

func (e *Engine) removeStaging(id int64) {
	if err := e.clearStaging(id); err != nil {
		e.log.Warn("removing staging folder failed", "job", id, "err", err)
	}
}

// checkDisc runs Steps.CheckDisc before a rip or a backup, failing the job
// when the disc changed or can't be checked; it returns the error to stop
// the step, nil to go on.
func (e *Engine) checkDisc(ctx context.Context, j *Job) error {
	err := e.steps.CheckDisc(ctx, j)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrDiscChanged):
		// The job's disc is gone: retrying it means starting over with a
		// fresh scan, so it "failed in" Detected.
		if ferr := e.failIn(ctx, j, Detected, "check disc", err); ferr != nil {
			return ferr
		}
	default:
		if ferr := e.fail(ctx, j, "check disc", err); ferr != nil {
			return ferr
		}
	}
	return errStop
}

// errStop stops a step that has already moved its job (to Failed): Run
// reads the job again and finds it there.
var errStop = errors.New("step stopped")

// errWaiting stops Run for a part waiting for the rest of its set.
var errWaiting = errors.New("waiting for the set")

// stalledBefore reports whether the strategy history says the latest
// Direct rip of j's disc with this MakeMKV version stalled (decisions D66,
// D71). A history that can't be read says no: Direct is tried.
func (e *Engine) stalledBefore(ctx context.Context, j *Job) bool {
	if j.Disc == nil {
		return false
	}
	r, err := e.store.LastResult(ctx, j.Disc.Fingerprint(), e.MakeMKVVersion, Direct)
	if err != nil {
		e.log.Warn("reading the strategy history", "job", j.ID, "err", err)
		return false
	}
	return r == AttemptStalled
}

// record adds an attempt to the strategy history. The history only guides
// the next disc, so a failure to write it is logged, not the job's.
func (e *Engine) record(ctx context.Context, j *Job, s Strategy, result string) {
	if j.Disc == nil {
		return
	}
	a := Attempt{Disc: j.Disc.Fingerprint(), MakeMKV: e.MakeMKVVersion, Strategy: s, Result: result, JobID: j.ID}
	if err := e.store.RecordAttempt(context.WithoutCancel(ctx), a); err != nil {
		e.log.Warn("recording a rip attempt", "job", j.ID, "err", err)
	}
}

// removeMKVs deletes the MKV files directly in dir, keeping its folders
// (the backup).
func removeMKVs(dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}

// sameTitles reports whether a and b hold the same titles, in any order.
func sameTitles(a, b []int) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// checkTitles makes sure every chosen title exists on the scanned disc.
func checkTitles(d *makemkv.Disc, titles []int) error {
	if d == nil {
		return errors.New("no scan to choose titles from")
	}
	for _, t := range titles {
		if !slices.ContainsFunc(d.Titles, func(x makemkv.Title) bool { return x.Index == t }) {
			return fmt.Errorf("title %d is not on the disc", t)
		}
	}
	return nil
}
