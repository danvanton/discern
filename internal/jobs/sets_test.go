package jobs_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/danvanton/discern/internal/jobs"
)

// part runs a disc to NeedsYou on drive and approves title 0 as part n of
// of, then runs it as far as it goes.
func (e *env) part(t *testing.T, drive string, n, of int) *jobs.Job {
	t.Helper()
	j, err := e.store.CreateJob(ctx, drive)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Part: &jobs.Part{Number: n, Of: of}}); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	return j
}

// A two-disc movie (decisions D74-D81): part 1 waits without holding the
// drive, part 2 goes in the same drive, joins both and imports the joined
// file, and part 1 then ends Done. Both staging folders go, and the set is
// closed, so the movie's next disc starts a new set.
func TestTwoDiscsJoinAndImportOnce(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	var imported string
	e.steps.importDone = func(dir string) { imported = dir }

	one := e.part(t, "/dev/sr0", 1, 2)
	if st := e.state(t, one.ID); st != jobs.WaitingForSet {
		t.Fatalf("part 1 is %s, want waiting_for_set", st)
	}
	if slices.Contains(e.steps.ran(), "import") {
		t.Fatal("part 1 was imported on its own")
	}

	two := e.part(t, "/dev/sr0", 2, 2) // the drive is free for the next disc
	if st := e.state(t, two.ID); st != jobs.Done {
		t.Fatalf("part 2 is %s, want done", st)
	}
	want := []jobs.State{jobs.Ripping, jobs.Verifying, jobs.WaitingForSet, jobs.Joining, jobs.Importing, jobs.Done}
	if h := e.history(t, two.ID); !slices.Equal(h[len(h)-len(want):], want) {
		t.Errorf("part 2's history %v", h)
	}
	if got, _ := e.store.Job(ctx, one.ID); got.State != jobs.Done || !strings.Contains(got.Note, "joined into job") {
		t.Errorf("part 1: %s, note %q", got.State, got.Note)
	}
	if got, _ := e.store.Job(ctx, two.ID); got.Note != "joined 2 discs into one file" {
		t.Errorf("part 2's note %q, want what it did, not that it waited", got.Note)
	}
	if !slices.Equal(e.steps.joinSaw, []string{e.engine.StagingDir(one.ID), e.engine.StagingDir(two.ID)}) {
		t.Errorf("joined %v", e.steps.joinSaw)
	}
	if imported != filepath.Join(e.engine.StagingDir(two.ID), "joined") {
		t.Errorf("imported %s, want the joined folder", imported)
	}
	if n := strings.Count(strings.Join(e.steps.ran(), " "), "import"); n != 1 {
		t.Errorf("%d imports, want 1", n)
	}
	for _, j := range []*jobs.Job{one, two} {
		if _, err := os.Stat(e.engine.StagingDir(j.ID)); !os.IsNotExist(err) {
			t.Errorf("job %d's staging is still there: %v", j.ID, err)
		}
	}
	first, _ := e.store.Job(ctx, one.ID)
	again := e.part(t, "/dev/sr0", 1, 2)
	if got, _ := e.store.Job(ctx, again.ID); got.Part.Set == first.Part.Set {
		t.Error("a disc after the import joined the closed set")
	}
}

// The parts may go in in any order (decision D77): the join still appends
// part 1 first.
func TestPartsInAnyOrder(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	two := e.part(t, "/dev/sr0", 2, 2)
	one := e.part(t, "/dev/sr0", 1, 2)
	if st := e.state(t, one.ID); st != jobs.Done {
		t.Fatalf("part 1 (in last) is %s", st)
	}
	if !slices.Equal(e.steps.joinSaw, []string{e.engine.StagingDir(one.ID), e.engine.StagingDir(two.ID)}) {
		t.Errorf("joined %v, want part 1 first", e.steps.joinSaw)
	}
}

