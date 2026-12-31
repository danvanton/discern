// Package app ties Discern's parts together at run time: it starts a job's
// run when a disc goes in or the user acts, resumes jobs after a restart,
// ejects finished discs, and reports health. It holds no logic of its own
// about discs or Radarr; that lives in the parts.
package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/discdb"
	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/identify"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/poster"
	"github.com/danvanton/discern/internal/radarr"
	"github.com/danvanton/discern/internal/settings"
	"github.com/danvanton/discern/internal/steps"
	"github.com/danvanton/discern/internal/store"
)

// App runs jobs in the background and answers the web UI.
type App struct {
	store  *store.Store
	engine *jobs.Engine
	radarr *radarr.Client // nil when Radarr isn't set up
	log    *slog.Logger

	// The movie search (decision D98) and which one it is; TheDiscDB's
	// film list until UseSearch sets another.
	movies    identify.Search
	searchSrc string

	// LibraryDir is the Library target's folder, "" when it isn't set up;
	// StagingDir is where rips wait. They must share a filesystem for the
	// Library target (decision D101), which SameFilesystem checks
	// (samefs.Check; tests replace it).
	LibraryDir, StagingDir string
	SameFilesystem         func(a, b string) (bool, error)
	// ExtrasFolder says why a film's extras couldn't go beside it, asked
	// before the rip (steps.ExtrasFolder; nil asks nobody).
	ExtrasFolder func(context.Context, jobs.Target, jobs.Movie) error
	// When the library check last passed; kept a minute (libraryReady).
	libMu sync.Mutex
	libOK time.Time

	// Drives are the device paths Discern manages.
	Drives []string
	// MakeMKVCon is the makemkvcon path, checked by Health.
	MakeMKVCon string
	// Eject, if set, is called with the drive when a job finishes and the
	// Settings page has eject on (decision D25).
	Eject func(device string) error
	// MakeMKVSettings is MakeMKV's settings.conf, where the language choice
	// goes before each rip; empty to leave it alone (development).
	MakeMKVSettings string
	// Posters, if set, fetches a job's poster once its movie is known.
	Posters *poster.Cache
	// Trays, if set, says what each drive's tray is doing.
	Trays *drive.Tracker
	// TrayGeneration, if set, counts each drive's tray changes
	// (drive.Tracker.Generation), to tell a disc a scan has read from one
	// that went in after it (decision D82).
	TrayGeneration func(drive string) (uint64, bool)
	// DiagnosticsDir is where stalled rips' evidence is saved (decision D37).
	DiagnosticsDir string
	// Catalog, if set, is TheDiscDB's disc data (decision D38).
	Catalog *discdb.Catalog

	base context.Context // runs end when this does (shutdown)
	wg   sync.WaitGroup

	mu      sync.Mutex
	pending map[string]bool      // drives with a new disc waiting for the drive to free up
	live    map[string]liveEntry // how each drive's rip is going (decision D30)
	scan    map[string]scanEntry // how each drive's scan is going (decision D85)
	// The tray generation at which a waiting disc went in, and at which each
	// drive's disc was last read by a scan, when known (decision D82).
	pendingAt, readAt map[string]uint64
}

// liveEntry is a rip's latest report, and when it came.
type liveEntry struct {
	makemkv.Live
	at time.Time
}

// liveFresh is how old a rip's report may be and still be shown: a few
// watchdog samples. Anything older belongs to a rip that has ended.
const liveFresh = 2 * time.Minute

// New returns an App whose job runs stop when base is cancelled.
func New(base context.Context, st *store.Store, engine *jobs.Engine, rc *radarr.Client, log *slog.Logger) *App {
	a := &App{store: st, engine: engine, radarr: rc, log: log, base: base,
		pending: map[string]bool{}, pendingAt: map[string]uint64{}, readAt: map[string]uint64{},
		live: map[string]liveEntry{}, scan: map[string]scanEntry{}}
	a.movies, a.searchSrc = discdbSearch{index: a.DiscIndex}, SearchDiscDB
	return a
}

