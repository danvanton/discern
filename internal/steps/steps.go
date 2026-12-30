// Package steps is the real implementation of jobs.Steps: MakeMKV for the
// disc, Radarr for identifying and importing, the filesystem for the rest.
// It connects the parts; the decisions live in the parts themselves.
package steps

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/danvanton/discern/internal/discdb"
	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/identify"
	"github.com/danvanton/discern/internal/importer"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/settings"
)

// Steps runs each job step against MakeMKV and Radarr.
type Steps struct {
	runner  *makemkv.Runner
	radarr  *importer.Radarr  // nil when Radarr isn't set up
	library *importer.Library // nil when there is no library folder

	// Tray, if set, tells CheckDisc whether a drive's tray has changed since
	// a job's scan (drive.Tracker does).
	Tray interface {
		Generation(drive string) (uint64, bool)
		State(drive string) drive.State
	}

	// An incomplete scan (makemkv.IncompleteScanError) is tried again after
	// ScanRetryDelay, up to ScanAttempts scans in all: the usual cause is a
	// drive still spinning up. A damaged disc fails every attempt.
	ScanAttempts   int
	ScanRetryDelay time.Duration

	// WaitReady, if set, is called before every scan and returns once the
	// drive has a readable disc (drive.WaitReady), so a disc still spinning
	// up isn't scanned. Its error ends the scan.
	WaitReady func(ctx context.Context, drive string) error

	// Log, if set, is told what a step works around by itself, such as
	// MakeMKV removing its expired key.
	Log *slog.Logger

	// DiscRead, if set, is told when a scan, or a rescan that found the
	// job's disc, has read the disc in drive, with the tray generation its
	// read began at: an insertion the watcher reported at or before that
	// generation was this disc, and the app needn't start it again
	// (App.DiscRead, decision D82). It needs Tray.
	DiscRead func(drive string, gen uint64)

	// BeforeRip, if set, runs before a job's titles are ripped: the app uses
	// it to apply the language settings to MakeMKV. Its error stops the rip.
	BeforeRip func(ctx context.Context, j *jobs.Job) error

	// Diagnostics, if set, is the folder where a stalled or hung rip's
	// evidence is saved, one folder per verdict (decision D37).
	Diagnostics string
	// Secrets are removed from a diagnostics bundle before it is written:
	// the MakeMKV key, which a bundle shared in a bug report mustn't carry.
	Secrets []string
	// Trimmed, if set, reports whether the job's rip keeps only chosen
	// languages, so Verify expects smaller files (app.LanguagesChosen).
	Trimmed func(ctx context.Context, j *jobs.Job) (bool, error)
	// Tracks, if set, reads a ripped file's tracks for Verify (Mkvmerge).
	Tracks func(ctx context.Context, file string) (FileTracks, error)
	// Index, if set, returns TheDiscDB's index in use, or nil when there is
	// none yet (App.DiscIndex). Select matches the disc against it.
	Index func() *discdb.Index
	// AutoImport, if set, returns the Settings page's auto-import mode
	// (decision D63). Unset, every disc waits for the user.
	AutoImport func(ctx context.Context) (settings.AutoImport, error)
	// Search, if set, is the movie search Identify uses: Radarr's lookup or
	// TMDb's (decision D98). TheDiscDB's film list isn't one: a disc's name
	// finding a film there would echo the disc match, not confirm it.
	Search identify.Search

	// Target, if set, returns the import target new jobs take (decision
	// D96), or why it isn't ready (App.Target). Select checks the target
	// for the film with it; unset, auto-import never acts.
	Target func(ctx context.Context) (jobs.Target, error)
	// HasMovie reports whether target t already has the movie (decisions
	// D61, D107). New sets it to ask the target's importer; tests replace
	// it.
	HasMovie func(ctx context.Context, t jobs.Target, m jobs.Movie) (bool, error)
	// FreeSpace reads the space left on the filesystem holding a folder,
	// for the backup's room check (decision D68). New sets the system's;
	// tests replace it.
	FreeSpace func(dir string) (int64, error)
	// Mkvmerge is mkvmerge's path, for the Backup + remux strategy; ""
	// when it isn't installed, and then a backup can't be remuxed.
	Mkvmerge string
	// Languages, if set, returns the track choice for j's rip, as the
	// remux applies it (decision D70); nil keeps every track.
	Languages func(ctx context.Context, j *jobs.Job) (*lang.Choice, error)

	info func(ctx context.Context, drive string) (*makemkv.Disc, error) // runner.Info; tests replace it

	mu      sync.Mutex
	scanned map[int64]uint64 // job -> the drive's tray generation at its scan
}

var _ jobs.Steps = (*Steps)(nil)

