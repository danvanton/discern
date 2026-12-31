// Package jobs moves each disc through Discern's steps: scan, identify,
// select, rip, verify, import (docs/DESIGN.md, section 6).
//
// A job's state is saved after every step, so the database, not memory, is
// the source of truth. Every step is safe to run again, so recovering from a
// crash is simply "run the step the saved state names". That is the whole
// recovery design.
package jobs

import "fmt"

// State is where a job is in its journey. The values are stored in the
// database, so they must never be renamed.
type State string

const (
	Detected    State = "detected"    // a disc went in; nothing done yet
	Scanning    State = "scanning"    // makemkvcon info is reading the disc
	Identifying State = "identifying" // working out which movie this is
	Selecting   State = "selecting"   // choosing the titles to rip
	NeedsYou    State = "needs_you"   // waiting for the user to choose or approve
	Ripping     State = "ripping"     // makemkvcon mkv, under the watchdog
	Stalled     State = "stalled"     // the watchdog stopped a stalled rip; the fallback comes next (D64)
	BackingUp   State = "backing_up"  // makemkvcon backup copies the disc (D11)
	Remuxing    State = "remuxing"    // mkvmerge builds the MKVs from the backup
	Verifying   State = "verifying"   // checking the files against the scan
	// A part of a multi-disc movie, verified, waiting for the other parts
	// (decisions D74-D81). It doesn't hold the drive.
	WaitingForSet State = "waiting_for_set"
	Joining       State = "joining"   // mkvmerge appends the set's parts into one file
	Importing     State = "importing" // handing the files to Radarr or the library
	// The film is in, and the extras chosen with it are ripped (decision
	// D125). It holds the drive.
	RippingExtras State = "ripping_extras"
	Done          State = "done"
	Failed        State = "failed"
	Cancelled     State = "cancelled"
)

// transitions lists, for each state, the states a job may move to next. It is
// data, not code, so the whole state machine can be read (and drawn) from
// this one table, and extended by adding entries.
var transitions = map[State][]State{
	Detected:    {Scanning, Failed, Cancelled},
	Scanning:    {Identifying, Failed, Cancelled},
	Identifying: {Selecting, Failed, Cancelled},
	Selecting:   {Ripping, NeedsYou, Failed, Cancelled},
	NeedsYou:    {Ripping, Cancelled},
	// BackingUp: the job takes the Backup + remux route, chosen by the user
	// or by the strategy history (decisions D66, D69).
	Ripping: {Verifying, Stalled, BackingUp, Failed, Cancelled},
	Stalled: {BackingUp, Failed, Cancelled},
	// NeedsYou: staging hasn't the space for a backup (decision D68).
	BackingUp: {Remuxing, NeedsYou, Failed, Cancelled},
	Remuxing:  {Verifying, Failed, Cancelled},
	Verifying: {Importing, WaitingForSet, Failed, Cancelled},
	// The last part to arrive joins the set; the others end Done once it
	// has imported the joined file (decision D76).
	WaitingForSet: {Joining, Done, Cancelled},
	Joining:       {Importing, Failed, Cancelled},
	// No Cancelled: an import that has started must finish or fail, so
	// Radarr and Discern never disagree about where the file is.
	Importing: {RippingExtras, Done, Failed},
	// Only Done: the film is in, whatever happens to its extras. Cancel
	// stops the extras and ends the job Done too.
	RippingExtras: {Done},
	// Retry resumes at the step that failed, or rescans from the start.
	Failed: {Detected, Ripping, BackingUp, Remuxing, Verifying, Joining, Importing, Cancelled},
	// The extras that failed are tried again (decision D125).
	Done:      {RippingExtras},
	Cancelled: nil,
}

// AllStates returns every state, in the order a job meets them.
func AllStates() []State {
	return []State{Detected, Scanning, Identifying, Selecting, NeedsYou, Ripping,
		Stalled, BackingUp, Remuxing, Verifying, WaitingForSet, Joining, Importing, RippingExtras, Done, Failed, Cancelled}
}

// CanMove reports whether a job may go from one state to another.
func CanMove(from, to State) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Terminal states end a job: nothing more happens to it by itself.
func (s State) Terminal() bool { return s == Done || s == Cancelled }

// Active states hold the drive: no other job may start on it. Failed is not
// active (the drive is free for the next disc) until the job is retried, and
// neither are WaitingForSet and Joining: a part's disc is done, the next part
// goes in the same drive, and the join reads only staging. (A joining part's
// import doesn't hold the drive either; the database's index knows it by its
// set, since Importing alone can't tell.)
func (s State) Active() bool {
	return !s.Terminal() && s != Failed && s != WaitingForSet && s != Joining
}

// Valid reports whether s is one of the states above, for values read back
// from the database.
func (s State) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// TransitionError reports a move the table above does not allow.
type TransitionError struct{ From, To State }

func (e *TransitionError) Error() string {
	return fmt.Sprintf("a job can't go from %s to %s", e.From, e.To)
}
