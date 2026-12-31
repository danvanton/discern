// The engine is tested against the real SQLite store (in a temporary file),
// with fake steps. This is an external test package (jobs_test), so it can
// import internal/store, which itself imports jobs.
package jobs_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/store"
)

var ctx = context.Background()

// fakeSteps records which steps ran and can make one fail or block.
type fakeSteps struct {
	onIdentify func()
	selectNote string // the job's note as Select saw it
	mu         sync.Mutex
	calls      []string

	auto        bool                // Select returns Auto
	trial       bool                // Select returns Trial
	noMovie     bool                // Identify finds no movie
	selMovie    *jobs.Movie         // the movie Select's TheDiscDB match names
	editions    map[int]string      // the cuts Select names
	importNote  string              // what Import tells the user
	discChanged bool                // CheckDisc reports a different disc
	checks      int                 // how often CheckDisc ran
	failIn      string              // the step that returns an error
	blockRip    chan struct{}       // if set, Rip waits for ctx or this
	ripStarted  chan struct{}       // closed when Rip starts
	ripSawDir   func(dir string)    // called with the staging folder
	importDone  func(dir string)    // called by Import
	onRip       func(func(float64)) // progress reports to send
	onCheck     func(*jobs.Job)     // called by CheckDisc
	ripStalls   bool                // Rip returns the watchdog's "stalled"
	ripErr      error               // if set, what Rip returns
	backupErr   error               // if set, what Backup returns
	fallbackErr error               // what Fallback returns
	remuxNote   string              // what Remux returns as its note
	backupSaw   string              // the folder Backup was given
	joinErr     error               // if set, what Join returns
	joinSaw     []string            // the part folders Join was given

	extraErr    map[int]error                                       // what Extra returns for a title
	onExtra     func(ctx context.Context, x jobs.Extra, dir string) // called by Extra
	extraBackup []string                                            // the backup folder each Extra was given
}

func (f *fakeSteps) record(step string) error {
	f.mu.Lock()
	f.calls = append(f.calls, step)
	f.mu.Unlock()
	if f.failIn == step {
		return errors.New(step + " broke")
	}
	return nil
}

// TestAFailedLookupKeepsTheScan: Radarr being unreachable doesn't cost the
// scan (decision D115). The job goes on without a movie, Select learns why,
// and TheDiscDB's movie still fills in.
func TestAFailedLookupKeepsTheScan(t *testing.T) {
	steps := &fakeSteps{failIn: "identify", selMovie: &jobs.Movie{TMDbID: 2, Title: "Named by TheDiscDB"}}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.NeedsYou || got.Disc == nil || got.Movie == nil || got.Movie.TMDbID != 2 {
		t.Errorf("ended %s with movie %+v; want needs_you with TheDiscDB's", got.State, got.Movie)
	}
	if steps.selectNote != "the movie lookup failed: identify broke" {
		t.Errorf("Select was told %q", steps.selectNote)
	}
}

// A shutdown during the lookup isn't a failed lookup: the job stays in
// Identifying, and the restart looks the movie up again.
func TestAnInterruptedLookupRunsAgain(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	steps := &fakeSteps{failIn: "identify", onIdentify: cancel}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(cctx, j.ID)
	if st := e.state(t, j.ID); st != jobs.Identifying {
		t.Errorf("the job is %s, want identifying", st)
	}
}

func (f *fakeSteps) ran() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

var sampleDisc = &makemkv.Disc{Volume: "SAMPLE", Titles: []makemkv.Title{{Index: 0}, {Index: 1}}}

func (f *fakeSteps) CheckDisc(_ context.Context, j *jobs.Job) error {
	if f.onCheck != nil {
		f.onCheck(j)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checks++
	if f.discChanged {
		return jobs.ErrDiscChanged
	}
	return nil
}
func (f *fakeSteps) Scan(context.Context, *jobs.Job) (*makemkv.Disc, error) {
	return sampleDisc, f.record("scan")
}
func (f *fakeSteps) Identify(context.Context, *jobs.Job) (*jobs.Movie, error) {
	if f.onIdentify != nil {
		f.onIdentify()
	}
	if f.noMovie {
		return nil, f.record("identify")
	}
	return &jobs.Movie{TMDbID: 1, Title: "Sample", Year: 2020}, f.record("identify")
}
func (f *fakeSteps) Select(_ context.Context, j *jobs.Job) (jobs.Selection, error) {
	f.mu.Lock()
	f.selectNote = j.Note
	f.mu.Unlock()
	return jobs.Selection{Titles: []int{0}, Auto: f.auto, Trial: f.trial, Reason: "longest title", Confidence: jobs.Medium,
		Reasons: []string{"longest title"}, Movie: f.selMovie, Editions: f.editions}, f.record("select")
}
func (f *fakeSteps) Rip(ctx context.Context, j *jobs.Job, dir string, progress func(float64)) error {
	if f.ripSawDir != nil {
		f.ripSawDir(dir)
	}
	if f.onRip != nil {
		f.onRip(progress)
	}
	if f.ripStarted != nil {
		close(f.ripStarted)
	}
	if f.blockRip != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.blockRip:
		}
	}
	if f.failIn == "rip" {
		return f.record("rip")
	}
	if f.ripErr != nil {
		f.record("rip")
		return f.ripErr
	}
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "Sample_t00.mkv"), []byte("rip"), 0o644)
	if f.ripStalls {
		f.record("rip")
		return &makemkv.WatchdogError{Verdict: makemkv.Stalled, Evidence: &makemkv.Evidence{Reason: "output stood still"}}
	}
	return f.record("rip")
}
func (f *fakeSteps) Fallback(context.Context, *jobs.Job, string) error {
	f.record("fallback")
	return f.fallbackErr
}
func (f *fakeSteps) Backup(_ context.Context, _ *jobs.Job, dir string, progress func(float64)) error {
	f.mu.Lock()
	f.backupSaw = dir
	f.mu.Unlock()
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "disc.m2ts"), []byte("backup"), 0o644)
	if err := f.record("backup"); err != nil {
		return err
	}
	return f.backupErr
}
func (f *fakeSteps) Remux(_ context.Context, _ *jobs.Job, backupDir, dir string, progress func(float64)) (string, error) {
	if _, err := os.Stat(filepath.Join(backupDir, "disc.m2ts")); err != nil {
		return "", errors.New("no backup to remux")
	}
	os.WriteFile(filepath.Join(dir, "Sample_t00.mkv"), []byte("remux"), 0o644)
	return f.remuxNote, f.record("remux")
}
func (f *fakeSteps) Verify(context.Context, *jobs.Job, string) error { return f.record("verify") }
func (f *fakeSteps) Import(_ context.Context, _ *jobs.Job, dir string) (string, error) {
	if f.importDone != nil {
		f.importDone(dir)
	}
	return f.importNote, f.record("import")
}

