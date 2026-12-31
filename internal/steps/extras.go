package steps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/danvanton/discern/internal/importer"
	"github.com/danvanton/discern/internal/jobs"
)

// Extra rips one extra and moves it into the film's folder (decisions
// D121-D126). It is the film's own steps run for one title: a rip or a
// remux, with the same track choice, then the same check.
func (s *Steps) Extra(ctx context.Context, j *jobs.Job, x jobs.Extra, backupDir, dir string, progress func(float64)) error {
	film, err := s.filmFolder(ctx, j)
	if err != nil {
		return jobs.AllExtras{Err: fmt.Errorf("the film's folder: %w", err)}
	}
	// Before the rip, which it saves: also after a crash between the move
	// and its record.
	if there, err := importer.HasExtra(film, x); err != nil {
		return err
	} else if there {
		return jobs.ErrExtraThere
	}

	// Also before the rip: it would be lost.
	if err := importer.CanPlaceExtra(film, x); err != nil {
		return err
	}

	one := *j
	one.Titles = []int{x.Title}
	if backupDir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if _, err := os.Stat(backupDir); errors.Is(err, os.ErrNotExist) {
			whole := progress
			if err := s.backupAgain(ctx, &one, backupDir, dir, func(p float64) { whole(p * backupShare) }); err != nil {
				return err
			}
			progress = func(p float64) { whole(backupShare + p*(1-backupShare)) }
		} else if err != nil {
			return err
		}
		if _, err := s.Remux(ctx, &one, backupDir, dir, progress); err != nil {
			return err
		}
	} else {
		// Before every extra: the tray may have been opened since the last.
		// It costs nothing while the tray hasn't moved.
		if err := s.CheckDisc(ctx, j); err != nil {
			return jobs.AllExtras{Err: fmt.Errorf("checking the disc: %w", err)}
		}
		if err := s.Rip(ctx, &one, dir, progress); err != nil {
			return err
		}
	}
	if err := s.Verify(ctx, &one, dir); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if err != nil {
		return err
	}
	if len(files) != 1 {
		return fmt.Errorf("found %d files for one extra", len(files)) // Verify checked it
	}
	return importer.PlaceExtra(film, files[0], x)
}

// backupShare is how much of an extra's progress is the backup made for it:
// reading the disc takes far longer than the remux after it.
const backupShare = 0.95

// backupAgain makes the backup the extras are remuxed from, when the one the
// film came from is gone: extras tried again after the job ended. It is made
// inside dir, which a crash leaves to be emptied, and only a complete one is
// moved to backupDir. An error past the first check is one every other
// extra would meet too.
func (s *Steps) backupAgain(ctx context.Context, one *jobs.Job, backupDir, dir string, progress func(float64)) error {
	if err := s.Fallback(ctx, one, dir); errors.Is(err, jobs.ErrNoRoom) {
		return jobs.AllExtras{Err: err}
	} else if err != nil {
		return err
	}
	if err := s.CheckDisc(ctx, one); err != nil {
		return jobs.AllExtras{Err: fmt.Errorf("checking the disc: %w", err)}
	}
	tmp := filepath.Join(dir, "backup")
	if err := s.Backup(ctx, one, tmp, progress); err != nil {
		return jobs.AllExtras{Err: fmt.Errorf("backing up the disc again: %w", err)}
	}
	return os.Rename(tmp, backupDir)
}

// ExtrasFolder says why extras of film m couldn't go beside it in target t,
// as far as that is known before the import; nil when nothing is wrong.
func (s *Steps) ExtrasFolder(ctx context.Context, t jobs.Target, m jobs.Movie) error {
	if t != jobs.TargetRadarr || s.radarr == nil {
		return nil // the library's folder is Discern's own to make
	}
	return s.radarr.CheckFolder(ctx, m)
}

// filmFolder is the folder the job's film was imported into.
func (s *Steps) filmFolder(ctx context.Context, j *jobs.Job) (string, error) {
	switch {
	case j.Movie == nil:
		return "", errors.New("the job has no movie")
	case j.Target == jobs.TargetRadarr && s.radarr != nil:
		return s.radarr.FilmFolder(ctx, *j.Movie)
	case j.Target == jobs.TargetLibrary && s.library != nil:
		return s.library.FilmFolder(ctx, *j.Movie)
	}
	return "", fmt.Errorf("the import target %q isn't set up any more", string(j.Target))
}
