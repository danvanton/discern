// Package drive notices discs going into optical drives, and ejects them.
//
// It asks the kernel directly (an ioctl on /dev/srN) instead of asking
// MakeMKV: listing drives through makemkvcon makes it query every drive,
// which disturbs a rip in progress (docs/DESIGN.md, section 5).
package drive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// State is what a drive reports about its tray.
type State int

const (
	Unknown  State = iota
	NoDisc         // tray closed and empty
	TrayOpen       // tray open
	NotReady       // a disc is spinning up
	DiscOK         // a disc is in and readable
)

func (s State) String() string {
	names := [...]string{"unknown", "no disc", "tray open", "not ready", "disc ready"}
	if int(s) < 0 || int(s) >= len(names) {
		return fmt.Sprintf("state(%d)", int(s))
	}
	return names[s]
}

// LogValue logs a state by its name: the JSON log would print the number.
func (s State) LogValue() slog.Value { return slog.StringValue(s.String()) }

// ErrUnsupported means drives can't be watched or ejected on this operating
// system (anything but Linux). Discs are then started from the web UI's Scan
// button.
var ErrUnsupported = errors.New("optical drive control needs Linux")

// Tracker counts tray changes per drive: the changes that could swap a
// disc, to or from the tray open, the drive empty or unreadable. A flip
// between "disc ready" and "not ready" isn't one (decision D83). Something
// that scanned a disc can note the count, and later know the disc can't
// have been swapped if the count hasn't moved. It also keeps the last state seen,
// for the dashboard, and how often the drive was lost, for the metrics.
// It is safe for concurrent use.
type Tracker struct {
	mu    sync.Mutex
	gen   map[string]uint64
	known map[string]bool
	state map[string]State
	lost  map[string]uint64
}

func NewTracker() *Tracker {
	return &Tracker{gen: map[string]uint64{}, known: map[string]bool{}, state: map[string]State{}, lost: map[string]uint64{}}
}

// State returns the last state the watcher read for drive: Unknown before
// the first read, while the drive can't be read, and on systems where
// drives can't be watched.
func (t *Tracker) State(drive string) State {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state[drive]
}

// Generation returns how many changes drive has seen, and whether the count
// can be trusted: false until the drive has been read successfully, and on
// systems where drives can't be watched.
func (t *Tracker) Generation(drive string) (uint64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.gen[drive], t.known[drive]
}

// Lost returns how many times drive stopped answering since Discern started,
// as when its USB connection drops, however briefly.
func (t *Tracker) Lost(drive string) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lost[drive]
}

func (t *Tracker) observe(drive string, s State, changed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if changed {
		t.gen[drive]++
	}
	if s == Unknown && t.state[drive] != Unknown {
		t.lost[drive]++
	}
	t.known[drive] = true
	t.state[drive] = s
}

// Watcher polls drives and calls OnDisc when a disc becomes ready in one.
type Watcher struct {
	Drives []string
	Every  time.Duration
	// Status reads a drive's state; Status() in this package by default.
	Status func(device string) (State, error)
	// OnDisc is called, on the watcher's goroutine, when a disc goes in: a
	// drive reads DiscOK after it was seen with no disc (tray open, or closed
	// and empty) or couldn't be read. A drive that goes from DiscOK to
	// NotReady and back, as one does while its disc spins up, still holds
	// the same disc: no disc can change without the tray opening (decision
	// D83).
	OnDisc func(ctx context.Context, device string)
	// OnRemoved, if set, is called, on the watcher's goroutine, when a
	// drive goes from holding a disc (or an unknown state) to having none:
	// its tray opens, or it reads as closed and empty (decision D58). Unlike
	// OnDisc, it is also called at the first read, so a disc taken out while
	// Discern wasn't running is noticed at start.
	OnRemoved func(ctx context.Context, device string)
	// Tracker, if set, is told about every change of every drive.
	Tracker *Tracker
	Log     *slog.Logger
}

// Run polls until ctx ends.
//
// Only a disc going in starts anything. A disc already in the tray when
// Discern starts does not, even if it is still spinning up: it may be one
// that was finished before the restart, and ripping it again would be
// wrong. The user starts such a disc with the Scan button.
func (w *Watcher) Run(ctx context.Context) {
	status := w.Status
	if status == nil {
		status = Status
	}
	last := map[string]State{}
	lastErr := map[string]string{}
	// emptied holds the drives seen with no disc, or unreadable, since they
	// last read DiscOK: the next DiscOK there is a disc going in (D83).
	emptied := map[string]bool{}
	first := true
	t := time.NewTicker(w.Every)
	defer t.Stop()
	for {
		for _, d := range w.Drives {
			s, err := status(d)
			if errors.Is(err, ErrUnsupported) {
				w.Log.Warn("drive detection is not available on this system; start discs with the Scan button", "drive", d)
				return
			}
			if err != nil {
				// Log a failing drive once per new error, not every tick.
				if lastErr[d] != err.Error() {
					w.Log.Warn("reading drive status failed", "drive", d, "err", err)
					lastErr[d] = err.Error()
				}
				last[d] = Unknown
				// While a drive can't be read, a swap could go unseen. Not at
				// the first read: a disc there at start is left alone.
				if !first {
					emptied[d] = true
				}
				if w.Tracker != nil {
					w.Tracker.observe(d, Unknown, true)
				}
				continue
			}
			delete(lastErr, d)
			if w.Tracker != nil {
				w.Tracker.observe(d, s, !first && s != last[d] && (couldSwap(s) || couldSwap(last[d])))
			}
			if s != last[d] {
				w.logState(d, last[d], s)
			}
			if empty(s) || (s == Unknown && !first) {
				emptied[d] = true
			}
			if s == DiscOK && last[d] != DiscOK && !first {
				if emptied[d] {
					w.Log.Info("disc inserted", "drive", d)
					w.OnDisc(ctx, d)
				} else {
					w.Log.Info("the drive is ready again; the tray didn't open, so it is the same disc", "drive", d)
				}
			}
			if s == DiscOK {
				emptied[d] = false
			}
			if empty(s) && (first || !empty(last[d])) && w.OnRemoved != nil {
				w.Log.Info("no disc in the drive", "drive", d, "state", s)
				w.OnRemoved(ctx, d)
			}
			last[d] = s
		}
		first = false
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// logState logs a drive's state when it changes (the first read that
// gives a state counts, as a change from unknown), with the tray generation
// when there is a tracker. A drive's log then shows every tray opening and closing, not
// only the discs going in, and which generation a scan's read can be
// matched to (decision D82).
func (w *Watcher) logState(d string, from, to State) {
	attrs := []any{"drive", d, "from", from, "to", to}
	if w.Tracker != nil {
		gen, _ := w.Tracker.Generation(d)
		attrs = append(attrs, "tray_gen", gen)
	}
	w.Log.Info("drive state", attrs...)
}

// empty reports whether a drive in state s holds no disc: its tray is open,
// or it is closed and empty.
func empty(s State) bool { return s == TrayOpen || s == NoDisc }

// couldSwap reports whether a disc could be changed while a drive is in
// state s: it holds none, or it can't be read.
func couldSwap(s State) bool { return empty(s) || s == Unknown }