func (f *fakeSteps) Extra(ctx context.Context, _ *jobs.Job, x jobs.Extra, backupDir, dir string, progress func(float64)) error {
	f.mu.Lock()
	f.calls = append(f.calls, "extra "+x.Name)
	f.extraBackup = append(f.extraBackup, backupDir)
	f.mu.Unlock()
	if f.onExtra != nil {
		f.onExtra(ctx, x, dir)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	progress(1)
	return f.extraErr[x.Title]
}

type env struct {
	store  *store.Store
	engine *jobs.Engine
	steps  *fakeSteps
	dbPath string
	stage  string
}

func newEnv(t *testing.T, steps *fakeSteps) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{steps: steps, dbPath: filepath.Join(dir, "discern.db"), stage: filepath.Join(dir, "staging")}
	e.reopen(t)
	return e
}

// reopen starts a fresh store and engine on the same database file: what a
// restart of Discern looks like.
func (e *env) reopen(t *testing.T) {
	t.Helper()
	if e.store != nil {
		e.store.Close()
	}
	s, err := store.Open(ctx, e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e.store = s
	e.engine = jobs.NewEngine(s, e.steps, e.stage, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func (e *env) state(t *testing.T, id int64) jobs.State {
	t.Helper()
	j, err := e.store.Job(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return j.State
}

func (e *env) history(t *testing.T, id int64) []jobs.State {
	t.Helper()
	events, err := e.store.Events(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []jobs.State
	for _, ev := range events {
		out = append(out, ev.To)
	}
	return out
}

func TestAutomaticJobRunsToDone(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: true})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	want := []jobs.State{jobs.Detected, jobs.Scanning, jobs.Identifying, jobs.Selecting,
		jobs.Ripping, jobs.Verifying, jobs.Importing, jobs.Done}
	if got := e.history(t, j.ID); !slices.Equal(got, want) {
		t.Errorf("history = %v\nwant      %v", got, want)
	}
	if got := e.steps.ran(); !slices.Equal(got, []string{"scan", "identify", "select", "rip", "verify", "import"}) {
		t.Errorf("steps = %v", got)
	}
	if _, err := os.Stat(e.engine.StagingDir(j.ID)); !os.IsNotExist(err) {
		t.Errorf("staging folder still there after Done: %v", err)
	}
}

// v0.1: every disc waits for the user's approval.
func TestJobWaitsForApprovalThenFinishes(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: false})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.NeedsYou {
		t.Fatalf("state = %s, want needs_you", st)
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{7}, Strategy: jobs.Direct}); err == nil {
		t.Error("approved a title that isn't on the disc")
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Strategy: jobs.Direct}); err == nil {
		t.Error("approved no titles")
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{1}, Strategy: jobs.Direct}); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.Done || !slices.Equal(got.Titles, []int{1}) {
		t.Errorf("state %s, titles %v; want done with [1]", got.State, got.Titles)
	}
}

// The selector's decision is saved with the job, and TheDiscDB's movie
// fills in one the disc's name didn't find, but never replaces one it did
// (decision D47).
func TestSelectSavesTheDecisionAndFillsTheMovie(t *testing.T) {
	discdb := &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}
	for _, c := range []struct {
		noMovie bool
		want    int
	}{{true, 348}, {false, 1}} {
		e := newEnv(t, &fakeSteps{noMovie: c.noMovie, selMovie: discdb})
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		if err := e.engine.Run(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		got, _ := e.store.Job(ctx, j.ID)
		if got.Movie == nil || got.Movie.TMDbID != c.want {
			t.Errorf("Identify found none: %v; movie %+v, want TMDb %d", c.noMovie, got.Movie, c.want)
		}
		if got.Selection == nil || got.Selection.Confidence != jobs.Medium || got.Note != "longest title" {
			t.Errorf("selection %+v, note %q", got.Selection, got.Note)
		}
	}
}

