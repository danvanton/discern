package jobs

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
)

// Job is one disc's trip through Discern.
type Job struct {
	ID    int64
	Drive string // device path, e.g. "/dev/sr0"
	State State

	Disc   *makemkv.Disc // what the scan found; nil before Scanning finishes
	Movie  *Movie        // which movie it is; nil if unknown
	Titles []int         // the titles chosen to rip
	// Selection is what the selector suggested, with its reasons; nil
	// before Select, and for jobs selected before it was saved.
	Selection *Selection
	// Languages is this disc's own track choice, made on the review page
	// (decision D34); nil means the Settings page's choice applies.
	Languages *lang.Choice
	// Strategy is how the titles get from the disc to MKV (section 9.3):
	// Unset until someone chooses, when the strategy history decides;
	// Direct or Backup once the user chose one, or Backup once a rip
	// stalled or the history says Direct stalled on this disc before.
	Strategy Strategy
	// Part is the job's place in a multi-disc movie's set (decision D76);
	// nil for a disc that is the whole movie. It is set on approval.
	Part *Part
	// Target is where the job imports, taken when it is approved or when
	// auto-import decides to rip it (decision D104); "" before then.
	Target Target
	// Edition is which cut the chosen title is ("Director's Cut"), for the
	// import to file it under; "" when nobody named one. The user confirms
	// or types it on approval; auto-import takes the selector's
	// (decisions D109, D110).
	Edition string
	// Extras are the titles to keep beside the film, chosen on approval,
	// and how each went (decisions D121-D126).
	Extras []Extra

	// Why the job is waiting in NeedsYou, or why it failed, in one sentence
	// for the UI.
	Note string
	// Failure says why a failed job failed, for the failure page; nil
	// otherwise.
	Failure *Failure
	// FailedIn is where Retry resumes: usually the state the job was in when
	// it failed, but Detected when its disc was swapped (a fresh scan is
	// needed).
	FailedIn State
	// Progress of the current rip, 0 to 1. Read from the store; only
	// Store.SetProgress writes it.
	Progress float64

	CreatedAt time.Time
	UpdatedAt time.Time
}

// Movie is the identified movie, in the terms Radarr and TMDb use.
type Movie struct {
	TMDbID int    `json:"tmdb_id"`
	Title  string `json:"title"`
	Year   int    `json:"year"`
	// Runtime is the film's length in minutes as Radarr's lookup gives it
	// (TMDb's), or 0 when unknown. A main title well under it suggests the
	// disc holds one part of the film (decision D75).
	Runtime int `json:"runtime,omitempty"`
}

// MaxEdition is the longest edition name accepted, in characters.
const MaxEdition = 60

// CheckEdition reports whether s can be an edition's name (decision D110).
// It ends up in a file name, as Plex's {edition-...} for one, so the
// characters that would break the tag or the path are refused, not dropped.
func CheckEdition(s string) error {
	if utf8.RuneCountInString(s) > MaxEdition {
		return fmt.Errorf("the edition is over %d characters", MaxEdition)
	}
	if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) || strings.ContainsAny(s, `{}[]<>:"/\|?*`) {
		return errors.New("the edition can't hold any of { } [ ] < > : \" / \\ | ? *")
	}
	return nil
}

// Limits on a movie typed in by hand (decision D106).
const (
	MaxMovieTitle = 200 // characters
	MinMovieYear  = 1870
	MaxMovieYear  = 2200
)

// Validate checks a movie chosen for a job: it has a TMDb id, or a title
// typed in by hand (decision D106); a typed title is text of a bounded
// length, and a year, if any, is plausible.
func (m Movie) Validate() error {
	t := strings.TrimSpace(m.Title)
	switch {
	case m.TMDbID < 0:
		return fmt.Errorf("%d isn't a TMDb id", m.TMDbID)
	case m.TMDbID == 0 && t == "":
		return errors.New("the movie needs a TMDb id or a title")
	case !utf8.ValidString(m.Title) || utf8.RuneCountInString(t) > MaxMovieTitle:
		return fmt.Errorf("the movie's title isn't text of up to %d characters", MaxMovieTitle)
	case m.Year != 0 && (m.Year < MinMovieYear || m.Year > MaxMovieYear):
		return fmt.Errorf("%d isn't a film's year", m.Year)
	}
	return nil
}

// Target is an import target (decision D96).
type Target string

const (
	TargetRadarr  Target = "radarr"  // Radarr's Manual Import
	TargetLibrary Target = "library" // Discern renames and moves the file
)

// Name is the target as the pages name it: "Radarr" or "Library".
func (t Target) Name() string {
	switch t {
	case TargetRadarr:
		return "Radarr"
	case TargetLibrary:
		return "Library"
	}
	return string(t)
}

// Validate refuses a target that isn't one of the two. "" is refused too:
// a job with no target can't import.
func (t Target) Validate() error {
	switch t {
	case TargetRadarr, TargetLibrary:
		return nil
	}
	return fmt.Errorf("import target %q isn't radarr or library", string(t))
}

// Name is the movie's title with its year, "Alien (1979)", or the title
// alone when the year isn't known.
func (m Movie) Name() string {
	if m.Year > 0 {
		return fmt.Sprintf("%s (%d)", m.Title, m.Year)
	}
	return m.Title
}

// Event is one transition in a job's history, as saved in the database.
type Event struct {
	JobID int64
	At    time.Time
	From  State
	To    State
	Note  string
}