// Approving as a part is checked (decisions D76-D78): one title, a part
// number within the count, no part number twice in a set, and no second
// open set or other count for the movie. A refused approval leaves the
// disc waiting for the user.
func TestApprovingAPartIsChecked(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	e.part(t, "/dev/sr0", 1, 2)
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	for _, c := range []struct {
		titles []int
		part   jobs.Part
		want   error
	}{
		{[]int{0, 1}, jobs.Part{Number: 2, Of: 2}, nil},
		{[]int{0}, jobs.Part{Number: 3, Of: 2}, nil},
		{[]int{0}, jobs.Part{Number: 1, Of: 1}, nil},
		{[]int{0}, jobs.Part{Number: 1, Of: 2}, jobs.ErrPartTaken},
		{[]int{0}, jobs.Part{Number: 2, Of: 3}, jobs.ErrSetUnsure},
	} {
		err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: c.titles, Strategy: jobs.Direct, Part: &c.part})
		if err == nil || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("titles %v, part %+v: err = %v, want %v", c.titles, c.part, err, c.want)
		}
		if st := e.state(t, j.ID); st != jobs.NeedsYou {
			t.Fatalf("after a refused approval the job is %s", st)
		}
	}
}

// A join that fails (tracks that differ, no room: decisions D79, D81)
// joins nothing and imports nothing; Retry joins again.
func TestAFailedJoinIsRetried(t *testing.T) {
	e := newEnv(t, &fakeSteps{joinErr: errors.New("part 2's tracks don't line up with part 1's")})
	e.part(t, "/dev/sr0", 1, 2)
	two := e.part(t, "/dev/sr0", 2, 2)
	got, _ := e.store.Job(ctx, two.ID)
	if got.State != jobs.Failed || got.FailedIn != jobs.Joining || !strings.Contains(got.Note, "line up") {
		t.Fatalf("part 2: %s in %s, note %q", got.State, got.FailedIn, got.Note)
	}
	if slices.Contains(e.steps.ran(), "import") {
		t.Fatal("a failed join was imported")
	}
	e.steps.joinErr = nil
	if err := e.engine.Retry(ctx, two.ID); err != nil {
		t.Fatal(err)
	}
	e.engine.Run(ctx, two.ID)
	if st := e.state(t, two.ID); st != jobs.Done {
		t.Errorf("after Retry part 2 is %s", st)
	}
}

// Cancelling a part cancels the whole set (decision D80), and deletes the
// parts' files; a set whose joined file is being imported can't be.
func TestCancellingAPartCancelsTheSet(t *testing.T) {
	e := newEnv(t, &fakeSteps{failIn: "rip"})
	one, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, one.ID)
	e.steps.failIn = ""
	e.engine.Approve(ctx, one.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Part: &jobs.Part{Number: 1, Of: 2}})
	e.engine.Run(ctx, one.ID)
	e.steps.failIn = "rip"
	two := e.part(t, "/dev/sr0", 2, 2) // fails ripping
	if st := e.state(t, two.ID); st != jobs.Failed {
		t.Fatalf("part 2 is %s, want failed", st)
	}
	if err := e.engine.Cancel(ctx, one.ID); err != nil {
		t.Fatal(err)
	}
	for _, j := range []*jobs.Job{one, two} {
		if st := e.state(t, j.ID); st != jobs.Cancelled {
			t.Errorf("job %d is %s, want cancelled", j.ID, st)
		}
		if _, err := os.Stat(e.engine.StagingDir(j.ID)); !os.IsNotExist(err) {
			t.Errorf("job %d's staging is still there", j.ID)
		}
	}
	e.steps.failIn = ""
	if next := e.part(t, "/dev/sr0", 1, 2); e.state(t, next.ID) != jobs.WaitingForSet {
		t.Error("a new disc couldn't start a new set after the cancel")
	}
}