// New returns the steps. radarr and library are the import targets set up;
// either may be nil.
func New(runner *makemkv.Runner, radarr *importer.Radarr, library *importer.Library) *Steps {
	s := &Steps{
		runner: runner, radarr: radarr, library: library, scanned: map[int64]uint64{},
		ScanAttempts: 3, ScanRetryDelay: 30 * time.Second,
		info: runner.Info,
	}
	s.HasMovie = s.hasMovie
	s.FreeSpace = freeSpace
	return s
}

// scanDisc scans the drive, retrying an incomplete scan, and once at once a
// scan where MakeMKV removed its expired key and asked to be started again
// (makemkv.MsgKeyRemoved, decision D84). It also returns
// the tray generation the successful attempt's read began at, and whether
// that is known (readGeneration).
func (s *Steps) scanDisc(ctx context.Context, drive string) (*makemkv.Disc, uint64, bool, error) {
	keyRemoved := false
	var last error // the last incomplete scan's
	for attempt := 1; ; attempt++ {
		if s.WaitReady != nil {
			if err := s.WaitReady(ctx, drive); err != nil {
				if last != nil {
					// Its messages say what went wrong first.
					err = fmt.Errorf("%w; then the drive wasn't ready for another scan: %w", last, err)
				}
				return nil, 0, false, err
			}
		}
		gen, known := s.readGeneration(ctx, drive)
		d, err := s.info(ctx, drive)
		var exit *makemkv.ExitError
		if errors.As(err, &exit) && exit.Has(makemkv.MsgKeyRemoved) && !keyRemoved {
			keyRemoved = true
			attempt-- // MakeMKV's own restart, not a scan of the disc
			if s.Log != nil {
				s.Log.Warn("MakeMKV removed its expired key and is run again; remove or replace MAKEMKV_KEY, which Discern writes back at every start", "drive", drive)
			}
			continue
		}
		var inc *makemkv.IncompleteScanError
		if !errors.As(err, &inc) {
			return d, gen, known, err
		}
		last = err
		if attempt >= s.ScanAttempts {
			return nil, 0, false, fmt.Errorf("after %d scans: %w", attempt, err)
		}
		select {
		case <-ctx.Done():
			return nil, 0, false, ctx.Err()
		case <-time.After(s.ScanRetryDelay):
		}
	}
}

// trayCatchUp is how long a scan attempt waits for the drive watcher to see
// the drive ready. WaitReady asks the drive itself and the watcher polls
// every few seconds, so the watcher can be behind.
var trayCatchUp = 5 * time.Second

