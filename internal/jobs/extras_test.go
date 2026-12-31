package jobs_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
)

// extrasDisc is a film (title 0) and three titles that can be its extras.
var extrasDisc = &makemkv.Disc{Volume: "SAMPLE", Titles: []makemkv.Title{
	{Index: 0, SizeBytes: 1000}, {Index: 1, SizeBytes: 100}, {Index: 2, SizeBytes: 200}, {Index: 3, SizeBytes: 100}}}

func threeExtras() []jobs.Extra {
	return []jobs.Extra{
		{Title: 1, Name: "Trailer", Kind: jobs.Trailers},
		{Title: 2, Name: "Making Of", Kind: jobs.BehindTheScenes},
		{Title: 3, Name: "Cut Scene", Kind: jobs.DeletedScenes},
	}
}

// withExtras runs a job of extrasDisc to NeedsYou and approves title 0 with
// the three extras.
func (e *env) withExtras(t *testing.T, s jobs.Strategy) *jobs.Job {
	t.Helper()
	j := e.needsYou(t)
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: s, Extras: threeExtras()}); err != nil {
		t.Fatal(err)
	}
	return j
}

func (e *env) needsYou(t *testing.T) *jobs.Job {
	t.Helper()
	was := sampleDisc
	sampleDisc = extrasDisc
	t.Cleanup(func() { sampleDisc = was })
	j, err := e.store.CreateJob(ctx, "/dev/sr0")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	return j
}