// After a restart, a waiting part whose set is complete joins it, and one
// whose set was imported by another part ends Done: both cases a crash can
// leave behind.
func TestWaitingPartsResumeAfterARestart(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	one := e.part(t, "/dev/sr0", 1, 2)
	// Part 2 got to WaitingForSet, and Discern stopped before it joined.
	two, _ := e.store.CreateJob(ctx, "/dev/sr0")
	j, _ := e.store.Job(ctx, one.ID)
	two.Disc, two.Movie, two.Titles = j.Disc, j.Movie, []int{0}
	two.Part = &jobs.Part{Set: j.Part.Set, Number: 2, Of: 2}
	if err := e.store.Move(ctx, two, jobs.WaitingForSet, ""); err != nil {
		t.Fatal(err)
	}
	e.reopen(t)
	ids, err := e.engine.ResumableJobs(ctx)
	if err != nil || !slices.Contains(ids, one.ID) || !slices.Contains(ids, two.ID) {
		t.Fatalf("resumable %v, %v", ids, err)
	}
	for _, id := range ids {
		if err := e.engine.Run(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if a, b := e.state(t, one.ID), e.state(t, two.ID); a != jobs.Done || b != jobs.Done {
		t.Errorf("after the restart: part 1 %s, part 2 %s", a, b)
	}
	if n := strings.Count(strings.Join(e.steps.ran(), " "), "join"); n != 1 {
		t.Errorf("joined %d times, want once", n)
	}
}

// If Discern stopped after the last part imported the joined file but
// before it ended the others, a waiting part ends Done at its next run,
// without joining or importing again.
func TestAPartWhoseSetWasImportedEndsDone(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	one := e.part(t, "/dev/sr0", 1, 2)
	j, _ := e.store.Job(ctx, one.ID)
	joiner, _ := e.store.CreateJob(ctx, "/dev/sr1")
	joiner.Part = &jobs.Part{Set: j.Part.Set, Number: 2, Of: 2}
	if err := e.store.Move(ctx, joiner, jobs.Done, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, one.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := e.store.Job(ctx, one.ID)
	if got.State != jobs.Done || !strings.Contains(got.Note, "joined into job") {
		t.Errorf("part 1: %s, note %q", got.State, got.Note)
	}
	if slices.Contains(e.steps.ran(), "join") {
		t.Error("the set was joined again")
	}
}

// A part back in NeedsYou (its backup found no room) keeps its set when it
// is approved again without a part: it must not import alone as the film.
func TestReapprovingAPartKeepsItsSet(t *testing.T) {
	e := newEnv(t, &fakeSteps{fallbackErr: fmt.Errorf("%w: need 100 GB", jobs.ErrNoRoom)})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Backup, Part: &jobs.Part{Number: 1, Of: 2}}); err != nil {
		t.Fatal(err)
	}
	e.engine.Run(ctx, j.ID)
	if st := e.state(t, j.ID); st != jobs.NeedsYou {
		t.Fatalf("job is %s, want needs_you (no room)", st)
	}
	e.steps.fallbackErr = nil
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}}); err != nil {
		t.Fatal(err)
	}
	e.engine.Run(ctx, j.ID)
	got, _ := e.store.Job(ctx, j.ID)
	if got.State != jobs.WaitingForSet || got.Part == nil || got.Part.Number != 1 {
		t.Errorf("after the second approval: %s, part %+v", got.State, got.Part)
	}
}

// An approval refused after it started a set closes that set again, so the
// movie's next disc isn't refused for an empty set with another count.
func TestARefusedApprovalLeavesNoEmptySet(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	j, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, j.ID)
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0, 1}, Strategy: jobs.Direct, Part: &jobs.Part{Number: 1, Of: 3}}); err == nil {
		t.Fatal("a part with two titles was approved")
	}
	if err := e.engine.Approve(ctx, j.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Part: &jobs.Part{Number: 1, Of: 2}}); err != nil {
		t.Errorf("approving as 1 of 2 after a refused 1 of 3: %v", err)
	}
}

// A new disc for a part whose disc failed replaces it (decision D77): only
// the failed job is cancelled, and the set goes on. A part held by a disc
// that hasn't failed is refused, naming that job.
func TestANewDiscReplacesAFailedPart(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	one := e.part(t, "/dev/sr0", 1, 2)
	e.steps.failIn = "rip"
	broken := e.part(t, "/dev/sr0", 2, 2)
	if st := e.state(t, broken.ID); st != jobs.Failed {
		t.Fatalf("part 2 is %s, want failed", st)
	}
	e.steps.failIn = ""
	taken, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, taken.ID)
	err := e.engine.Approve(ctx, taken.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Part: &jobs.Part{Number: 1, Of: 2}})
	if !errors.Is(err, jobs.ErrPartTaken) || !strings.Contains(err.Error(), fmt.Sprintf("job %d", one.ID)) {
		t.Errorf("part 1 again: err = %v, want ErrPartTaken naming job %d", err, one.ID)
	}
	if err := e.engine.Approve(ctx, taken.ID, jobs.Approval{Titles: []int{0}, Strategy: jobs.Direct, Part: &jobs.Part{Number: 2, Of: 2}}); err != nil {
		t.Fatal(err)
	}
	e.engine.Run(ctx, taken.ID)
	if got, _ := e.store.Job(ctx, broken.ID); got.State != jobs.Cancelled || !strings.Contains(got.Note, "replaced by job") {
		t.Errorf("the failed part: %s, note %q", got.State, got.Note)
	}
	if a, b := e.state(t, one.ID), e.state(t, taken.ID); a != jobs.Done || b != jobs.Done {
		t.Errorf("part 1 %s, the new part 2 %s; want both done", a, b)
	}
}