// Withdraw cancels a job only while it waits for the user (decision D58),
// with the reason in its history.
func TestWithdrawCancelsOnlyAWaitingJob(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if ok, err := e.engine.Withdraw(ctx, j.ID, "the disc was taken out"); ok || err != nil {
		t.Errorf("withdrew a job that isn't waiting yet: %v, %v", ok, err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	ok, err := e.engine.Withdraw(ctx, j.ID, "the disc was taken out")
	if !ok || err != nil || e.state(t, j.ID) != jobs.Cancelled {
		t.Fatalf("withdraw: %v, %v; state %s", ok, err, e.state(t, j.ID))
	}
	events, _ := e.store.Events(ctx, j.ID)
	if last := events[len(events)-1]; last.Note != "the disc was taken out" {
		t.Errorf("history note %q", last.Note)
	}

	done := newEnv(t, &fakeSteps{auto: true})
	d, _ := done.store.CreateJob(ctx, "/dev/sr0")
	if err := done.engine.Run(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := done.engine.Withdraw(ctx, d.ID, "x"); ok || err != nil || done.state(t, d.ID) != jobs.Done {
		t.Errorf("a finished job: %v, %v, %s", ok, err, done.state(t, d.ID))
	}
}

// An approval racing a removal: whichever lands first wins, and an approved
// job is never left in Ripping with nothing running it (Withdraw doesn't
// take the run slot). Run with -race in CI.
func TestWithdrawRacingAnApproval(t *testing.T) {
	for i := 0; i < 30; i++ {
		e := newEnv(t, &fakeSteps{})
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		if err := e.engine.Run(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		withdrawn := make(chan bool)
		go func() {
			ok, _ := e.engine.Withdraw(ctx, j.ID, "the disc was taken out")
			withdrawn <- ok
		}()
		approveErr := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct})
		if approveErr == nil {
			if err := e.engine.Run(ctx, j.ID); err != nil {
				t.Fatalf("round %d: the approved job couldn't run: %v", i, err)
			}
		}
		ok := <-withdrawn
		switch st := e.state(t, j.ID); {
		case ok && approveErr == nil:
			t.Fatalf("round %d: both the removal and the approval won", i)
		case ok && st != jobs.Cancelled, !ok && st != jobs.Done:
			t.Fatalf("round %d: withdrawn %v, approve %v, state %s", i, ok, approveErr, st)
		}
	}
}

// staleStore hands out a copy of a job read earlier, as if another writer
// moved the job between Withdraw's read and its move.
type staleStore struct {
	jobs.Store
	stale *jobs.Job
}

func (s staleStore) Job(context.Context, int64) (*jobs.Job, error) {
	j := *s.stale
	return &j, nil
}

// Withdraw loses the compare-and-swap to an approval that moved the job
// first: it reports false and leaves the job as the approval left it.
func TestWithdrawLosesToAnEarlierApproval(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	waiting, _ := e.store.Job(ctx, j.ID)
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct}); err != nil {
		t.Fatal(err)
	}
	stale := jobs.NewEngine(staleStore{Store: e.store, stale: waiting}, e.steps, e.stage, nil)
	if ok, err := stale.Withdraw(ctx, j.ID, "the disc was taken out"); ok || err != nil {
		t.Errorf("withdraw after the approval: %v, %v", ok, err)
	}
	if st := e.state(t, j.ID); st != jobs.Ripping {
		t.Errorf("state %s, want ripping", st)
	}
}

func TestFailedStepIsRecordedAndRetryResumesThere(t *testing.T) {
	steps := &fakeSteps{auto: true, failIn: "verify"}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatalf("a failed step is an outcome, not an error: %v", err)
	}
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.Failed || got.FailedIn != jobs.Verifying || got.Note != "verify failed: verify broke" {
		t.Fatalf("got state %s, failed in %s, note %q", got.State, got.FailedIn, got.Note)
	}

	steps.failIn = ""
	if err := e.engine.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.Done {
		t.Fatalf("after retry: %s", st)
	}
	// The retry resumed at verify: no second scan or rip.
	if got := steps.ran(); !slices.Equal(got, []string{"scan", "identify", "select", "rip", "verify", "verify", "import"}) {
		t.Errorf("steps = %v", got)
	}
}

func TestFailedScanRetriesFromTheStart(t *testing.T) {
	steps := &fakeSteps{auto: true, failIn: "scan"}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	steps.failIn = ""
	e.engine.Retry(ctx, j.ID)
	if st := e.state(t, j.ID); st != jobs.Detected {
		t.Errorf("retry of a failed scan went to %s, want detected", st)
	}
}

