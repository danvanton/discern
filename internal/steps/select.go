package steps

import (
	"context"
	"errors"
	"fmt"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/selector"
	"github.com/danvanton/discern/internal/settings"
)

// Select asks the selector (internal/selector) which titles are the movie,
// with TheDiscDB's index when there is one, then decides whether the job
// may go on without asking (auto).
func (s *Steps) Select(ctx context.Context, j *jobs.Job) (jobs.Selection, error) {
	// At this step the job's note is only ever a failed lookup's (D115).
	in := selector.Input{Disc: j.Disc, Movie: j.Movie, LookupFailed: j.Note}
	if s.Index != nil {
		if ix := s.Index(); ix != nil {
			in.Indexed = true
			in.Match, in.Tied = ix.Lookup(j.Disc, nil)
		}
	}
	sel := selector.Decide(in)
	// The target already having the film is checked before the rip, so the
	// review page can say so and auto-import doesn't rip it (decision D105).
	movie := j.Movie
	if movie == nil {
		movie = sel.Movie
	}
	targetWhy := "there is no movie to look for in the import target"
	if movie != nil {
		var has bool
		targetWhy, has = s.targetHas(ctx, *movie)
		if has {
			sel.Has = targetWhy
		}
	}
	s.auto(ctx, in, &sel, targetWhy)
	return sel, nil
}

// auto applies the Settings page's auto-import mode (decisions D60-D63).
// Off, nothing changes. Otherwise a sure choice (selector.Unsure) for a
// movie the import target doesn't have yet (targetWhy empty) is marked Auto
// when the mode is on, or Trial when it is on trial; anything else gets the
// reason as Wait. Every doubt fails closed: settings that can't be read, or
// a target that can't be asked, leave the job waiting for the user, never
// ripping.
func (s *Steps) auto(ctx context.Context, in selector.Input, sel *jobs.Selection, targetWhy string) {
	if s.AutoImport == nil {
		return
	}
	mode, err := s.AutoImport(ctx)
	if err == nil {
		err = mode.Validate() // a mode from a newer Discern
	}
	if err != nil {
		sel.Wait = fmt.Sprintf("the auto-import setting can't be read (%v)", err)
		return
	}
	if mode != settings.AutoTrial && mode != settings.AutoOn {
		return
	}
	if why := selector.Unsure(in, *sel); why != "" {
		sel.Wait = why
		return
	}
	if targetWhy != "" {
		sel.Wait = targetWhy
		return
	}
	if mode == settings.AutoTrial {
		sel.Trial = true
		return
	}
	sel.Auto = true
}

// targetHas says why m can't be imported without asking because of the
// import target chosen on the Settings page (decisions D61, D100), or ""
// when the target is ready and doesn't have it yet. has is true when the
// reason is that the target already has the film.
func (s *Steps) targetHas(ctx context.Context, m jobs.Movie) (why string, has bool) {
	if s.Target == nil {
		return "the import target can't be read", false
	}
	t, err := s.Target(ctx)
	if err != nil {
		return fmt.Sprintf("the import target isn't ready (%v)", err), false
	}
	why, err = s.Has(ctx, t, m)
	if err != nil {
		return err.Error(), false
	}
	return why, why != ""
}

// Has says why target t can't take m because it already has the film
// ("Radarr already has Alien (1979)"), or "" when it doesn't (decisions
// D61, D105). An error means it couldn't be asked. The engine asks it again
// when the user approves.
func (s *Steps) Has(ctx context.Context, t jobs.Target, m jobs.Movie) (string, error) {
	who := targetNoun(t)
	if s.HasMovie == nil {
		return "", fmt.Errorf("%s can't be asked whether it has %s", who, m.Name())
	}
	has, err := s.HasMovie(ctx, t, m)
	switch {
	case err != nil:
		return "", fmt.Errorf("%s couldn't be asked whether it has %s (%v)", who, m.Name(), err)
	case has:
		return fmt.Sprintf("%s already has %s", who, m.Name()), nil
	}
	return "", nil
}

// hasMovie asks t's importer whether it has m: Radarr whether it has a file
// for it, the library whether a folder holds it (decision D107).
func (s *Steps) hasMovie(ctx context.Context, t jobs.Target, m jobs.Movie) (bool, error) {
	switch t {
	case jobs.TargetRadarr:
		if s.radarr == nil {
			return false, errors.New("Radarr isn't set up")
		}
		if m.TMDbID <= 0 {
			return false, errors.New("Radarr needs the movie's TMDb id")
		}
		return s.radarr.HasFile(ctx, m.TMDbID)
	case jobs.TargetLibrary:
		if s.library == nil {
			return false, errors.New("the library folder isn't set up")
		}
		folder, err := s.library.Has(ctx, m)
		return folder != "", err
	}
	return false, t.Validate()
}

// targetNoun names a target in a sentence.
func targetNoun(t jobs.Target) string {
	if t == jobs.TargetLibrary {
		return "the library"
	}
	return "Radarr"
}

// SameDisc reports whether two scans are of the same disc: the same label
// and the same titles, by playlist, length and size. Either scan missing
// counts as different, so a job without a scan never rips.
func SameDisc(a, b *makemkv.Disc) bool {
	if a == nil || b == nil || a.Volume != b.Volume || len(a.Titles) != len(b.Titles) {
		return false
	}
	for i := range a.Titles {
		x, y := a.Titles[i], b.Titles[i]
		if x.Index != y.Index || x.SourceFile != y.SourceFile || x.Duration != y.Duration || x.SizeBytes != y.SizeBytes {
			return false
		}
	}
	return true
}