// Transition is one move in some job's history, as the metrics count it
// (decision D118).
type Transition struct {
	From, To State
	// Detail is the failure's kind when To is Failed, the selector's
	// confidence when From is Selecting, "" otherwise or when unknown.
	Detail string
	After  time.Duration // how long the job was in From
}

// Selection is what the Select step decided: the selector's decision
// (internal/selector, decisions D43-D49). It is saved with the job, so the
// review page shows what made the choice even after TheDiscDB's index has
// changed.
type Selection struct {
	// Titles are the titles to pre-tick; none when the user must choose.
	Titles []int `json:"titles"`
	// Choices are the titles the user must choose one of: the cuts
	// TheDiscDB names when it lists two or more main titles, none of them
	// pre-ticked (decisions D41, D49), or the pick, pre-ticked, with the
	// titles that could be another cut of it (decision D108).
	Choices []int `json:"choices,omitempty"`
	// Editions are the cuts' names as far as the evidence gives them, by
	// title number: suggestions for the user to confirm (decision D109).
	Editions   map[int]string `json:"editions,omitempty"`
	Confidence Confidence     `json:"confidence"`
	// Reason sums the decision up in one sentence: the first hold, or else
	// the first reason. It becomes the job's note.
	Reason string `json:"reason"`
	// Reasons say what the evidence was, for the review page.
	Reasons []string `json:"reasons,omitempty"`
	// Holds say why the selector wouldn't act alone; empty if it would.
	Holds []string `json:"holds,omitempty"`
	// Labels are TheDiscDB's names for the disc's titles, by title number.
	Labels map[int]TitleLabel `json:"labels,omitempty"`
	// Movie is the movie TheDiscDB names for the disc, when it knows the
	// disc. The engine uses it when Identify found none (decision D47).
	Movie *Movie `json:"movie,omitempty"`
	// Auto is true when auto-import is on and the choice is sure enough to
	// rip without asking (decisions D60, D61).
	Auto bool `json:"auto,omitempty"`
	// Trial is true when auto-import is on trial and would have ripped this
	// disc without asking (decision D62).
	Trial bool `json:"trial,omitempty"`
	// Agreed records, for a trial, whether the user approved what Discern
	// would have done: the same titles and the same movie. Nil until the
	// user approves.
	Agreed *bool `json:"agreed,omitempty"`
	// Wait says why auto-import, on or on trial, didn't act on this disc.
	Wait string `json:"wait,omitempty"`
	// Has says the import target already has the film, checked before the
	// rip whatever the auto-import mode (decision D105): "Radarr already
	// has Alien (1979)". Empty when it doesn't, or couldn't be asked.
	Has string `json:"has,omitempty"`
}

// Strategy is a rip strategy (DESIGN section 9.3, decision D11).
type Strategy string

const (
	// Unset: nobody chose; the strategy history decides (decision D66),
	// and Direct is tried unless it stalled on this disc before. The zero
	// value: a plain approval, and auto-import.
	Unset Strategy = ""
	// Direct: makemkvcon mkv straight to MKV, chosen: the history doesn't
	// override it.
	Direct Strategy = "direct"
	// Backup: makemkvcon backup copies the disc, then mkvmerge builds the
	// MKVs from the chosen titles' playlists.
	Backup Strategy = "backup"
)

// Attempt is one rip attempt in the strategy history (decisions D66, D71):
// how it went for this disc with this MakeMKV version.
type Attempt struct {
	Disc     string // makemkv.Disc.Fingerprint
	MakeMKV  string // MakeMKV's version; "" when unknown (a development makemkvcon)
	Strategy Strategy
	Result   string // AttemptOK, AttemptStalled or AttemptFailed
	JobID    int64
}

// Attempt results.
const (
	AttemptOK      = "ok"
	AttemptStalled = "stalled"
	AttemptFailed  = "failed"
)

// TrialTally is how auto-import's trial has gone (decision D62): of the
// discs it would have ripped on its own, how many the user approved the
// same way, and which jobs they approved otherwise.
type TrialTally struct {
	Agreed   int
	Differed []int64 // newest first
}

// Total is the number of trial discs the user has answered.
func (t TrialTally) Total() int { return t.Agreed + len(t.Differed) }

// Confidence is how strong the selector's evidence is (decision D44).
type Confidence string

const (
	// High: TheDiscDB knows the disc and names one main title, and nothing
	// contradicts it.
	High Confidence = "high"
	// Medium: the scan alone points to one title (the only feature-length
	// one after the decoy checks), and nothing contradicts it.
	Medium Confidence = "medium"
	// Low: there are holds. The pre-ticked titles, if any, are a guess.
	Low Confidence = "low"
)

// TitleLabel is what TheDiscDB says a title is.
type TitleLabel struct {
	Type string `json:"type,omitempty"` // "MainMovie", "Extra", "Trailer"...
	Name string `json:"name,omitempty"` // e.g. "Alien Director's Cut"
}

// Part is one disc of a movie split across discs (decisions D74-D81): part
// Number of Of, in set Set.
type Part struct {
	Set    int64
	Number int
	Of     int
}

// MaxParts bounds a set's size: the largest real split known is two or
// three discs, and the number comes from the user.
const MaxParts = 9

// Validate checks a part as the user gave it: at least two parts, at most
// MaxParts, and a number among them.
func (p Part) Validate() error {
	if p.Of < 2 || p.Of > MaxParts {
		return fmt.Errorf("a set has 2 to %d parts, not %d", MaxParts, p.Of)
	}
	if p.Number < 1 || p.Number > p.Of {
		return fmt.Errorf("part %d isn't one of 1 to %d", p.Number, p.Of)
	}
	return nil
}
