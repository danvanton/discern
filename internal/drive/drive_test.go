package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// script plays back states for one drive, one per poll, then repeats the
// last.
type script struct {
	mu     sync.Mutex
	states []State
	errs   []error
	i      int
}

func (s *script) status(string) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := min(s.i, len(s.states)-1)
	s.i++
	var err error
	if i < len(s.errs) {
		err = s.errs[i]
	}
	return s.states[i], err
}

func (s *script) done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.i > len(s.states)+2
}

func watch(t *testing.T, sc *script) []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var started []string
	w := &Watcher{
		Drives: []string{"/dev/sr0"},
		Every:  time.Millisecond,
		Status: sc.status,
		OnDisc: func(_ context.Context, d string) {
			mu.Lock()
			started = append(started, d)
			mu.Unlock()
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	go w.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !sc.done() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	mu.Lock()
	defer mu.Unlock()
	return started
}

func TestADiscGoingInStartsAJob(t *testing.T) {
	got := watch(t, &script{states: []State{NoDisc, TrayOpen, NotReady, DiscOK, DiscOK, DiscOK}})
	if len(got) != 1 {
		t.Errorf("OnDisc ran %d times, want once", len(got))
	}
}

// A disc already in the tray at start-up may be one finished before a
// restart: it must not be ripped again by itself.
func TestADiscPresentAtStartupIsLeftAlone(t *testing.T) {
	if got := watch(t, &script{states: []State{DiscOK, DiscOK, DiscOK}}); len(got) != 0 {
		t.Errorf("OnDisc ran %d times for a disc that was already there", len(got))
	}
}

func TestSwappingDiscsStartsOneJobEach(t *testing.T) {
	got := watch(t, &script{states: []State{NoDisc, DiscOK, DiscOK, TrayOpen, NoDisc, DiscOK, DiscOK}})
	if len(got) != 2 {
		t.Errorf("OnDisc ran %d times for two discs", len(got))
	}
}

// A drive whose disc spins up reads not ready and then ready again; the
// disc never left, so it isn't a disc going in (decision D83). A drive that
// read "no information" could have had its disc swapped, so it counts.
func TestADriveReadyAgainWithoutTheTrayOpeningIsTheSameDisc(t *testing.T) {
	for _, c := range []struct {
		name   string
		states []State
		want   int
	}{
		{"spin-up after going in", []State{NoDisc, NotReady, DiscOK, NotReady, DiscOK, DiscOK}, 1},
		{"spin-up of a disc there at start", []State{DiscOK, NotReady, DiscOK, DiscOK}, 0},
		{"spinning up at start", []State{NotReady, DiscOK, DiscOK}, 0},
		{"no information, then ready", []State{DiscOK, Unknown, DiscOK, DiscOK}, 1},
		{"a second disc after a spin-up", []State{NoDisc, DiscOK, NotReady, DiscOK, TrayOpen, NotReady, DiscOK}, 2},
	} {
		if got := watch(t, &script{states: c.states}); len(got) != c.want {
			t.Errorf("%s: OnDisc ran %d times, want %d", c.name, len(got), c.want)
		}
	}
}

func TestADriveThatErrorsAndRecoversCounts(t *testing.T) {
	boom := errors.New("drive gone")
	got := watch(t, &script{
		states: []State{NoDisc, Unknown, DiscOK},
		errs:   []error{nil, boom, nil},
	})
	if len(got) != 1 {
		t.Errorf("OnDisc ran %d times, want once after the drive came back", len(got))
	}
}

// A drive that couldn't be read may have had its disc swapped meanwhile, so
// the disc it reads afterwards counts as going in (decision D83).
func TestADiscReadAfterTheDriveFailedCounts(t *testing.T) {
	got := watch(t, &script{
		states: []State{DiscOK, Unknown, DiscOK, DiscOK},
		errs:   []error{nil, errors.New("drive gone"), nil},
	})
	if len(got) != 1 {
		t.Errorf("OnDisc ran %d times, want once", len(got))
	}
	// Not when the failed read is the first: the disc was there at start.
	for _, errs := range [][]error{{errors.New("drive settling")}, nil} {
		if got := watch(t, &script{states: []State{Unknown, DiscOK, DiscOK}, errs: errs}); len(got) != 0 {
			t.Errorf("first read failed (%v): OnDisc ran %d times, want none", errs, len(got))
		}
	}
}

// A spin-up flip isn't a tray change: the disc can't have been swapped, so
// the count CheckDisc compares doesn't move (decision D83).
func TestASpinUpDoesNotCountAsATrayChange(t *testing.T) {
	tr := NewTracker()
	sc := &script{states: []State{DiscOK, NotReady, DiscOK, NotReady, DiscOK, TrayOpen, NotReady, DiscOK}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := &Watcher{Drives: []string{"/dev/sr0"}, Every: time.Millisecond, Status: sc.status,
		OnDisc: func(context.Context, string) {}, Tracker: tr, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	go func() { w.Run(ctx); close(done) }()
	for !sc.done() {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if gen, _ := tr.Generation("/dev/sr0"); gen != 2 {
		t.Errorf("generation = %d; want 2 (tray open, then closed), not the spin-ups", gen)
	}
}

func TestStateNames(t *testing.T) {
	if DiscOK.String() != "disc ready" || TrayOpen.String() != "tray open" {
		t.Error("state names changed")
	}
	if s := State(9).String(); s != "state(9)" {
		t.Errorf("an unknown state is named %q", s)
	}
}

func TestTrackerCountsChanges(t *testing.T) {
	tr := NewTracker()
	if _, ok := tr.Generation("/dev/sr0"); ok {
		t.Error("a drive never read can't be known")
	}
	sc := &script{states: []State{DiscOK, DiscOK, TrayOpen, NoDisc, DiscOK, DiscOK}}
	ctx, cancel := context.WithCancel(context.Background())
	w := &Watcher{Drives: []string{"/dev/sr0"}, Every: time.Millisecond, Status: sc.status,
		OnDisc: func(context.Context, string) {}, Tracker: tr, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	go w.Run(ctx)
	for !sc.done() {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if gen, ok := tr.Generation("/dev/sr0"); !ok || gen != 3 {
		t.Errorf("generation = %d, %v; want 3 changes (open, empty, ready), known", gen, ok)
	}
}

// The tracker keeps the last state read, for the dashboard: Unknown until
// the first read and while the drive can't be read.
func TestTrackerKeepsTheLastState(t *testing.T) {
	tr := NewTracker()
	if s := tr.State("/dev/sr0"); s != Unknown {
		t.Errorf("before any read: %v", s)
	}
	tr.observe("/dev/sr0", TrayOpen, false)
	if s := tr.State("/dev/sr0"); s != TrayOpen {
		t.Errorf("after a read: %v; want tray open", s)
	}
	tr.observe("/dev/sr0", Unknown, true) // the drive couldn't be read
	if s := tr.State("/dev/sr0"); s != Unknown {
		t.Errorf("after a failed read: %v; want unknown", s)
	}
}

// A disc leaving the drive (the tray opens, or it reads as closed and
// empty) is reported once per removal, and also at the first read, so a
// disc taken out while Discern wasn't running is noticed (decision D58).
func TestARemovedDiscIsReported(t *testing.T) {
	for _, c := range []struct {
		name   string
		states []State
		want   int
	}{
		{"open, then shut empty, counts once", []State{DiscOK, TrayOpen, TrayOpen, NoDisc, NoDisc}, 1},
		{"two removals", []State{DiscOK, TrayOpen, DiscOK, DiscOK, NoDisc}, 2},
		{"open at start", []State{TrayOpen, TrayOpen, DiscOK}, 1},
		{"empty at start", []State{NoDisc, NoDisc}, 1},
		{"a disc throughout", []State{DiscOK, NotReady, DiscOK}, 0},
	} {
		sc := &script{states: c.states}
		ctx, cancel := context.WithCancel(context.Background())
		var mu sync.Mutex
		removed := 0
		w := &Watcher{Drives: []string{"/dev/sr0"}, Every: time.Millisecond, Status: sc.status,
			OnDisc:    func(context.Context, string) {},
			OnRemoved: func(context.Context, string) { mu.Lock(); removed++; mu.Unlock() },
			Log:       slog.New(slog.NewTextHandler(io.Discard, nil))}
		go w.Run(ctx)
		deadline := time.Now().Add(5 * time.Second)
		for !sc.done() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		cancel()
		mu.Lock()
		if removed != c.want {
			t.Errorf("%s: OnRemoved ran %d times, want %d", c.name, removed, c.want)
		}
		mu.Unlock()
	}
}

// lockedBuffer is a log destination the watcher's goroutine can write to
// while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Every change of a drive's state is logged once, with the tray generation
// it brought the drive to, and so is the first read. Repeated reads of the
// same state and a failing drive's ticks are not.
func TestEveryStateChangeIsLogged(t *testing.T) {
	boom := errors.New("drive gone")
	sc := &script{
		states: []State{DiscOK, DiscOK, TrayOpen, TrayOpen, NoDisc, Unknown, Unknown, NotReady, DiscOK, DiscOK},
		errs:   []error{nil, nil, nil, nil, nil, boom, boom},
	}
	var out lockedBuffer
	tr := NewTracker()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w := &Watcher{Drives: []string{"/dev/sr0"}, Every: time.Millisecond, Status: sc.status,
		OnDisc: func(context.Context, string) {}, Tracker: tr,
		Log: slog.New(slog.NewJSONHandler(&out, nil))}
	go func() { w.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for !sc.done() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done

	var got []string
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var rec struct {
			Msg, From, To string
			Gen           uint64 `json:"tray_gen"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if rec.Msg == "drive state" {
			got = append(got, fmt.Sprintf("%s>%s@%d", rec.From, rec.To, rec.Gen))
		}
	}
	// The two failed reads raise the generation (a swap could go unseen)
	// but log only the failure; the next good read logs from "unknown".
	want := []string{
		"unknown>disc ready@0",
		"disc ready>tray open@1",
		"tray open>no disc@2",
		"unknown>not ready@5",
		"not ready>disc ready@5", // a spin-up isn't a tray change (D83)
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("logged\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// A drive that stops answering counts as lost once, until it answers again;
// one that never answered was never there to lose.
func TestTrackerCountsALostDrive(t *testing.T) {
	tr := NewTracker()
	for _, s := range []State{Unknown, Unknown, DiscOK, Unknown, Unknown, NotReady, DiscOK, Unknown} {
		tr.observe("/dev/sr0", s, true)
	}
	if n := tr.Lost("/dev/sr0"); n != 2 {
		t.Errorf("lost %d times, want 2", n)
	}
	if n := tr.Lost("/dev/sr1"); n != 0 {
		t.Errorf("another drive lost %d times", n)
	}
}