// A shutdown in the middle of a rip leaves the job in Ripping (it was
// interrupted, not failed). After a restart, the rip runs again from an
// empty folder and the job finishes.
func TestShutdownMidRipResumesAfterRestart(t *testing.T) {
	steps := &fakeSteps{auto: true, blockRip: make(chan struct{}), ripStarted: make(chan struct{})}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")

	runCtx, shutdown := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() { errc <- e.engine.Run(runCtx, j.ID) }()
	<-steps.ripStarted
	// Leave a partial file, as a real interrupted rip would.
	dir := e.engine.StagingDir(j.ID)
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "partial.mkv"), []byte("half"), 0o644)
	shutdown()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run after shutdown: err = %v, want context.Canceled", err)
	}
	if st := e.state(t, j.ID); st != jobs.Ripping {
		t.Fatalf("state after shutdown = %s, want ripping", st)
	}

	// Restart.
	*steps = fakeSteps{auto: true, ripSawDir: func(dir string) {
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("rip after restart found %d leftover files", len(entries))
		}
	}}
	e.reopen(t)
	ids, err := e.engine.ResumableJobs(ctx)
	if err != nil || !slices.Equal(ids, []int64{j.ID}) {
		t.Fatalf("resumable = %v, %v", ids, err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.Done {
		t.Errorf("state after resume = %s", st)
	}
}

// Crash recovery, state by state: put a job in each state as a crash would
// leave it, restart, and check it runs from that state to Done, running
// exactly the remaining steps.
func TestRestartResumesFromEveryState(t *testing.T) {
	path := []jobs.State{jobs.Detected, jobs.Scanning, jobs.Identifying, jobs.Selecting,
		jobs.Ripping, jobs.Verifying, jobs.Importing}
	allSteps := []string{"scan", "identify", "select", "rip", "verify", "import"}
	for i, crashedIn := range path {
		t.Run(string(crashedIn), func(t *testing.T) {
			e := newEnv(t, &fakeSteps{auto: true})
			j, _ := e.store.CreateJob(ctx, "/dev/sr0")
			// What the steps before the crash saved: a crash in Selecting
			// has Identify's movie.
			j.Disc, j.Titles, j.Movie = sampleDisc, []int{0}, &jobs.Movie{TMDbID: 1, Title: "Sample", Year: 2020}
			for _, st := range path[1 : i+1] {
				if err := e.store.Move(ctx, j, st, ""); err != nil {
					t.Fatal(err)
				}
			}
			e.reopen(t)
			if err := e.engine.Run(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			if st := e.state(t, j.ID); st != jobs.Done {
				t.Fatalf("ended in %s", st)
			}
			// Detected and Scanning both start with the scan.
			first := max(i-1, 0)
			if got, want := e.steps.ran(), allSteps[first:]; !slices.Equal(got, want) {
				t.Errorf("steps after restart = %v, want %v", got, want)
			}
		})
	}
}

func TestCancelInterruptsARunningRip(t *testing.T) {
	steps := &fakeSteps{auto: true, blockRip: make(chan struct{}), ripStarted: make(chan struct{})}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	errc := make(chan error, 1)
	go func() { errc <- e.engine.Run(ctx, j.ID) }()
	<-steps.ripStarted

	if err := e.engine.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	<-errc
	if st := e.state(t, j.ID); st != jobs.Cancelled {
		t.Errorf("state = %s, want cancelled", st)
	}
	if _, err := os.Stat(e.engine.StagingDir(j.ID)); !os.IsNotExist(err) {
		t.Errorf("staging folder kept after cancel")
	}
	if err := e.engine.Cancel(ctx, j.ID); err == nil {
		t.Error("cancelled a job twice")
	}
}

// An import that has started finishes, even when the job is cancelled.
func TestImportIsNotInterrupted(t *testing.T) {
	steps := &fakeSteps{auto: true}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	importing := make(chan struct{})
	release := make(chan struct{})
	steps.importDone = func(string) { close(importing); <-release }

	errc := make(chan error, 1)
	go func() { errc <- e.engine.Run(ctx, j.ID) }()
	<-importing
	cancelErr := make(chan error, 1)
	go func() { cancelErr <- e.engine.Cancel(ctx, j.ID) }()
	time.Sleep(50 * time.Millisecond) // let Cancel interrupt, if it could
	close(release)

	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.Done {
		t.Errorf("state = %s, want done: the import must finish", st)
	}
	if err := <-cancelErr; err == nil {
		t.Error("Cancel reported success on a job that finished")
	}
}

func TestAJobRunsOnlyOnceAtATime(t *testing.T) {
	steps := &fakeSteps{auto: true, blockRip: make(chan struct{}), ripStarted: make(chan struct{})}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	errc := make(chan error, 1)
	go func() { errc <- e.engine.Run(ctx, j.ID) }()
	<-steps.ripStarted
	if err := e.engine.Run(ctx, j.ID); !errors.Is(err, jobs.ErrRunning) {
		t.Errorf("second Run: err = %v, want ErrRunning", err)
	}
	close(steps.blockRip)
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestProgressIsSavedButThrottled(t *testing.T) {
	steps := &fakeSteps{auto: true}
	steps.onRip = func(progress func(float64)) {
		for i := range 1000 {
			progress(float64(i) / 1000)
		}
		progress(1)
	}
	e := newEnv(t, steps)
	e.engine.ProgressEvery = time.Hour // only the first and the final value get through
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, j.ID); got.Progress != 1 {
		t.Errorf("progress = %v, want 1", got.Progress)
	}
}

func TestTransitionTable(t *testing.T) {
	allowed := [][2]jobs.State{
		{jobs.Detected, jobs.Scanning}, {jobs.Selecting, jobs.NeedsYou}, {jobs.NeedsYou, jobs.Ripping},
		{jobs.Importing, jobs.Done}, {jobs.Failed, jobs.Ripping}, {jobs.Ripping, jobs.Cancelled},
	}
	forbidden := [][2]jobs.State{
		{jobs.Detected, jobs.Ripping},    // can't skip the scan
		{jobs.Importing, jobs.Cancelled}, // an import finishes
		{jobs.Done, jobs.Ripping},        // done is final
		{jobs.Cancelled, jobs.Detected},  // so is cancelled
		{jobs.NeedsYou, jobs.Done},
	}
	for _, p := range allowed {
		if !jobs.CanMove(p[0], p[1]) {
			t.Errorf("%s → %s should be allowed", p[0], p[1])
		}
	}
	for _, p := range forbidden {
		if jobs.CanMove(p[0], p[1]) {
			t.Errorf("%s → %s should be forbidden", p[0], p[1])
		}
	}
}

// The disc is checked before every rip. A swapped disc fails the job, and a
// retry starts over with a fresh scan rather than ripping the new disc with
// the old disc's titles.
func TestSwappedDiscIsNotRipped(t *testing.T) {
	steps := &fakeSteps{auto: true, discChanged: true}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.Failed || got.FailedIn != jobs.Detected {
		t.Fatalf("state %s, failed in %s; want failed, resuming in detected", got.State, got.FailedIn)
	}
	if slices.Contains(steps.ran(), "rip") {
		t.Error("ripped a disc that was swapped")
	}
	if err := e.engine.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.Detected {
		t.Errorf("retry went to %s, want detected", st)
	}
}

// After a restart, a job found in Ripping checks the disc before ripping.
func TestRestartInRippingChecksTheDisc(t *testing.T) {
	steps := &fakeSteps{auto: true}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	j.Disc, j.Titles = sampleDisc, []int{0}
	for _, st := range []jobs.State{jobs.Scanning, jobs.Identifying, jobs.Selecting, jobs.Ripping} {
		e.store.Move(ctx, j, st, "")
	}
	e.reopen(t)
	e.engine.Run(ctx, j.ID)
	if steps.checks != 1 {
		t.Errorf("CheckDisc ran %d times, want 1", steps.checks)
	}
}

// blockingStore holds up the move to Cancelled until released, so a test can
// try to start a Run while Cancel is half-way.
type blockingStore struct {
	jobs.Store
	cancelling chan struct{}
	release    chan struct{}
}

func (b *blockingStore) Move(ctx context.Context, j *jobs.Job, to jobs.State, note string) error {
	if to == jobs.Cancelled {
		close(b.cancelling)
		<-b.release
	}
	return b.Store.Move(ctx, j, to, note)
}

func TestRunCantStartWhileCancelIsUnderway(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: false})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	bs := &blockingStore{Store: e.store, cancelling: make(chan struct{}), release: make(chan struct{})}
	eng := jobs.NewEngine(bs, e.steps, e.stage, nil)

	cancelErr := make(chan error, 1)
	go func() { cancelErr <- eng.Cancel(ctx, j.ID) }()
	<-bs.cancelling
	if err := eng.Run(ctx, j.ID); !errors.Is(err, jobs.ErrRunning) {
		t.Errorf("Run during Cancel: err = %v, want ErrRunning", err)
	}
	close(bs.release)
	if err := <-cancelErr; err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.Cancelled {
		t.Errorf("state = %s", st)
	}
}

