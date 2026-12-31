package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/danvanton/discern/internal/importer"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/selector"
	"github.com/danvanton/discern/internal/settings"
)

// The import targets (decisions D96-D101): Radarr is set up when the app
// has a Radarr client; the Library target when LibraryDir is set.

// TargetOption is one import target as the Settings page offers it: whether
// it is ready, and why not.
type TargetOption struct {
	Target jobs.Target
	Ready  bool
	Why    string // why it isn't ready; "" when it is
}

// Target returns the import target new jobs take (decision D104): the one
// saved on the Settings page, or with none saved the one set up, Radarr if
// both are. It fails when that target isn't ready, saying why, so nothing
// is ripped for a target that can't take it.
func (a *App) Target(ctx context.Context) (jobs.Target, error) {
	st, err := a.store.Settings(ctx)
	if err != nil {
		return "", fmt.Errorf("the settings can't be read: %w", err)
	}
	t := a.targetOf(st)
	if err := a.TargetReady(t); err != nil {
		return "", err
	}
	return t, nil
}

// targetOf is the target the settings choose.
func (a *App) targetOf(st settings.Settings) jobs.Target {
	switch {
	case st.Target != "":
		return st.Target
	case a.radarr == nil && a.LibraryDir != "":
		return jobs.TargetLibrary
	}
	return jobs.TargetRadarr
}

// TargetReady says why target t can't take imports, or nil when it can.
// The Library target needs its folder, a folder Discern can write to, on
// the same filesystem as staging, so the move is a rename (decision D101).
func (a *App) TargetReady(t jobs.Target) error {
	switch t {
	case jobs.TargetRadarr:
		if a.radarr == nil {
			return errors.New("Radarr isn't set up: set DISCERN_RADARR_URL, DISCERN_RADARR_API_KEY and DISCERN_RADARR_ROOT_FOLDER")
		}
		return nil
	case jobs.TargetLibrary:
		return a.libraryReady()
	}
	return t.Validate()
}

// ExtrasReady says why extras can't be kept beside a film imported into t,
// or nil when they can (decision D121): Discern moves them into the film's
// folder itself, so it must see the library, Radarr's too, on staging's
// filesystem.
func (a *App) ExtrasReady(t jobs.Target) error {
	if t == jobs.TargetRadarr && a.LibraryDir == "" {
		return errors.New("Discern can't see Radarr's library folder: mount it and set DISCERN_LIBRARY_DIR to it")
	}
	return a.libraryReady()
}

// checkExtras refuses an approval's extras that could only fail after the
// film is ripped: no way to put them in its folder, two that would be one
// file, or a title too large to be anything but a loop (decision D116).
// movie is the one the approval chooses, nil to keep the job's.
func (a *App) checkExtras(ctx context.Context, id int64, movie *jobs.Movie, extras []jobs.Extra) error {
	if len(extras) == 0 {
		return nil
	}
	t, err := a.Target(ctx)
	if err != nil {
		return err
	}
	if err := a.ExtrasReady(t); err != nil {
		return fmt.Errorf("extras can't be kept: %w", err)
	}
	j, err := a.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if j.Disc != nil {
		for _, t := range j.Disc.Titles {
			if selector.OverDisc(t.SizeBytes) && slices.ContainsFunc(extras, func(x jobs.Extra) bool { return x.Title == t.Index }) {
				return fmt.Errorf("title %d claims more data than any disc holds: it is a loop, not an extra", t.Index)
			}
		}
	}
	if movie == nil {
		movie = j.Movie
	}
	if a.ExtrasFolder != nil && movie != nil {
		if err := a.ExtrasFolder(ctx, t, *movie); err != nil {
			return fmt.Errorf("extras can't be kept: %w", err)
		}
	}
	return importer.CheckExtras(extras)
}

// libraryCheckEvery is how long a library check's answer is kept: the
// Settings page, the review page, every approval and the dashboard's health
// all ask, and each check writes a file in the library.
const libraryCheckEvery = time.Minute

// libraryReady is checkLibrary's answer. A pass is kept libraryCheckEvery;
// a failure isn't kept, so a mount that is fixed counts at once, while one
// that is lost is noticed within a minute.
func (a *App) libraryReady() error {
	a.libMu.Lock()
	defer a.libMu.Unlock()
	if !a.libOK.IsZero() && time.Since(a.libOK) < libraryCheckEvery {
		return nil
	}
	err := a.checkLibrary()
	if err == nil {
		a.libOK = time.Now()
	}
	return err
}

func (a *App) checkLibrary() error {
	if a.LibraryDir == "" {
		return errors.New("there is no library folder: set DISCERN_LIBRARY_DIR")
	}
	fi, err := os.Stat(a.LibraryDir)
	switch {
	case err != nil:
		return fmt.Errorf("the library folder can't be read: %w", err)
	case !fi.IsDir():
		return fmt.Errorf("the library folder %s isn't a folder", a.LibraryDir)
	}
	f, err := os.CreateTemp(a.LibraryDir, ".discern-write-check-*")
	if err != nil {
		return fmt.Errorf("Discern can't write to the library folder %s: %w", a.LibraryDir, err)
	}
	f.Close()
	if err := os.Remove(f.Name()); err != nil && a.log != nil {
		a.log.Warn("couldn't remove the library's write check", "file", f.Name(), "err", err)
	}
	if a.SameFilesystem == nil {
		return errors.New("Discern can't check that staging and the library share a filesystem")
	}
	same, err := a.SameFilesystem(a.StagingDir, a.LibraryDir)
	switch {
	case err != nil:
		return fmt.Errorf("Discern can't tell whether staging and the library share a filesystem: %w", err)
	case !same:
		return fmt.Errorf("staging (%s) and the library (%s) are on different filesystems, so a rip can't be moved by a rename: mount one folder that holds both", a.StagingDir, a.LibraryDir)
	}
	return nil
}

// TargetOptions are both targets with whether each is ready, for the
// Settings page.
func (a *App) TargetOptions() []TargetOption {
	var out []TargetOption
	for _, t := range []jobs.Target{jobs.TargetRadarr, jobs.TargetLibrary} {
		o := TargetOption{Target: t, Ready: true}
		if err := a.TargetReady(t); err != nil {
			o.Ready, o.Why = false, err.Error()
		}
		out = append(out, o)
	}
	return out
}

// CurrentTarget is the target the saved settings choose, ready or not, for
// the pages.
func (a *App) CurrentTarget(st settings.Settings) jobs.Target { return a.targetOf(st) }

// Naming is the Settings page's naming preset, for the Library target.
func (a *App) Naming(ctx context.Context) (settings.Naming, error) {
	st, err := a.store.Settings(ctx)
	if err != nil {
		return "", err
	}
	if err := st.Naming.Validate(); err != nil {
		return "", err
	}
	return st.Naming.Or(), nil
}