// start runs a job in the background. A job already running is left alone.
func (a *App) start(id int64) {
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		// A part that waits for its set when this run ends is ejected only if
		// this run brought it there: after a restart, the drive may hold the
		// next disc already.
		wasWaiting := false
		if j, err := a.store.Job(context.WithoutCancel(a.base), id); err == nil {
			wasWaiting = j.State == jobs.WaitingForSet
		}
		err := a.engine.Run(a.base, id)
		if !errors.Is(err, jobs.ErrRunning) {
			// The run stopped: its rip, if any, has ended, and the movie is
			// known by now if identification found it.
			if j, jerr := a.store.Job(context.WithoutCancel(a.base), id); jerr == nil {
				a.endLive(j.Drive)
				a.fetchPoster(j.Movie)
			}
		}
		switch {
		case errors.Is(err, jobs.ErrRunning):
			return
		case errors.Is(err, context.Canceled):
			a.log.Info("job interrupted; it resumes at the next start", "job", id)
			return
		case err != nil:
			a.log.Error("job run stopped", "job", id, "err", err)
			return
		}
		j, err := a.store.Job(context.WithoutCancel(a.base), id)
		if err != nil || j.State.Active() {
			return
		}
		// The drive is free. A disc that went in meanwhile gets its job now,
		// and is not ejected: it is the next disc, not this job's.
		if a.startPending(j.Drive) {
			return
		}
		// A part waiting for its set is done with its disc: the next one goes
		// in (decision D76).
		finished := j.State == jobs.Done || (j.State == jobs.WaitingForSet && !wasWaiting)
		if finished && a.Eject != nil && !a.driveInUse(j.Drive, j.ID) {
			st, err := a.store.Settings(context.WithoutCancel(a.base))
			switch {
			case err != nil:
				a.log.Warn("not ejecting: the settings can't be read", "drive", j.Drive, "err", err)
			case !st.Eject:
				// Off on the Settings page: the tray stays shut.
			case j.FailedExtras() > 0:
				// They can only be tried again while the disc is in (D125).
				a.log.Info("not ejecting: some extras failed and can be tried again", "job", j.ID, "drive", j.Drive, "failed", j.FailedExtras())
			default:
				if err := a.Eject(j.Drive); err != nil {
					a.log.Warn("eject failed", "drive", j.Drive, "err", err)
				} else {
					a.log.Info("disc ejected", "drive", j.Drive)
				}
			}
		}
	}()
}

// driveInUse reports whether a job other than id holds drive. A set's join
// and its import don't hold the drive (decision D76), so the next disc may be
// in it and ripping by the time the joiner is done: that disc isn't ejected.
// When the jobs can't be read, the drive counts as in use: no eject is
// better than a wrong one.
func (a *App) driveInUse(drive string, id int64) bool {
	active, err := a.store.ActiveJobs(context.WithoutCancel(a.base))
	if err != nil {
		a.log.Warn("not ejecting: the jobs can't be read", "drive", drive, "err", err)
		return true
	}
	for _, other := range active {
		if other.Drive == drive && other.ID != id {
			return true
		}
	}
	return false
}

// startPending starts the job for a disc that went in while drive was busy,
// and reports whether there was one.
func (a *App) startPending(drive string) bool {
	a.mu.Lock()
	waiting := a.pending[drive]
	delete(a.pending, drive)
	delete(a.pendingAt, drive)
	a.mu.Unlock()
	if !waiting {
		return false
	}
	a.log.Info("starting the disc that went in while the drive was busy", "drive", drive)
	if _, err := a.DiscInserted(a.base, drive); err != nil {
		a.log.Warn("not starting a job", "drive", drive, "err", err)
	}
	return true
}

// DiscRead is the scan step's report that the disc in drive was read by a
// scan, or by a rescan that found the job's disc, starting at the tray
// generation gen (Steps.DiscRead). A disc that went in at or before gen is
// the disc that was read: it is forgotten, as starting it once the drive
// frees up would only scan the same disc twice (decision D82). One that went
// in later, during the rip say, is still waiting. A scan that fails reports
// nothing, so its waiting disc still gets a job of its own.
func (a *App) DiscRead(drive string, gen uint64) {
	a.mu.Lock()
	a.readAt[drive] = gen
	at, known := a.pendingAt[drive]
	covered := a.pending[drive] && known && at <= gen
	if covered {
		delete(a.pending, drive)
		delete(a.pendingAt, drive)
	}
	a.mu.Unlock()
	if covered {
		a.log.Info("the disc that went in while the drive was busy is the one the job read", "drive", drive)
	}
}