// Progress is only written by SetProgress, so failing the job (a Move made
// from the engine's older copy) keeps how far the rip got.
func TestProgressSurvivesAFailedRip(t *testing.T) {
	steps := &fakeSteps{auto: true, failIn: "rip"}
	steps.onRip = func(progress func(float64)) { progress(0.73) }
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.Failed || got.Progress != 0.73 {
		t.Errorf("state %s, progress %v; want failed at 0.73", got.State, got.Progress)
	}
}

// A retried rip starts at 0 before its disc check, which can take minutes:
// the pages must not show the failed attempt's 73% meanwhile.
func TestARetriedRipStartsAtZeroBeforeTheDiscCheck(t *testing.T) {
	steps := &fakeSteps{auto: true, failIn: "rip"}
	steps.onRip = func(progress func(float64)) { progress(0.73) }
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)

	steps.failIn = ""
	var during float64 = -1
	steps.onCheck = func(*jobs.Job) {
		got, _ := e.store.Job(ctx, j.ID)
		during = got.Progress
	}
	if err := e.engine.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	e.engine.Run(ctx, j.ID)
	if during != 0 {
		t.Errorf("progress during the disc check = %v; want 0", during)
	}
}

// A failed step is saved with its description for the failure page, and
// Retry clears it (decision D36).
func TestAFailureIsDescribedAndRetryClearsIt(t *testing.T) {
	steps := &fakeSteps{auto: true, failIn: "rip"}
	e := newEnv(t, steps)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.Failed || got.Failure == nil || got.Failure.Kind != "rip" {
		t.Fatalf("state %s, failure %+v; want failed, kind rip", got.State, got.Failure)
	}
	if err := e.engine.Retry(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, j.ID); got.Failure != nil || got.Note != "" {
		t.Errorf("after Retry: failure %+v, note %q; want both cleared", got.Failure, got.Note)
	}
}