// The join checks it has every part (fail closed), also when Retry runs it
// straight after a failed join.
func TestAJoinWithAPartMissingFails(t *testing.T) {
	e := newEnv(t, &fakeSteps{joinErr: errors.New("no room")})
	one := e.part(t, "/dev/sr0", 1, 2)
	two := e.part(t, "/dev/sr0", 2, 2)
	// Part 1 leaves the set behind the engine's back.
	gone, _ := e.store.Job(ctx, one.ID)
	e.store.Move(ctx, gone, jobs.Cancelled, "")
	e.steps.joinErr = nil
	e.engine.Retry(ctx, two.ID)
	e.engine.Run(ctx, two.ID)
	got, _ := e.store.Job(ctx, two.ID)
	if got.State != jobs.Failed || !strings.Contains(got.Note, "1 of its 2 parts") {
		t.Errorf("part 2: %s, note %q", got.State, got.Note)
	}
	if n := strings.Count(strings.Join(e.steps.ran(), " "), "join"); n != 1 {
		t.Errorf("Join ran %d times, want once (the first, failed one)", n)
	}
}

// The joined film's edition is the joining part's, or, when it has none, the
// first part's that has one (decision D111).
func TestTheJoinerTakesTheEdition(t *testing.T) {
	for _, c := range []struct{ one, two, want string }{
		{"Extended Edition", "", "Extended Edition"},
		{"Extended Edition", "extended edition", "extended edition"},
		{"", "", ""},
	} {
		e := newEnv(t, &fakeSteps{})
		var last *jobs.Job
		for i, edition := range []string{c.one, c.two} {
			last, _ = e.store.CreateJob(ctx, fmt.Sprintf("/dev/sr%d", i))
			e.engine.Run(ctx, last.ID)
			a := jobs.Approval{Titles: []int{0}, Edition: edition, Strategy: jobs.Direct, Part: &jobs.Part{Number: 2 - i, Of: 2}} // part 1 comes last, and joins
			if err := e.engine.Approve(ctx, last.ID, a); err != nil {
				t.Fatal(err)
			}
			if err := e.engine.Run(ctx, last.ID); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := e.store.Job(ctx, last.ID); got.State != jobs.Done || got.Edition != c.want {
			t.Errorf("%q and %q: %s with edition %q", c.one, c.two, got.State, got.Edition)
		}
	}
}

// Two parts that name different editions may be halves of different cuts, so
// the second is refused, still waiting, and can be approved under the same
// name (decision D114).
func TestPartsWithDifferentEditionsAreRefused(t *testing.T) {
	e := newEnv(t, &fakeSteps{})
	approval := func(n int, edition string) jobs.Approval {
		return jobs.Approval{Titles: []int{0}, Edition: edition, Strategy: jobs.Direct, Part: &jobs.Part{Number: n, Of: 2}}
	}
	one, _ := e.store.CreateJob(ctx, "/dev/sr0")
	e.engine.Run(ctx, one.ID)
	if err := e.engine.Approve(ctx, one.ID, approval(1, "Extended Edition")); err != nil {
		t.Fatal(err)
	}
	e.engine.Run(ctx, one.ID)
	two, _ := e.store.CreateJob(ctx, "/dev/sr1")
	e.engine.Run(ctx, two.ID)
	if err := e.engine.Approve(ctx, two.ID, approval(2, "Theatrical Cut")); err == nil || !strings.Contains(err.Error(), "Extended Edition") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := e.store.Job(ctx, two.ID); got.State != jobs.NeedsYou || got.Edition != "" || got.Part != nil {
		t.Fatalf("after the refusal: %s, edition %q, part %v", got.State, got.Edition, got.Part)
	}
	if err := e.engine.Approve(ctx, two.ID, approval(2, "Extended Edition")); err != nil {
		t.Fatal(err)
	}
	if err := e.engine.Run(ctx, two.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.store.Job(ctx, two.ID); got.State != jobs.Done {
		t.Errorf("the set ended %s", got.State)
	}
}