// alreadyRead reports whether the disc the watcher just reported in drive
// was read already: a scan read the drive at or after the tray generation
// it went in at (decision D82). The caller holds a.mu.
func (a *App) alreadyRead(drive string) (gen uint64, known, read bool) {
	if a.TrayGeneration == nil {
		return 0, false, false
	}
	gen, known = a.TrayGeneration(drive)
	at, scanned := a.readAt[drive]
	return gen, known, known && scanned && gen <= at
}

// Pending reports whether a new disc is waiting for drive to free up.
func (a *App) Pending(drive string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pending[drive]
}

// DiscInserted starts a job for the disc in drive.
func (a *App) DiscInserted(ctx context.Context, drive string) (*jobs.Job, error) {
	if !a.knows(drive) {
		return nil, fmt.Errorf("%s is not one of Discern's drives", drive)
	}
	j, err := a.store.CreateJob(ctx, drive)
	if err != nil {
		return nil, err
	}
	a.log.Info("job created", "job", j.ID, "drive", drive)
	a.start(j.ID)
	return j, nil
}

// OnDisc is DiscInserted for the drive watcher, which has nobody to return
// an error to. A disc that goes in while the drive's job waits for approval
// replaces that job (decision D58). One that goes in while the drive's job
// is further on (ripping, say) is remembered, and gets its job when the
// drive frees up: the watcher only reports changes, so it won't report this
// disc again.
func (a *App) OnDisc(ctx context.Context, drive string) {
	_, err := a.DiscInserted(ctx, drive)
	// A disc went in, so a job waiting for approval lost its disc, even if
	// the tray was swapped between two polls and never read as open
	// (decision D58): the new disc takes the drive.
	if errors.Is(err, jobs.ErrDriveBusy) && a.withdrawWaiting(ctx, drive, "another disc went in") {
		_, err = a.DiscInserted(ctx, drive)
	}
	if errors.Is(err, jobs.ErrDriveBusy) {
		a.mu.Lock()
		gen, known, read := a.alreadyRead(drive)
		if !read {
			a.pending[drive] = true
			if known {
				a.pendingAt[drive] = gen
			}
		}
		a.mu.Unlock()
		if read {
			a.log.Info("the drive reported the disc its job has read already", "drive", drive)
			return
		}
		a.log.Info("a new disc went in while the drive is busy; it starts when the current job ends", "drive", drive)
		return
	}
	if err != nil {
		a.log.Warn("not starting a job", "drive", drive, "err", err)
	}
}

// OnDiscRemoved is the drive watcher's report that a drive has no disc: its
// tray opened, or it reads as empty, also at start. The drive's job, if it
// is waiting for approval, is cancelled, and the next disc to go in starts
// afresh (decision D58). A disc that was waiting for the drive (Pending) is
// gone too. A job in any other state is left to its step: a scan reports
// the disc it couldn't read (the tray isn't always locked while MakeMKV
// reads: it was opened during a scan on the homelab), and a rip checks its
// disc before it starts.
func (a *App) OnDiscRemoved(ctx context.Context, drive string) {
	a.mu.Lock()
	delete(a.pending, drive)
	delete(a.pendingAt, drive)
	a.mu.Unlock()
	a.withdrawWaiting(ctx, drive, "the disc was taken out")
}

// withdrawWaiting cancels drive's job if it is waiting for approval, with
// reason as its note, and reports whether it did.
func (a *App) withdrawWaiting(ctx context.Context, drive, reason string) bool {
	active, err := a.store.ActiveJobs(ctx)
	if err != nil {
		a.log.Warn("the jobs can't be read", "drive", drive, "err", err)
		return false
	}
	withdrawn := false
	for _, j := range active {
		if j.Drive != drive || j.State != jobs.NeedsYou {
			continue
		}
		ok, err := a.engine.Withdraw(ctx, j.ID, reason)
		switch {
		case err != nil:
			a.log.Warn("the waiting job couldn't be cancelled", "job", j.ID, "drive", drive, "err", err)
		case ok:
			a.log.Info("waiting job cancelled", "job", j.ID, "drive", drive, "reason", reason)
			withdrawn = true
		}
	}
	return withdrawn
}