// Retry and Cancel keep only a failure's diagnostics bundle, so a stall's
// evidence stays downloadable, and drop the kind and messages.
func TestRetryAndCancelKeepTheBundle(t *testing.T) {
	for _, act := range []string{"retry", "cancel"} {
		steps := &fakeSteps{auto: true, failIn: "rip"}
		e := newEnv(t, steps)
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		e.engine.Run(ctx, j.ID)
		failed, _ := e.store.Job(ctx, j.ID)
		failed.Failure = &jobs.Failure{Kind: jobs.KindRipStalled, Diagnostics: "job-1-20261116-010203",
			Messages: []makemkv.Message{{Code: 2003}}}
		e.store.Move(ctx, failed, jobs.Failed, "") // as a stall would have saved it
		var err error
		if act == "retry" {
			err = e.engine.Retry(ctx, j.ID)
		} else {
			err = e.engine.Cancel(ctx, j.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		got, _ := e.store.Job(ctx, j.ID)
		if got.Failure == nil || got.Failure.Diagnostics != "job-1-20261116-010203" || got.Failure.Kind != "" || got.Failure.Messages != nil {
			t.Errorf("after %s: failure %+v; want only the bundle's name", act, got.Failure)
		}
	}
}

func TestNilLoggerIsAllowed(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: true})
	eng := jobs.NewEngine(e.store, e.steps, e.stage, nil)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := eng.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
}

// After a restart, a job left in Importing can't be cancelled: it must be
// resumed and finish.
func TestCancelRefusesAnImportAfterRestart(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: true})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	j.Disc, j.Titles = sampleDisc, []int{0}
	for _, st := range []jobs.State{jobs.Scanning, jobs.Identifying, jobs.Selecting, jobs.Ripping, jobs.Verifying, jobs.Importing} {
		e.store.Move(ctx, j, st, "")
	}
	e.reopen(t)
	var te *jobs.TransitionError
	if err := e.engine.Cancel(ctx, j.ID); !errors.As(err, &te) {
		t.Fatalf("err = %v, want a *TransitionError", err)
	}
	if st := e.state(t, j.ID); st != jobs.Importing {
		t.Errorf("state = %s, want importing", st)
	}
}

func TestRetryOnABusyDriveFails(t *testing.T) {
	steps := &fakeSteps{auto: true, failIn: "verify"}
	e := newEnv(t, steps)
	first, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, first.ID) // fails, freeing the drive
	if _, err := e.store.CreateJob(ctx, "/dev/sr0"); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Retry(ctx, first.ID); !errors.Is(err, jobs.ErrDriveBusy) {
		t.Errorf("err = %v, want ErrDriveBusy", err)
	}
}

// An auto selection rips without asking, and the job's note says so.
func TestAutoRipsWithoutAsking(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: true})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.Done || got.Note != "ripped without asking (auto-import): longest title" {
		t.Errorf("state %s, note %q", got.State, got.Note)
	}
}

// An auto selection without a movie waits for the user: the import would
// have nothing to import as.
func TestAutoWithoutAMovieWaits(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: true, noMovie: true})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, j.ID); got.State != jobs.NeedsYou || got.Note != "not ripped on its own: there is no movie to import it as" {
		t.Errorf("state %s, note %q; want needs_you with the reason", got.State, got.Note)
	}
}

// On trial, approving records whether the user chose what Discern would
// have (the same titles, in any order, and the same movie); the tally
// counts it (decision D62).
func TestApprovingATrialRecordsAgreement(t *testing.T) {
	movie := &jobs.Movie{TMDbID: 1, Title: "Sample", Year: 2020}
	for _, c := range []struct {
		name   string
		titles []int
		movie  *jobs.Movie
		agreed bool
	}{
		{"same", []int{0}, nil, true},
		{"another title", []int{1}, nil, false},
		{"other movie", []int{0}, &jobs.Movie{TMDbID: 2, Title: "Other"}, false},
	} {
		e := newEnv(t, &fakeSteps{trial: true, selMovie: movie})
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		if err := e.engine.Run(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: c.titles, Movie: c.movie, Strategy: jobs.Direct}); err != nil {
			t.Fatal(err)
		}
		got, _ := e.store.Job(ctx, j.ID)
		if got.Selection.Agreed == nil || *got.Selection.Agreed != c.agreed {
			t.Errorf("%s: agreed %v, want %v", c.name, got.Selection.Agreed, c.agreed)
		}
		tally, err := e.store.TrialTally(ctx)
		want := jobs.TrialTally{Agreed: 1}
		if !c.agreed {
			want = jobs.TrialTally{Differed: []int64{j.ID}}
		}
		if err != nil || !reflect.DeepEqual(tally, want) {
			t.Errorf("%s: tally %+v, %v; want %+v", c.name, tally, err, want)
		}
	}
	// Not on trial: nothing is recorded.
	e := newEnv(t, &fakeSteps{selMovie: movie})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct})
	if got, _ := e.store.Job(ctx, j.ID); got.Selection.Agreed != nil {
		t.Error("agreement recorded outside a trial")
	}
	if tally, _ := e.store.TrialTally(ctx); tally.Total() != 0 {
		t.Errorf("tally %+v outside a trial", tally)
	}
}

func TestApproveCanCorrectTheMovie(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: false})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: &jobs.Movie{TMDbID: 0}, Strategy: jobs.Direct}); err == nil {
		t.Error("approved a movie without a TMDb id")
	}
	fixed := &jobs.Movie{TMDbID: 559, Title: "Spider-Man 3", Year: 2007}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: fixed, Strategy: jobs.Direct}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, j.ID); got.Movie == nil || got.Movie.TMDbID != 559 {
		t.Errorf("movie = %+v, want the corrected one", got.Movie)
	}
}

func (f *fakeSteps) Join(_ context.Context, _ *jobs.Job, partDirs []string, out string, _ func(float64)) error {
	f.mu.Lock()
	f.joinSaw = partDirs
	f.mu.Unlock()
	if err := f.record("join"); err != nil {
		return err
	}
	if f.joinErr != nil {
		return f.joinErr
	}
	os.MkdirAll(out, 0o755)
	return os.WriteFile(filepath.Join(out, "Joined_t00.mkv"), []byte("joined"), 0o644)
}