// readGeneration returns the drive's tray generation as a read begins, once
// the watcher has seen the drive ready: an insertion the watcher reports is
// counted before then, so a generation at or below this one is a disc this
// read sees (decision D82). It is unknown without a Tray, or if the watcher
// doesn't see the drive ready in time.
func (s *Steps) readGeneration(ctx context.Context, drv string) (uint64, bool) {
	if s.Tray == nil {
		return 0, false
	}
	if _, known := s.Tray.Generation(drv); !known {
		return 0, false // not watched: no drive control here, or not read yet
	}
	deadline := time.Now().Add(trayCatchUp)
	for s.Tray.State(drv) != drive.DiscOK {
		if !time.Now().Before(deadline) {
			return 0, false
		}
		select {
		case <-ctx.Done():
			return 0, false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return s.Tray.Generation(drv)
}

// read records that j's disc was read at the tray generation gen (known
// when the watcher had seen the drive ready, readGeneration), for CheckDisc
// and the app (DiscRead). If the watcher hadn't caught up, CheckDisc still
// gets before, the generation from before the scan, as it did before D82: a
// tray change after it raises the count past it, so the swap check stays
// safe. Only the app's report needs the watcher to have seen the drive ready.
func (s *Steps) read(j *jobs.Job, gen uint64, known bool, before uint64, beforeKnown bool) {
	if !known && !beforeKnown {
		return
	}
	at := gen
	if !known {
		at = before
	}
	s.mu.Lock()
	s.scanned[j.ID] = at
	s.mu.Unlock()
	if known && s.DiscRead != nil {
		s.DiscRead(j.Drive, gen)
	}
}

func (s *Steps) Scan(ctx context.Context, j *jobs.Job) (*makemkv.Disc, error) {
	before, beforeKnown := s.trayGeneration(j.Drive)
	d, gen, known, err := s.scanDisc(ctx, j.Drive)
	if err == nil {
		s.read(j, gen, known, before, beforeKnown)
	}
	return d, err
}

// CheckDisc confirms the drive still holds the job's disc.
//
// If the tray hasn't changed since the scan (the drive watcher counts every
// change), the disc can't have been swapped, and nothing is read. Otherwise
// (a tray change, a restart since the scan, or a system where drives can't be
// watched), the drive is rescanned and compared with the job's scan. A rescan
// can take minutes on a UHD disc, but it is the only reliable test: many discs
// share a volume label, so the label alone can't tell two discs apart.
func (s *Steps) CheckDisc(ctx context.Context, j *jobs.Job) error {
	gen, known := s.trayGeneration(j.Drive)
	s.mu.Lock()
	at, scanned := s.scanned[j.ID]
	s.mu.Unlock()
	if known && scanned && at == gen {
		return nil
	}
	now, rgen, rknown, err := s.scanDisc(ctx, j.Drive)
	if err != nil {
		return err
	}
	if !SameDisc(j.Disc, now) {
		return jobs.ErrDiscChanged
	}
	// The rescan is the newer drive list, for a backup's drive number
	// (decision D72), and the only one a scan saved before v0.2.4 gets. The
	// engine saves it with the job at its next move. A rescan without one
	// leaves the saved list as it is.
	if len(now.Drives) > 0 {
		j.Disc.Drives = now.Drives
	}
	s.read(j, rgen, rknown, gen, known)
	return nil
}

func (s *Steps) trayGeneration(drive string) (uint64, bool) {
	if s.Tray == nil {
		return 0, false
	}
	return s.Tray.Generation(drive)
}

// Identify finds the movie from the disc's names with the movie search
// (identify.FromDisc). Without one it finds none: TheDiscDB names a disc it
// knows at the select step, and the user picks the movie for any other
// (decision D98).
func (s *Steps) Identify(ctx context.Context, j *jobs.Job) (*jobs.Movie, error) {
	if s.Search == nil {
		return nil, nil
	}
	if j.Disc == nil {
		return nil, errors.New("no scan to identify the disc from")
	}
	f, err := identify.FromDisc(ctx, s.Search, j.Disc.Name, j.Disc.Volume)
	if f == nil {
		return nil, err
	}
	if f.Runtime == 0 {
		// TMDb's search has no runtimes; its details do. The runtime is only
		// a clue for a movie split across discs (decision D75), so a failed
		// lookup leaves it unknown rather than failing the step.
		if d, err := s.Search.ByTMDb(ctx, f.TMDbID); err == nil && d.TMDbID == f.TMDbID {
			f.Runtime = d.Runtime
		}
	}
	return &jobs.Movie{TMDbID: f.TMDbID, Title: f.Title, Year: f.Year, Runtime: f.Runtime}, nil
}

// Rip saves each chosen title. makemkvcon needs an empty folder per rip (the
// watchdog measures everything in it), so each title is ripped into a
// subfolder and its file then moved up into dir, where Verify and Import
// look. Progress is reported for all titles together, weighted by size.
func (s *Steps) Rip(ctx context.Context, j *jobs.Job, dir string, progress func(float64)) error {
	if s.BeforeRip != nil {
		if err := s.BeforeRip(ctx, j); err != nil {
			return jobs.NotStarted{Err: err}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return jobs.NotStarted{Err: err}
	}
	sizes := titleSizes(j)
	var total, done int64
	for _, t := range j.Titles {
		total += sizes[t]
	}
	for _, t := range j.Titles {
		sub := filepath.Join(dir, fmt.Sprintf(".rip-t%02d", t))
		size := sizes[t]
		onProgress := func(p makemkv.Progress) {
			if progress == nil || p.Max <= 0 || total <= 0 {
				return
			}
			frac := float64(p.Total) / float64(p.Max)
			progress((float64(done) + frac*float64(size)) / float64(total))
		}
		res, err := s.runner.Rip(ctx, j.Drive, t, sub, onProgress)
		if err != nil {
			return fmt.Errorf("title %d: %w", t, s.saveDiagnostics(j, err))
		}
		for _, f := range res.OutputFiles {
			if err := os.Rename(f, filepath.Join(dir, filepath.Base(f))); err != nil {
				return err
			}
		}
		if err := os.Remove(sub); err != nil {
			return err
		}
		done += size
	}
	return nil
}

// Import hands the rip to the job's own target (decision D104), whatever
// the Settings page says now. A job with no target, or one whose target
// isn't set up any more, fails closed. The note is the target's word to the
// user about an import that is done.
func (s *Steps) Import(ctx context.Context, j *jobs.Job, dir string) (note string, err error) {
	switch j.Target {
	case jobs.TargetRadarr:
		if s.radarr == nil {
			return "", errors.New("this job imports into Radarr, which isn't set up any more (DISCERN_RADARR_*)")
		}
		return s.radarr.Import(ctx, j, dir)
	case jobs.TargetLibrary:
		if s.library == nil {
			return "", errors.New("this job imports into the library, whose folder isn't set up any more (DISCERN_LIBRARY_DIR)")
		}
		return "", s.library.Import(ctx, j, dir)
	}
	return "", fmt.Errorf("job %d has no import target: %w", j.ID, j.Target.Validate())
}

func titleSizes(j *jobs.Job) map[int]int64 {
	sizes := map[int]int64{}
	if j.Disc != nil {
		for _, t := range j.Disc.Titles {
			sizes[t.Index] = t.SizeBytes
		}
	}
	return sizes
}