func (e *env) job(t *testing.T, id int64) *jobs.Job {
	t.Helper()
	j, err := e.store.Job(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func results(j *jobs.Job) []jobs.ExtraResult {
	var out []jobs.ExtraResult
	for _, x := range j.Extras {
		out = append(out, x.Result)
	}
	return out
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// The film is imported before any extra is ripped; one that fails, or is in
// the folder already, is skipped; the job still ends Done (decision D125).
func TestExtrasFollowTheFilm(t *testing.T) {
	e := newEnv(t, &fakeSteps{extraErr: map[int]error{1: errors.New("read error"), 2: jobs.ErrExtraThere}})
	j := e.withExtras(t, jobs.Direct)
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got := e.job(t, j.ID)
	if got.State != jobs.Done || got.FailedExtras() != 1 {
		t.Errorf("state %s, %d failed", got.State, got.FailedExtras())
	}
	if want := []jobs.ExtraResult{jobs.ExtraFailed, jobs.ExtraThere, jobs.ExtraKept}; !slices.Equal(results(got), want) {
		t.Errorf("results %v, want %v", results(got), want)
	}
	if got.Extras[0].Why != "read error" || got.Extras[2].Why != "" {
		t.Errorf("why: %q and %q", got.Extras[0].Why, got.Extras[2].Why)
	}
	ran := e.steps.ran()
	if want := []string{"import", "extra Trailer", "extra Making Of", "extra Cut Scene"}; !slices.Equal(ran[len(ran)-4:], want) {
		t.Errorf("steps %v; want the import, then the extras", ran)
	}
	h, _ := e.store.Events(ctx, j.ID)
	if last := h[len(h)-1]; last.From != jobs.RippingExtras || last.Note != "1 of 3 extras kept, 1 there already, 1 failed" {
		t.Errorf("last event %+v", last)
	}
	if exists(e.engine.StagingDir(j.ID)) {
		t.Error("staging is still there")
	}
}

// Progress is of all the extras together, by size.
func TestExtrasProgressIsOfAllOfThem(t *testing.T) {
	steps := &fakeSteps{}
	e := newEnv(t, steps)
	e.engine.ProgressEvery = 0 // save every report
	var at []float64
	var id int64
	steps.onExtra = func(context.Context, jobs.Extra, string) { at = append(at, e.job(t, id).Progress) }
	j := e.withExtras(t, jobs.Direct)
	id = j.ID
	e.engine.Run(ctx, id)
	if want := []float64{0, 0.25, 0.75}; !slices.Equal(at, want) {
		t.Errorf("progress as each extra starts: %v, want %v", at, want)
	}
}

// A retry's progress is of the extras it rips, and one found in the folder
// counts for nothing: the time left is worked out from it.
func TestExtrasProgressLeavesOutTheSettledOnes(t *testing.T) {
	steps := &fakeSteps{extraErr: map[int]error{2: errors.New("read error"), 3: errors.New("read error")}}
	e := newEnv(t, steps)
	e.engine.ProgressEvery = 0
	j := e.withExtras(t, jobs.Direct)
	e.engine.Run(ctx, j.ID)
	if err := e.engine.RetryExtras(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	var at []float64
	steps.extraErr = map[int]error{2: jobs.ErrExtraThere}
	steps.onExtra = func(context.Context, jobs.Extra, string) { at = append(at, e.job(t, j.ID).Progress) }
	e.engine.Run(ctx, j.ID)
	if want := []float64{0, 0}; !slices.Equal(at, want) {
		t.Errorf("progress as each extra starts: %v, want %v", at, want)
	}
}

// Staging, with the backup in it, is gone before the job is Done: after
// that nothing would remove it.
func TestStagingGoesBeforeTheExtrasEnd(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	j := e.withExtras(t, jobs.Backup)
	backup := e.engine.StagingDir(j.ID) + "-backup"
	seen := false
	e.engine = jobs.NewEngine(doneStore{e.store, func() { seen = exists(backup) }}, e.steps, filepath.Dir(backup), slog.New(slog.DiscardHandler))
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, j.ID); st != jobs.Done || seen {
		t.Errorf("state %s; the backup was there as the job ended: %v", st, seen)
	}
}

// doneStore calls onDone just before a job is saved as Done.
type doneStore struct {
	jobs.Store
	onDone func()
}

func (s doneStore) Move(ctx context.Context, j *jobs.Job, to jobs.State, note string) error {
	if to == jobs.Done {
		s.onDone()
	}
	return s.Store.Move(ctx, j, to, note)
}

// bundled is an error whose diagnostics were saved.
type bundled struct{ error }

func (bundled) DiagnosticsBundle() string { return "job-1-20261231-000000" }

// A stalled extra's diagnostics stay with the job when the rest are stopped.
func TestStoppingExtrasKeepsTheDiagnostics(t *testing.T) {
	steps := &fakeSteps{extraErr: map[int]error{1: bundled{errors.New("stalled")}}}
	e := newEnv(t, steps)
	started := make(chan struct{})
	steps.onExtra = func(cctx context.Context, x jobs.Extra, _ string) {
		if x.Title == 2 {
			close(started)
			<-cctx.Done()
		}
	}
	j := e.withExtras(t, jobs.Direct)
	ran := make(chan error, 1)
	go func() { ran <- e.engine.Run(ctx, j.ID) }()
	<-started
	if err := e.engine.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	<-ran
	if got := e.job(t, j.ID); got.State != jobs.Done || got.Failure == nil || got.Failure.Diagnostics != "job-1-20261231-000000" {
		t.Errorf("state %s, failure %+v", got.State, got.Failure)
	}
}

// When no extra of the disc can work, the rest aren't tried.
func TestOneErrorCanFailEveryExtra(t *testing.T) {
	e := newEnv(t, &fakeSteps{extraErr: map[int]error{2: jobs.AllExtras{Err: jobs.ErrDiscChanged}}})
	j := e.withExtras(t, jobs.Direct)
	e.engine.Run(ctx, j.ID)
	got := e.job(t, j.ID)
	if want := []jobs.ExtraResult{jobs.ExtraKept, jobs.ExtraFailed, jobs.ExtraFailed}; got.State != jobs.Done || !slices.Equal(results(got), want) {
		t.Errorf("state %s, results %v, want %v", got.State, results(got), want)
	}
	if got.Extras[2].Why != jobs.ErrDiscChanged.Error() {
		t.Errorf("why = %q", got.Extras[2].Why)
	}
	if slices.Contains(e.steps.ran(), "extra Cut Scene") {
		t.Error("the third extra was tried")
	}
}

// A shutdown during an extra isn't its failure: the restart rips that one
// again, into an empty folder, and neither the film nor the extras before it.
func TestARestartGoesOnWithTheNextExtra(t *testing.T) {
	cctx, cancel := context.WithCancel(ctx)
	steps := &fakeSteps{}
	e := newEnv(t, steps)
	steps.onExtra = func(_ context.Context, x jobs.Extra, dir string) {
		if x.Title == 2 {
			os.MkdirAll(dir, 0o755)
			os.WriteFile(filepath.Join(dir, "half.mkv"), []byte("x"), 0o644)
			cancel()
		}
	}
	j := e.withExtras(t, jobs.Direct)
	e.engine.Run(cctx, j.ID)
	got := e.job(t, j.ID)
	if want := []jobs.ExtraResult{jobs.ExtraKept, "", ""}; got.State != jobs.RippingExtras || !slices.Equal(results(got), want) {
		t.Fatalf("after the shutdown: %s, %v", got.State, results(got))
	}

	e.reopen(t)
	steps.calls = nil
	steps.onExtra = func(_ context.Context, x jobs.Extra, dir string) {
		if exists(filepath.Join(dir, "half.mkv")) {
			t.Errorf("extra %d saw the crashed attempt's file", x.Title)
		}
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if want := []string{"extra Making Of", "extra Cut Scene"}; !slices.Equal(steps.ran(), want) {
		t.Errorf("the restart ran %v, want %v", steps.ran(), want)
	}
	if st := e.state(t, j.ID); st != jobs.Done {
		t.Errorf("state %s", st)
	}
}

// Cancel during the extras stops them and keeps the film: the job is Done.
func TestCancelStopsTheExtras(t *testing.T) {
	steps := &fakeSteps{}
	e := newEnv(t, steps)
	started := make(chan struct{})
	steps.onExtra = func(cctx context.Context, x jobs.Extra, _ string) {
		if x.Title == 2 {
			close(started)
			<-cctx.Done()
		}
	}
	j := e.withExtras(t, jobs.Direct)
	ran := make(chan error, 1)
	go func() { ran <- e.engine.Run(ctx, j.ID) }()
	<-started
	if err := e.engine.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	<-ran
	got := e.job(t, j.ID)
	if want := []jobs.ExtraResult{jobs.ExtraKept, jobs.ExtraFailed, jobs.ExtraFailed}; got.State != jobs.Done || !slices.Equal(results(got), want) {
		t.Errorf("state %s, results %v", got.State, results(got))
	}
	if exists(e.engine.StagingDir(j.ID)) {
		t.Error("staging is still there")
	}
}

// Only the failed extras are tried again, and only when the drive is free.
func TestRetryExtras(t *testing.T) {
	steps := &fakeSteps{extraErr: map[int]error{2: errors.New("read error")}}
	e := newEnv(t, steps)
	j := e.withExtras(t, jobs.Direct)
	e.engine.Run(ctx, j.ID)

	other, _ := e.store.CreateJob(ctx, "/dev/sr0")
	if err := e.engine.RetryExtras(ctx, j.ID); !errors.Is(err, jobs.ErrDriveBusy) {
		t.Errorf("with another job in the drive: %v", err)
	}
	if got := e.job(t, j.ID); got.State != jobs.Done || got.FailedExtras() != 1 {
		t.Errorf("a refused retry changed the job: %s, %v", got.State, results(got))
	}
	e.engine.Cancel(ctx, other.ID)

	steps.calls, steps.extraErr = nil, nil
	if err := e.engine.RetryExtras(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got := e.job(t, j.ID)
	if got.State != jobs.Done || got.FailedExtras() != 0 || got.Extras[1].Why != "" {
		t.Errorf("after the retry: %s, %+v", got.State, got.Extras)
	}
	if want := []string{"extra Making Of"}; !slices.Equal(steps.ran(), want) {
		t.Errorf("the retry ran %v", steps.ran())
	}
	if err := e.engine.RetryExtras(ctx, j.ID); err == nil {
		t.Error("retried with nothing failed")
	}
}

// Extras of a disc ripped by backup + remux come from the backup, which
// waits outside the job's folder during the import and goes at the end.
func TestExtrasComeFromTheBackup(t *testing.T) {
	steps := &fakeSteps{}
	e := newEnv(t, steps)
	var atImport []string
	steps.importDone = func(dir string) {
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			atImport = append(atImport, f.Name())
		}
	}
	steps.onExtra = func(context.Context, jobs.Extra, string) {
		if len(steps.extraBackup) > 0 && !exists(steps.extraBackup[len(steps.extraBackup)-1]) {
			t.Error("the backup isn't there")
		}
	}
	j := e.withExtras(t, jobs.Backup)
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(atImport, "backup") {
		t.Errorf("the job's folder held the backup at the import: %v", atImport)
	}
	want := e.engine.StagingDir(j.ID) + "-backup"
	if !slices.Equal(steps.extraBackup, []string{want, want, want}) {
		t.Errorf("the extras were given %q, want %s", steps.extraBackup, want)
	}
	if exists(want) {
		t.Error("the backup is still there after the extras")
	}

	// Tried again, they still take that route, and the backup is to be made
	// again: progress counts it as the film's size (1000 beside 200).
	steps.extraErr, steps.extraBackup = map[int]error{2: errors.New("x")}, nil
	j = e.withExtras(t, jobs.Backup)
	want = e.engine.StagingDir(j.ID) + "-backup"
	e.engine.Run(ctx, j.ID)
	steps.extraErr, steps.extraBackup = nil, nil
	if err := e.engine.RetryExtras(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	steps.onExtra = nil
	e.engine.Run(ctx, j.ID)
	if !slices.Equal(steps.extraBackup, []string{want}) {
		t.Errorf("the retry was given %q, want %s", steps.extraBackup, want)
	}

	// Making it is most of the work: after it and the first of two extras,
	// (1000+100)/(1000+100+200) is done.
	steps.extraErr, steps.extraBackup = map[int]error{1: errors.New("x"), 2: errors.New("x")}, nil
	j = e.withExtras(t, jobs.Backup)
	want = e.engine.StagingDir(j.ID) + "-backup"
	e.engine.Run(ctx, j.ID)
	if err := e.engine.RetryExtras(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	e.engine.ProgressEvery = 0
	var at []float64
	steps.extraErr = nil
	steps.onExtra = func(context.Context, jobs.Extra, string) {
		at = append(at, e.job(t, j.ID).Progress)
		os.MkdirAll(want, 0o755)
	}
	e.engine.Run(ctx, j.ID)
	if !slices.Equal(at, []float64{0, 1100.0 / 1300}) {
		t.Errorf("progress as each extra starts, the first making the backup: %v", at)
	}

	// Straight from the disc, there is no backup to give.
	steps.extraBackup, steps.onExtra = nil, nil
	j = e.withExtras(t, jobs.Direct)
	e.engine.Run(ctx, j.ID)
	if !slices.Equal(steps.extraBackup, []string{"", "", ""}) {
		t.Errorf("the extras of a direct rip were given %q", steps.extraBackup)
	}
}

// What an approval may ask for.
func TestApprovingExtrasIsChecked(t *testing.T) {
	x := jobs.Extra{Title: 1, Name: "Trailer", Kind: jobs.Trailers}
	with := func(f func(*jobs.Extra)) []jobs.Extra { y := x; f(&y); return []jobs.Extra{y} }
	e := newEnv(t, &fakeSteps{})
	j := e.needsYou(t)
	for _, c := range []struct {
		name   string
		extras []jobs.Extra
		part   *jobs.Part
		want   string
	}{
		{"the film", with(func(x *jobs.Extra) { x.Title = 0 }), nil, "title 0 is the film"},
		{"no such title", with(func(x *jobs.Extra) { x.Title = 9 }), nil, "9"},
		{"twice", []jobs.Extra{x, x}, nil, "listed twice"},
		{"no name", with(func(x *jobs.Extra) { x.Name = " " }), nil, "needs a name"},
		{"a control character", with(func(x *jobs.Extra) { x.Name = "a\nb" }), nil, "isn't text"},
		{"too long", with(func(x *jobs.Extra) { x.Name = strings.Repeat("a", 201) }), nil, "isn't text"},
		{"a kind that isn't one", with(func(x *jobs.Extra) { x.Kind = "../../etc" }), nil, "isn't a kind"},
		{"a part of a set", []jobs.Extra{x}, &jobs.Part{Number: 1, Of: 2}, "split across discs"},
	} {
		err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Extras: c.extras, Part: c.part})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want %q", c.name, err, c.want)
		}
	}
	if st := e.state(t, j.ID); st != jobs.NeedsYou {
		t.Fatalf("a refused approval left the job %s", st)
	}

	// A result in the form is ignored, and the name is trimmed. "Not a part"
	// is no part.
	sent := with(func(x *jobs.Extra) { x.Name, x.Result, x.Why = " Trailer ", jobs.ExtraKept, "?" })
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Extras: sent, Part: &jobs.Part{}}); err != nil {
		t.Fatal(err)
	}
	if got := e.job(t, j.ID).Extras; !slices.Equal(got, []jobs.Extra{x}) {
		t.Errorf("saved %+v, want %+v", got, x)
	}
}

// A retry from the scan may find another disc, so the extras are chosen
// again; a retry of the step that failed keeps them.
func TestARescanForgetsTheExtras(t *testing.T) {
	for in, want := range map[jobs.State]int{jobs.Detected: 0, jobs.Verifying: 3} {
		e := newEnv(t, &fakeSteps{failIn: "verify"})
		j := e.withExtras(t, jobs.Direct)
		e.engine.Run(ctx, j.ID)
		failed := e.job(t, j.ID)
		failed.FailedIn = in // Detected: CheckDisc found another disc
		if err := e.store.Move(ctx, failed, jobs.Failed, ""); err != nil {
			t.Fatal(err)
		}
		if err := e.engine.Retry(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		if got := e.job(t, j.ID); len(got.Extras) != want {
			t.Errorf("retried from %s: %d extras, want %d", in, len(got.Extras), want)
		}
	}
}

func TestKindOfLabel(t *testing.T) {
	for label, want := range map[string]jobs.ExtraKind{
		"Trailer": jobs.Trailers, "DeletedScene": jobs.DeletedScenes, "Extra": jobs.OtherExtras, "": jobs.OtherExtras,
	} {
		if got := jobs.KindOfLabel(label); got != want {
			t.Errorf("%q is %q, want %q", label, got, want)
		}
	}
}