// A job takes the import target when it is approved, and keeps it; a
// target that isn't ready, or that already has the film, refuses the
// approval before anything is ripped (decisions D104, D105).
func TestApproveTakesTheTarget(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: false})
	movie := &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}
	var (
		target    = jobs.TargetLibrary
		targetErr error
		has       string
		hasErr    error
	)
	e.engine.Target = func(context.Context) (jobs.Target, error) { return target, targetErr }
	e.engine.Has = func(_ context.Context, got jobs.Target, m jobs.Movie) (string, error) {
		if got != target || m.TMDbID != 348 {
			t.Errorf("Has asked %s about %+v", got, m)
		}
		return has, hasErr
	}
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)

	targetErr = errors.New("staging and the library are on different filesystems")
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: movie, Strategy: jobs.Direct}); err == nil || !strings.Contains(err.Error(), "different filesystems") {
		t.Errorf("a target that isn't ready: %v", err)
	}
	targetErr, has = nil, "the library already has Alien (1979)"
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: movie, Strategy: jobs.Direct}); !errors.Is(err, jobs.ErrTargetHasMovie) || err.Error() != "the library already has Alien (1979)" {
		t.Errorf("a film the target has: %v", err)
	}
	has, hasErr = "", errors.New("permission denied")
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: movie, Strategy: jobs.Direct}); err == nil {
		t.Error("approved though the target couldn't be asked")
	}
	if got, _ := e.store.Job(ctx, j.ID); got.State != jobs.NeedsYou || got.Target != "" {
		t.Fatalf("refused approvals changed the job: %s, target %q", got.State, got.Target)
	}
	hasErr = nil
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: movie, Strategy: jobs.Direct}); err != nil {
		t.Fatal(err)
	}
	// A switch afterwards doesn't move the job.
	target = jobs.TargetRadarr
	e.engine.Run(ctx, j.ID)
	if got, _ := e.store.Job(ctx, j.ID); got.Target != jobs.TargetLibrary || got.State != jobs.Done {
		t.Errorf("job ended %s with target %q, want done with library", got.State, got.Target)
	}
}

// A movie typed in without a TMDb id goes into the library (decision
// D106), but not into Radarr or a disc set, which need the id.
func TestApproveATypedMovie(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: false})
	target := jobs.TargetRadarr
	e.engine.Target = func(context.Context) (jobs.Target, error) { return target, nil }
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	typed := &jobs.Movie{Title: "Obscure Film", Year: 1971}
	target = jobs.TargetLibrary // so only the movie can be refused
	for _, bad := range []*jobs.Movie{
		{}, {Title: "   "}, {TMDbID: -1, Title: "x"},
		{Title: strings.Repeat("a", jobs.MaxMovieTitle+1)},
		{Title: "x", Year: 1869}, {Title: "x", Year: 2201}, {Title: "\xff"},
	} {
		if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: bad, Strategy: jobs.Direct}); err == nil {
			t.Errorf("approved movie %+v", bad)
		}
	}
	target = jobs.TargetRadarr
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: typed, Strategy: jobs.Direct}); err == nil || !strings.Contains(err.Error(), "Radarr needs") {
		t.Errorf("Radarr without an id: %v", err)
	}
	target = jobs.TargetLibrary
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: typed, Strategy: jobs.Direct, Part: &jobs.Part{Number: 1, Of: 2}}); err == nil || !strings.Contains(err.Error(), "split across discs") {
		t.Errorf("a set without an id: %v", err)
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Movie: typed, Strategy: jobs.Direct}); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, j.ID); got.Movie == nil || got.Movie.Title != "Obscure Film" || got.Movie.TMDbID != 0 {
		t.Errorf("job movie %+v", got.Movie)
	}
}

// Auto-import takes the target too; one that isn't ready leaves the job
// waiting instead of ripping.
func TestAutoImportTakesTheTarget(t *testing.T) {
	for _, ready := range []bool{true, false} {
		e := newEnv(t, &fakeSteps{auto: true, selMovie: &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}})
		e.engine.Target = func(context.Context) (jobs.Target, error) {
			if !ready {
				return "", errors.New("no library folder")
			}
			return jobs.TargetLibrary, nil
		}
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		e.engine.Run(ctx, j.ID)
		got, _ := e.store.Job(ctx, j.ID)
		switch {
		case ready && (got.State != jobs.Done || got.Target != jobs.TargetLibrary):
			t.Errorf("ready: %s, target %q", got.State, got.Target)
		case !ready && (got.State != jobs.NeedsYou || !strings.Contains(got.Note, "no library folder")):
			t.Errorf("not ready: %s, note %q", got.State, got.Note)
		}
	}
}

