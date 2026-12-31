package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/makemkv"
)

// Extras are titles kept beside the film: trailers, deleted scenes and the
// like (DESIGN section 5, decisions D121-D126). They are ripped one at a
// time once the film is imported, so none of them can cost the film.

// Extra is one title to keep beside the film, as the user approved it, and
// how it went.
type Extra struct {
	Title  int         `json:"title"` // MakeMKV's title number
	Name   string      `json:"name"`  // its file's name, before cleaning
	Kind   ExtraKind   `json:"kind"`
	Result ExtraResult `json:"result,omitempty"`
	Why    string      `json:"why,omitempty"` // why it failed
}

// ExtraKind is what an extra is. The value is the subfolder of the film's
// folder it goes in: the eight names that Plex and Jellyfin both read, and
// that Radarr skips (decision D121).
type ExtraKind string

const (
	BehindTheScenes ExtraKind = "Behind The Scenes"
	DeletedScenes   ExtraKind = "Deleted Scenes"
	Featurettes     ExtraKind = "Featurettes"
	Interviews      ExtraKind = "Interviews"
	Scenes          ExtraKind = "Scenes"
	Shorts          ExtraKind = "Shorts"
	Trailers        ExtraKind = "Trailers"
	OtherExtras     ExtraKind = "Other"
)

// ExtraKinds returns every kind, for the review page's list.
func ExtraKinds() []ExtraKind {
	return []ExtraKind{BehindTheScenes, DeletedScenes, Featurettes, Interviews, Scenes, Shorts, Trailers, OtherExtras}
}

// KindOfLabel is the kind for one of TheDiscDB's title types. A type with no
// folder of its own, and a title without a label, are Other.
func KindOfLabel(discdbType string) ExtraKind {
	switch discdbType {
	case "Trailer":
		return Trailers
	case "DeletedScene":
		return DeletedScenes
	case "Featurette":
		return Featurettes
	case "Interview":
		return Interviews
	case "Scene":
		return Scenes
	case "Short":
		return Shorts
	}
	return OtherExtras
}

// ExtraResult is how an extra went.
type ExtraResult string

const (
	ExtraWaiting ExtraResult = ""       // not ripped yet
	ExtraKept    ExtraResult = "kept"   // ripped, checked and in the film's folder
	ExtraThere   ExtraResult = "there"  // the folder had a file of that name, left alone
	ExtraFailed  ExtraResult = "failed" // skipped; Why says why
)

// Limits on a job's extras. The most named extras on one of TheDiscDB's
// movie discs is well under maxExtras.
const (
	MaxExtraName = 200 // characters
	maxExtras    = 200
)

// Validate checks an extra as the user gave it.
func (x Extra) Validate() error {
	switch {
	case strings.TrimSpace(x.Name) == "":
		return fmt.Errorf("title %d needs a name to be kept as an extra", x.Title)
	case !utf8.ValidString(x.Name) || strings.ContainsFunc(x.Name, unicode.IsControl) || utf8.RuneCountInString(x.Name) > MaxExtraName:
		return fmt.Errorf("the name of title %d isn't text of up to %d characters", x.Title, MaxExtraName)
	case !slices.Contains(ExtraKinds(), x.Kind):
		return fmt.Errorf("title %d: %q isn't a kind of extra", x.Title, string(x.Kind))
	}
	return nil
}