// Approve starts the rip the user approved. The disc's own track choice, if
// there is one (decision D34), is checked like the Settings page's.
func (a *App) Approve(ctx context.Context, id int64, ap jobs.Approval) error {
	if ap.Languages != nil {
		if err := ap.Languages.Validate(); err != nil {
			return err
		}
	}
	if err := a.checkExtras(ctx, id, ap.Movie, ap.Extras); err != nil {
		return err
	}
	if err := a.engine.Approve(ctx, id, ap); err != nil {
		return err
	}
	// The user may have chosen a different movie: its poster is wanted now,
	// not when the rip ends.
	a.fetchPoster(ap.Movie)
	a.start(id)
	return nil
}

func (a *App) Retry(ctx context.Context, id int64) error {
	if err := a.engine.Retry(ctx, id); err != nil {
		return err
	}
	a.start(id)
	return nil
}

// RetryWithBackup rips a job that failed ripping again, with the Backup +
// remux strategy (decision D69).
func (a *App) RetryWithBackup(ctx context.Context, id int64) error {
	if err := a.engine.RetryWithBackup(ctx, id); err != nil {
		return err
	}
	a.start(id)
	return nil
}

// RetryExtras tries a finished job's failed extras again (decision D125).
func (a *App) RetryExtras(ctx context.Context, id int64) error {
	if err := a.engine.RetryExtras(ctx, id); err != nil {
		return err
	}
	a.start(id)
	return nil
}

func (a *App) Cancel(ctx context.Context, id int64) error {
	j, err := a.store.Job(ctx, id)
	if err != nil {
		return err
	}
	if err := a.engine.Cancel(ctx, id); err != nil {
		return err
	}
	a.startPending(j.Drive)
	return nil
}

// Resume starts every job a previous run left unfinished.
func (a *App) Resume(ctx context.Context) error {
	ids, err := a.engine.ResumableJobs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		a.log.Info("resuming job", "job", id)
		a.start(id)
	}
	// Posters that failed, or jobs from before posters existed: the
	// dashboard shows the active jobs and the recent ones. A poster is
	// decoration, so a failed read here is logged, never a reason not to start.
	// Posters no job on the dashboard uses (search results nobody picked,
	// jobs too old to be listed) are removed; a job's page fetches its
	// own again if it is viewed.
	// Parts waiting for their set count too, however old: a stalled part's
	// bundle must outlive the wait for the next disc.
	active, err := a.store.ActiveJobs(ctx)
	if err == nil {
		var recent, waiting []*jobs.Job
		recent, err = a.store.RecentJobs(ctx, RecentShown)
		if err == nil {
			waiting, err = a.store.WaitingJobs(ctx)
		}
		if err == nil {
			keep, bundles := map[int]bool{}, map[string]bool{}
			for _, j := range slices.Concat(active, recent, waiting) {
				if j.Movie != nil {
					keep[j.Movie.TMDbID] = true
				}
				if j.Failure != nil && j.Failure.Diagnostics != "" {
					bundles[j.Failure.Diagnostics] = true
				}
				a.fetchPoster(j.Movie)
			}
			if a.Posters != nil {
				err = a.Posters.Prune(keep)
			}
			err = errors.Join(err, a.pruneDiagnostics(bundles))
		}
	}
	if err != nil {
		a.log.Warn("not tidying the posters and diagnostics at start", "err", err)
	}
	return nil
}