// The limits on a typed movie, at their edges (decision D106).
func TestMovieValidate(t *testing.T) {
	long := strings.Repeat("é", jobs.MaxMovieTitle)
	for _, c := range []struct {
		m  jobs.Movie
		ok bool
	}{
		{jobs.Movie{TMDbID: 603}, true},
		{jobs.Movie{Title: "A"}, true},
		{jobs.Movie{Title: long, Year: jobs.MinMovieYear}, true},
		{jobs.Movie{Title: " " + long + " ", Year: jobs.MaxMovieYear}, true},
		{jobs.Movie{}, false},
		{jobs.Movie{Title: " \t "}, false},
		{jobs.Movie{TMDbID: -3, Title: "A"}, false},
		{jobs.Movie{Title: long + "é"}, false},
		{jobs.Movie{Title: "A", Year: jobs.MinMovieYear - 1}, false},
		{jobs.Movie{Title: "A", Year: jobs.MaxMovieYear + 1}, false},
		{jobs.Movie{Title: "A\xffB"}, false},
	} {
		if err := c.m.Validate(); (err == nil) != c.ok {
			t.Errorf("%+v: err = %v", c.m, err)
		}
	}
}

// The approved title's edition is saved with the job (decision D110), and
// what can't be one, or a second title (D113), is refused with the job still
// waiting.
func TestApprovingAnEdition(t *testing.T) {
	e := newEnv(t, &fakeSteps{selMovie: &jobs.Movie{TMDbID: 1, Title: "Sample"}})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	for name, a := range map[string]jobs.Approval{
		"two titles":     {Titles: []int{0, 1}},
		"a brace":        {Titles: []int{0}, Edition: "Cut} {tmdb-1"},
		"a path":         {Titles: []int{0}, Edition: "../Cut"},
		"a backslash":    {Titles: []int{0}, Edition: `a\b`},
		"a line break":   {Titles: []int{0}, Edition: "Final\nCut"},
		"broken UTF-8":   {Titles: []int{0}, Edition: "Cut\xff"},
		"61 characters":  {Titles: []int{0}, Edition: strings.Repeat("é", 61)},
		"a square brace": {Titles: []int{0}, Edition: "[4K]"},
	} {
		if err := e.engine.Approve(ctx, j.ID, a); err == nil {
			t.Fatalf("%s was approved", name)
		}
	}
	if got, _ := e.store.Job(ctx, j.ID); got.State != jobs.NeedsYou || got.Edition != "" {
		t.Fatalf("after the refusals: %s, edition %q", got.State, got.Edition)
	}
	if err := jobs.CheckEdition(strings.Repeat("é", 60)); err != nil {
		t.Errorf("60 characters: %v", err)
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{1}, Edition: "  Director's Cut "}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Job(ctx, j.ID)
	events, _ := e.store.Events(ctx, j.ID)
	if got.Edition != "Director's Cut" || !slices.Equal(got.Titles, []int{1}) {
		t.Errorf("saved title %v, edition %q", got.Titles, got.Edition)
	}
	if note := events[len(events)-1].Note; note != "approved title 1 (Director's Cut) into Radarr" {
		t.Errorf("history says %q", note)
	}
}

// Auto-import takes the edition the selector found, for the title it rips.
func TestAutoImportTakesTheEdition(t *testing.T) {
	e := newEnv(t, &fakeSteps{auto: true, selMovie: &jobs.Movie{TMDbID: 1, Title: "Sample"}, editions: map[int]string{0: "Final Cut", 1: "Theatrical Cut"}})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, j.ID); got.State != jobs.Done || got.Edition != "Final Cut" {
		t.Errorf("%s with edition %q", got.State, got.Edition)
	}
}

// A Retry that scans again forgets the approval's target and edition: the
// disc may be another one, and the review page reads a target as "answered
// before" (decision D110). A Retry of the rip keeps both.
func TestRetryForgetsTheEditionWithTheScan(t *testing.T) {
	for in, kept := range map[jobs.State]bool{jobs.Detected: false, jobs.Ripping: true} {
		e := newEnv(t, &fakeSteps{selMovie: &jobs.Movie{TMDbID: 1, Title: "Sample"}, failIn: "rip"})
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		e.engine.Run(ctx, j.ID)
		if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Edition: "Final Cut"}); err != nil {
			t.Fatal(err)
		}
		e.engine.Run(ctx, j.ID)
		failed, _ := e.store.Job(ctx, j.ID)
		failed.FailedIn = in // Detected: CheckDisc found another disc
		if err := e.store.Move(ctx, failed, jobs.Failed, ""); err != nil {
			t.Fatal(err)
		}
		if err := e.engine.Retry(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		got, _ := e.store.Job(ctx, j.ID)
		if (got.Edition == "Final Cut") != kept || (got.Target != "") != kept {
			t.Errorf("retried from %s: edition %q, target %q", in, got.Edition, got.Target)
		}
	}
}

// What the import has to say stays on the finished job, beside what an
// earlier step said, and is in the history.
func TestTheImportsNoteIsKept(t *testing.T) {
	for _, auto := range []bool{true, false} {
		e := newEnv(t, &fakeSteps{auto: auto, importNote: "the name lacks the edition"})
		j, _ := e.store.CreateJob(ctx, "/dev/sr0")
		e.engine.Run(ctx, j.ID)
		want := "ripped without asking (auto-import): longest title. the name lacks the edition"
		if !auto {
			want = "the name lacks the edition"
			if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}}); err != nil {
				t.Fatal(err)
			}
			e.engine.Run(ctx, j.ID)
		}
		got, _ := e.store.Job(ctx, j.ID)
		events, _ := e.store.Events(ctx, j.ID)
		if got.State != jobs.Done || got.Note != want || events[len(events)-1].Note != "the name lacks the edition" {
			t.Errorf("auto %v: %s, note %q", auto, got.State, got.Note)
		}
	}
}