// checkExtras checks an approval's extras against the disc and its film.
func checkExtras(d *makemkv.Disc, film int, extras []Extra) error {
	if len(extras) > maxExtras {
		return fmt.Errorf("that is over %d extras", maxExtras)
	}
	seen := map[int]bool{}
	for _, x := range extras {
		if err := checkTitles(d, []int{x.Title}); err != nil {
			return err
		}
		if x.Title == film {
			return fmt.Errorf("title %d is the film: untick it as an extra, or pick another title as the film", film)
		}
		if seen[x.Title] {
			return fmt.Errorf("title %d is listed twice as an extra", x.Title)
		}
		seen[x.Title] = true
		if err := x.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ErrExtraThere is returned by Steps.Extra when the film's folder already
// has a file of the extra's name: it is left as it is (decision D126).
var ErrExtraThere = errors.New("the film's folder already has it")

// AllExtras wraps an error from Steps.Extra that no other extra of the disc
// can get past either: the disc is gone, or the film's folder can't be found.
type AllExtras struct{ Err error }

func (e AllExtras) Error() string { return e.Err.Error() }
func (e AllExtras) Unwrap() error { return e.Err }

// extrasFolder is where an extra is ripped, inside the job's staging folder.
const extrasFolder = "extra"

// extrasBackup is where a backup waits for its extras to be remuxed. It is
// beside the job's staging folder, not in it: Radarr scans that folder for
// the import, and would go through every clip of the disc.
func (e *Engine) extrasBackup(id int64) string {
	return filepath.Join(e.staging, strconv.FormatInt(id, 10)+"-"+backupFolder)
}

// keepBackup puts a verified job's backup where its extras find it, or
// removes it when there are none to make from it.
func (e *Engine) keepBackup(j *Job) error {
	from := filepath.Join(e.StagingDir(j.ID), backupFolder)
	if len(j.Extras) == 0 {
		if err := os.RemoveAll(from); err != nil {
			e.log.Warn("removing the backup", "job", j.ID, "err", err)
		}
		return nil
	}
	if _, err := os.Stat(from); errors.Is(err, os.ErrNotExist) {
		return nil // ripped straight from the disc, or moved before a crash
	}
	return os.Rename(from, e.extrasBackup(j.ID))
}

// ripExtras keeps the job's extras, one at a time, and ends the job Done
// however they went (decision D125): the film is in already. Each result is
// saved as it comes, so a restart goes on with the next one.
func (e *Engine) ripExtras(ctx context.Context, j *Job) error {
	backup, toCopy := "", int64(0) // from the disc
	if j.Strategy == Backup {
		// The film's route, for its extras too: a disc that needs it would
		// stall again. The backup is gone after a first try: the step makes
		// it again, which reads the whole disc, roughly the film's size.
		if backup = e.extrasBackup(j.ID); !isThere(backup) {
			toCopy = titleSize(j.Disc, j.Titles[0])
		}
	}
	dir := filepath.Join(e.StagingDir(j.ID), extrasFolder)
	report := e.progressWriter(j.ID)
	// Progress is of what this run has to do, so that the time left can be
	// worked out from it: extras settled before it don't count.
	total, done := toCopy, int64(0)
	for _, x := range j.Extras {
		if x.Result == ExtraWaiting {
			total += titleSize(j.Disc, x.Title)
		}
	}
	for i := range j.Extras {
		x := &j.Extras[i]
		if x.Result != ExtraWaiting {
			continue
		}
		size := titleSize(j.Disc, x.Title)
		progress := func(p float64) {
			if total > 0 {
				report((float64(done) + p*float64(size+toCopy)) / float64(total))
			}
		}
		progress(0)
		err := os.RemoveAll(dir) // a crashed attempt's file is never trusted
		if err == nil {
			err = e.steps.Extra(ctx, j, *x, backup, dir, progress)
		}
		if err != nil && ctx.Err() != nil {
			return ctx.Err() // interrupted, not failed: it is ripped again
		}
		var all AllExtras
		switch {
		case err == nil:
			x.Result = ExtraKept
		case errors.Is(err, ErrExtraThere):
			x.Result = ExtraThere
		case errors.As(err, &all):
			failWaiting(j, all.Error())
		default:
			x.Result, x.Why = ExtraFailed, bounded(err.Error())
		}
		if err != nil {
			// A stall's evidence is kept for the job's page, as a film's is.
			if f := keepBundle(describe("extra", err)); f != nil {
				j.Failure = f
			}
			e.log.Warn("an extra wasn't added", "job", j.ID, "title", x.Title, "name", x.Name, "err", err)
		}
		if x.Result == ExtraThere {
			total -= size // it took no time
		} else {
			done += size
		}
		if toCopy > 0 && isThere(backup) {
			done, toCopy = done+toCopy, 0
		}
		if err := e.store.SaveExtras(context.WithoutCancel(ctx), j); err != nil {
			return err
		}
	}
	return e.finishExtras(context.WithoutCancel(ctx), j)
}

func isThere(path string) bool { _, err := os.Stat(path); return err == nil }

// finishExtras ends a job whose extras are all settled, and saved so.
// Staging goes first: once the job is Done nothing looks at it again, and a
// crash in between would leave a backup of up to 100 GB there for good.
func (e *Engine) finishExtras(ctx context.Context, j *Job) error {
	e.removeStaging(j.ID)
	return e.move(ctx, j, Done, extrasNote(j))
}

// extrasNote sums up the extras for the job's history.
func extrasNote(j *Job) string {
	n := map[ExtraResult]int{}
	for _, x := range j.Extras {
		n[x.Result]++
	}
	s := fmt.Sprintf("%d of %d extras kept", n[ExtraKept], len(j.Extras))
	if n[ExtraThere] > 0 {
		s += fmt.Sprintf(", %d there already", n[ExtraThere])
	}
	if n[ExtraFailed] > 0 {
		s += fmt.Sprintf(", %d failed", n[ExtraFailed])
	}
	return s
}

// failWaiting marks every extra not ripped yet as failed.
func failWaiting(j *Job, why string) {
	for i := range j.Extras {
		if j.Extras[i].Result == ExtraWaiting {
			j.Extras[i].Result, j.Extras[i].Why = ExtraFailed, bounded(why)
		}
	}
}

// FailedExtras is how many of the job's extras failed.
func (j *Job) FailedExtras() int {
	n := 0
	for _, x := range j.Extras {
		if x.Result == ExtraFailed {
			n++
		}
	}
	return n
}

// RetryExtras tries a finished job's failed extras again (decision D125).
// It returns ErrDriveBusy if another job has the drive by now; that the
// disc is still the job's is checked before anything is ripped.
func (e *Engine) RetryExtras(ctx context.Context, id int64) error {
	j, err := e.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.State != Done || j.FailedExtras() == 0 {
		return fmt.Errorf("job %d has no failed extras to try again", id)
	}
	for i := range j.Extras {
		if j.Extras[i].Result == ExtraFailed {
			j.Extras[i].Result, j.Extras[i].Why = ExtraWaiting, ""
		}
	}
	return e.move(ctx, j, RippingExtras, "trying the failed extras again")
}

// titleSize is the size the scan gave title idx, 0 if it isn't there.
func titleSize(d *makemkv.Disc, idx int) int64 {
	if d == nil {
		return 0
	}
	for _, t := range d.Titles {
		if t.Index == idx {
			return t.SizeBytes
		}
	}
	return 0
}