// pruneDiagnostics removes diagnostics bundles no listed job refers to:
// each holds MakeMKV's debug log, and stalls would otherwise fill /config.
// Only folders named like a bundle are touched.
func (a *App) pruneDiagnostics(keep map[string]bool) error {
	if a.DiagnosticsDir == "" {
		return nil
	}
	entries, err := os.ReadDir(a.DiagnosticsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() && steps.BundleName.MatchString(e.Name()) && !keep[e.Name()] {
			if err := os.RemoveAll(filepath.Join(a.DiagnosticsDir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// RecentShown is how many finished jobs the dashboard lists.
const RecentShown = 20

// fetchPoster gets the movie's poster in the background. A poster is
// decoration: nothing waits for it, and a failure is only logged.
func (a *App) fetchPoster(m *jobs.Movie) {
	// Nothing new starts once shutdown has begun: Wait may already be
	// waiting, and a page can still ask for a poster then.
	// TheDiscDB's film list has no posters (decision D98): nothing to ask.
	if a.Posters == nil || m == nil || m.TMDbID <= 0 || a.searchSrc == SearchDiscDB || a.base.Err() != nil {
		return
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.Posters.Fetch(a.base, m.TMDbID) // logs its own failure
	}()
}

// Limits on the review page's movie search (decision D33).
const (
	maxSearchTerm    = 100 // characters, as for the disc's own name
	maxSearchResults = 8
	searchPosterWait = 3 * time.Second
)

// SearchMovies finds movies by name through Radarr's lookup, for the user
// correcting an identification (decision D33). Their posters are fetched
// meanwhile, and the results wait for them at most searchPosterWait. A
// slower poster isn't cut off: it finishes in the background and shows on
// a later view, so picking that movie doesn't leave it without one.
func (a *App) SearchMovies(ctx context.Context, term string) ([]jobs.Movie, error) {
	term = strings.TrimSpace(term)
	if term == "" {
		return nil, errors.New("type part of the movie's name")
	}
	if utf8.RuneCountInString(term) > maxSearchTerm {
		return nil, fmt.Errorf("the search is over %d characters", maxSearchTerm)
	}
	found, err := a.movies.Search(ctx, term)
	if err != nil {
		return nil, err
	}
	var out []jobs.Movie
	var wg sync.WaitGroup
	for _, m := range found {
		if m.TMDbID <= 0 || len(out) == maxSearchResults {
			continue
		}
		out = append(out, jobs.Movie{TMDbID: m.TMDbID, Title: m.Title, Year: m.Year, Runtime: m.Runtime})
		if a.Posters == nil || a.base.Err() != nil || m.Poster == "" {
			continue
		}
		// On the app's context, tracked by a.wg, so shutdown waits for it and
		// a slow poster isn't cut off when the page stops waiting.
		wg.Add(1)
		a.wg.Add(1)
		go func(id int, raw string) {
			defer a.wg.Done()
			defer wg.Done()
			a.Posters.FetchFrom(a.base, id, raw) // logs its own failure
		}(m.TMDbID, m.Poster)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(searchPosterWait):
	case <-ctx.Done():
	}
	return out, nil
}

// PosterURL is the poster's address according to the movie search, for
// poster.Cache. TheDiscDB's film list has none (decision D98).
func (a *App) PosterURL(ctx context.Context, tmdbID int) (string, error) {
	m, err := a.movies.ByTMDb(ctx, tmdbID)
	if err != nil {
		return "", err
	}
	if m.Poster != "" {
		return m.Poster, nil
	}
	return "", fmt.Errorf("%s has no poster for %s", a.searchSrc, m.Title)
}

// Poster returns the cached poster for a movie, if there is one. A missing
// poster whose last try is an hour old is fetched again in the background,
// so a brief outage doesn't cost it for good.
func (a *App) Poster(tmdbID int) (path, contentType string, ok bool) {
	if a.Posters == nil {
		return "", "", false
	}
	if path, contentType, ok = a.Posters.File(tmdbID); !ok && a.Posters.Due(tmdbID) {
		a.fetchPoster(&jobs.Movie{TMDbID: tmdbID})
	}
	return path, contentType, ok
}

// DiscIndex is TheDiscDB's index in use, or nil when there is none yet.
func (a *App) DiscIndex() *discdb.Index {
	if a.Catalog == nil {
		return nil
	}
	return a.Catalog.Index()
}

// Diagnostics returns the folder of the diagnostics bundle called name, if
// it exists. The name comes from the job, but is checked against the form
// the rip step gives it before it touches the disk.
func (a *App) Diagnostics(name string) (string, bool) {
	if a.DiagnosticsDir == "" || !steps.BundleName.MatchString(name) {
		return "", false
	}
	dir := filepath.Join(a.DiagnosticsDir, name)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", false
	}
	return dir, true
}

// SetLive records how drive's rip is going. It is makemkv.Runner.OnLive.
// A job ripping several titles starts makemkvcon once per title; the run's
// first start is kept, since its progress counts all titles together. A zero
// report says makemkvcon has ended: from then on there are no speeds.
func (a *App) SetLive(drive string, l makemkv.Live) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l == (makemkv.Live{}) {
		if e, ok := a.live[drive]; ok {
			e.at = time.Time{} // too old to show; the start is kept
			a.live[drive] = e
		}
		return
	}
	if prev, ok := a.live[drive]; ok && !prev.Started.IsZero() && prev.Started.Before(l.Started) {
		l.Started = prev.Started
	}
	a.live[drive] = liveEntry{Live: l, at: time.Now()}
}

// scanEntry is a scan's latest progress, and when it came.
type scanEntry struct {
	makemkv.ScanProgress
	at time.Time
}

// SetScan records how drive's scan is going. It is makemkv.Runner.OnScan
// (decision D85). A zero report starts a scan: the drive's last report, from
// an earlier attempt, is forgotten, and the page shows the time only.
func (a *App) SetScan(drive string, p makemkv.ScanProgress) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p == (makemkv.ScanProgress{}) {
		delete(a.scan, drive)
		return
	}
	a.scan[drive] = scanEntry{ScanProgress: p, at: time.Now()}
}

// ScanProgress returns how drive's scan is going, if MakeMKV reported
// progress recently.
func (a *App) ScanProgress(drive string) (makemkv.ScanProgress, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.scan[drive]
	if !ok || time.Since(e.at) > liveFresh {
		return makemkv.ScanProgress{}, false
	}
	return e.ScanProgress, true
}

// Live returns how drive's rip is going, if it reported recently.
func (a *App) Live(drive string) (makemkv.Live, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.live[drive]
	if !ok || time.Since(e.at) > liveFresh {
		return makemkv.Live{}, false
	}
	return e.Live, true
}

func (a *App) endLive(drive string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.live, drive)
	delete(a.scan, drive)
}

// DriveState is what drive's tray is doing, as the watcher last read it.
func (a *App) DriveState(d string) drive.State {
	if a.Trays == nil {
		return drive.Unknown
	}
	return a.Trays.State(d)
}

// DriveLost is how many times drive d stopped answering since the start.
func (a *App) DriveLost(d string) uint64 {
	if a.Trays == nil {
		return 0
	}
	return a.Trays.Lost(d)
}

// Wait waits for running jobs to stop after base is cancelled, at most
// timeout. It reports whether they all did.
func (a *App) Wait(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { a.wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// WaitingJobs lists the parts of multi-disc sets waiting for the rest of
// their set, or joining it (decision D76).
func (a *App) WaitingJobs(ctx context.Context) ([]*jobs.Job, error) {
	return a.store.WaitingJobs(ctx)
}

// SetJobs lists the discs of a multi-disc set (decision D76).
func (a *App) SetJobs(ctx context.Context, set int64) ([]*jobs.Job, error) {
	return a.store.SetJobs(ctx, set)
}

// LookupMovie finds a movie by TMDb id, for the user correcting an
// identification.
func (a *App) LookupMovie(ctx context.Context, tmdbID int) (*jobs.Movie, error) {
	m, err := a.movies.ByTMDb(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	return &jobs.Movie{TMDbID: m.TMDbID, Title: m.Title, Year: m.Year, Runtime: m.Runtime}, nil
}

// Reads, passed through to the store for the web UI.

func (a *App) Job(ctx context.Context, id int64) (*jobs.Job, error) { return a.store.Job(ctx, id) }
func (a *App) Events(ctx context.Context, id int64) ([]jobs.Event, error) {
	return a.store.Events(ctx, id)
}
func (a *App) ActiveJobs(ctx context.Context) ([]*jobs.Job, error) { return a.store.ActiveJobs(ctx) }
func (a *App) RecentJobs(ctx context.Context, n int) ([]*jobs.Job, error) {
	return a.store.RecentJobs(ctx, n)
}
func (a *App) DriveList() []string { return a.Drives }

// Check is one line of the health report.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Health checks what Discern needs to work: its database, makemkvcon and
// Radarr. It is what /readyz reports.
func (a *App) Health(ctx context.Context) []Check {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out []Check
	if err := a.store.Ping(ctx); err != nil {
		out = append(out, Check{"database", false, err.Error()})
	} else {
		out = append(out, Check{"database", true, "open"})
	}
	if p, err := exec.LookPath(a.MakeMKVCon); err != nil {
		out = append(out, Check{"makemkvcon", false, err.Error()})
	} else {
		out = append(out, Check{"makemkvcon", true, p})
	}
	// Each import target set up is checked (decision D96).
	if a.radarr != nil {
		if s, err := a.radarr.SystemStatus(ctx); err != nil {
			out = append(out, Check{"radarr", false, err.Error()})
		} else {
			out = append(out, Check{"radarr", true, "version " + s.Version})
		}
	}
	// The library only while it is where rips go: a folder set up only for
	// the filesystem check, or for later, doesn't make Discern unready.
	// (Radarr is checked whenever it is set up: it is the movie search
	// for either target, decision D98.)
	if st, err := a.store.Settings(ctx); err == nil && a.LibraryDir != "" && a.targetOf(st) == jobs.TargetLibrary {
		if err := a.libraryReady(); err != nil {
			out = append(out, Check{"library", false, err.Error()})
		} else {
			out = append(out, Check{"library", true, a.LibraryDir})
		}
	}
	return out
}

func (a *App) knows(drive string) bool {
	for _, d := range a.Drives {
		if d == drive {
			return true
		}
	}
	return false
}

// ConnectSelect gives the select step what it needs from the app: the
// selector matches each disc against TheDiscDB's index in use (a.Catalog;
// with none yet, it decides from the scan), and auto-import reads its mode
// at every selection, so a change on the Settings page applies from the
// next disc (decisions D60-D63).
func (a *App) ConnectSelect(s *steps.Steps) {
	s.Index = a.DiscIndex
	s.AutoImport = a.AutoImportMode
	s.Target = a.Target
}

// AutoImportMode is the Settings page's auto-import mode, for the select
// step (Steps.AutoImport).
func (a *App) AutoImportMode(ctx context.Context) (settings.AutoImport, error) {
	st, err := a.store.Settings(ctx)
	return st.AutoImport, err
}

// TrialTally is how auto-import's trial has gone, for the dashboard.
func (a *App) TrialTally(ctx context.Context) (jobs.TrialTally, error) {
	return a.store.TrialTally(ctx)
}

// Settings returns the Settings page's values.
func (a *App) Settings(ctx context.Context) (settings.Settings, error) { return a.store.Settings(ctx) }

// SaveSettings checks and saves the Settings page. The language choice
// reaches MakeMKV at the next rip.
//
// A newly chosen import target must be ready (decision D96); the one the
// saved settings already choose is kept even when it isn't, so the rest of
// the page can still be saved while, say, the library's mount is fixed.
// With no target saved, the page shows the one set up as chosen; posting
// that back keeps it unsaved, so setting up Radarr later still makes it
// the default.
func (a *App) SaveSettings(ctx context.Context, st settings.Settings) error {
	if st.Languages != nil {
		if err := st.Languages.Validate(); err != nil {
			return err
		}
	}
	if err := st.Naming.Validate(); err != nil {
		return err
	}
	if st.Target != "" {
		saved, err := a.store.Settings(ctx)
		if err == nil && saved.Target == "" && st.Target == a.targetOf(saved) {
			st.Target = ""
		} else if err != nil || saved.Target != st.Target {
			if err := a.TargetReady(st.Target); err != nil {
				return fmt.Errorf("%s can't be chosen: %w", st.Target.Name(), err)
			}
		}
	}
	return a.store.SaveSettings(ctx, st)
}
