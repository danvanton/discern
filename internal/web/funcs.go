package web

import (
	"fmt"
	"html/template"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/format"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
)

// funcs are the helpers templates can call. Each one formats; none decides.
var funcs = template.FuncMap{
	"clock": format.Clock,
	// The names the edition boxes suggest.
	"editions": func() []string { return editions },
	"has":      slices.Contains[[]string, string],
	// The kinds of extra, and whether a job is ripping its extras.
	"extraKinds": jobs.ExtraKinds,
	"onExtras":   func(s jobs.State) bool { return s == jobs.RippingExtras },
	"bytes":      format.Bytes,
	"pct":        func(p float64) int { return int(p*100 + 0.5) },
	"arc":        discArc,
	"ago":        ago,
	"when":       func(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") },
	"date":       func(t time.Time) string { return t.Local().Format("2 Jan 2006") },
	"label":      stateLabel,
	"kind":       stateKind,

	// The selector's reasons, and TheDiscDB's classes (decision D43).
	"sentence":  sentence,
	"className": className,

	"chosen": func(j *jobs.Job, idx int) bool {
		return slices.Contains(j.Titles, idx)
	},
	"video": func(t makemkv.Title) string {
		for _, s := range t.Streams {
			if s.Type == "Video" {
				return strings.TrimSpace(s.Codec + " " + s.VideoSize)
			}
		}
		return ""
	},
	"audio": func(t makemkv.Title) string {
		// By name, each language once: a scan says "deu" or "fra" where the
		// Settings page says German or French. A code Discern can't name is
		// shown as it is.
		var langs []string
		for _, s := range t.Streams {
			code := lang.Canonical(s.Lang)
			if s.Type != "Audio" || lang.None(code) {
				continue
			}
			name := lang.Name(code)
			if name == "" {
				name = code
			}
			if !slices.Contains(langs, name) {
				langs = append(langs, name)
			}
		}
		return strings.Join(langs, ", ")
	},
	"discName": func(j *jobs.Job) string {
		if j.Disc == nil {
			return "scanning…"
		}
		if j.Disc.Name != "" {
			return j.Disc.Name
		}
		return j.Disc.Volume
	},
	"movieName": func(m *jobs.Movie) string {
		if m == nil {
			return "unknown"
		}
		return m.Name()
	},
	"waiting": func(s jobs.State) bool { return s == jobs.NeedsYou },
	"failed":  func(s jobs.State) bool { return s == jobs.Failed },
	"cancellable": func(s jobs.State) bool {
		return jobs.CanMove(s, jobs.Cancelled) && s != jobs.Failed
	},
	// copying: a step that writes the movie, with a progress bar and
	// speeds: a rip, or a backup and its remux (decision D65), or a set's
	// join. remuxing: an mkvmerge step, which doesn't read the disc, so it
	// has no drive speeds.
	"copying":   copying,
	"remuxing":  func(s jobs.State) bool { return s == jobs.Remuxing || s == jobs.Joining },
	"remuxable": remuxable,
	// live: the page refreshes while the job moves. A join holds no drive
	// but moves.
	"live":      func(s jobs.State) bool { return (s.Active() && s != jobs.NeedsYou) || s == jobs.Joining },
	"name":      jobName,
	"explain":   explain,
	"doing":     doing,
	"tray":      trayLabel,
	"driveName": driveName,
	"minutes":   format.Minutes,
	"elapsed":   format.Elapsed,
	// left words an estimate: "about 25 min", or "under a minute" (never
	// "about under a minute").
	"left": func(d time.Duration) string {
		if d < time.Minute {
			return format.Minutes(d)
		}
		return "about " + format.Minutes(d)
	},
	"rate": format.Rate,
	// res names a title's picture: "4K", "1080p", "720p" or "DVD".
	"res": func(t makemkv.Title) string {
		r, ok := t.Resolution()
		if !ok {
			return ""
		}
		return resolutionNames[r]
	},
	"initial": func(j *jobs.Job) string {
		for _, r := range jobName(j) {
			return strings.ToUpper(string(r))
		}
		return "?"
	},
}

// jobName is how a job is called on every page (decision D22: no job
// numbers): its movie, or the disc's name until the movie is known.
func jobName(j *jobs.Job) string {
	if j.Movie != nil && j.Movie.Title != "" {
		return j.Movie.Title
	}
	if j.Disc != nil {
		if j.Disc.Name != "" {
			return j.Disc.Name
		}
		if j.Disc.Volume != "" {
			return j.Disc.Volume
		}
	}
	return "New disc"
}

// doing says in words what a job is doing, or how it ended.
func doing(j *jobs.Job) string {
	switch j.State {
	case jobs.Detected, jobs.Scanning:
		return "Reading the disc"
	case jobs.Identifying, jobs.Selecting:
		return "Working out the movie"
	case jobs.NeedsYou:
		return "Needs you: check and approve"
	case jobs.Ripping:
		return fmt.Sprintf("Ripping %d%%", int(j.Progress*100+0.5))
	case jobs.Stalled:
		return "The rip stalled: switching to backup + remux"
	case jobs.BackingUp:
		return fmt.Sprintf("Backing up the disc %d%%", int(j.Progress*100+0.5))
	case jobs.Remuxing:
		return fmt.Sprintf("Remuxing %d%%", int(j.Progress*100+0.5))
	case jobs.Verifying:
		return "Checking the rip"
	case jobs.WaitingForSet:
		if j.Part != nil {
			return fmt.Sprintf("Part %d of %d: waiting for the other discs", j.Part.Number, j.Part.Of)
		}
		return "Waiting for the other discs"
	case jobs.Joining:
		return fmt.Sprintf("Joining the discs %d%%", int(j.Progress*100+0.5))
	case jobs.Importing:
		if j.Target == jobs.TargetLibrary {
			return "Moving into the library"
		}
		return "Importing to Radarr"
	case jobs.RippingExtras, jobs.Done:
		if j.Target == jobs.TargetLibrary {
			return "In the library" + extrasDoing(j)
		}
		return "In Radarr" + extrasDoing(j)
	case jobs.Failed:
		return "Failed"
	case jobs.Cancelled:
		return "Cancelled"
	}
	return stateLabel(j.State)
}

// importStep names the job's import step by its target (decision D104):
// a job takes its target when it is approved, so before that it is plain.
func importStep(t jobs.Target) string {
	switch t {
	case jobs.TargetLibrary:
		return "Move into the library"
	case jobs.TargetRadarr:
		return "Import to Radarr"
	}
	return "Import"
}

// trayLabel says what an idle drive's tray is doing.
func trayLabel(s drive.State) string {
	switch s {
	case drive.NoDisc:
		return "Empty"
	case drive.TrayOpen:
		return "Tray open"
	case drive.NotReady:
		return "Disc loading"
	case drive.DiscOK:
		return "Disc in, not started"
	}
	return "Waiting for a disc"
}

func stateLabel(s jobs.State) string {
	switch s {
	case jobs.NeedsYou:
		return "Needs you"
	case jobs.Detected:
		return "Disc found"
	case jobs.BackingUp:
		return "Backing up"
	}
	return strings.ToUpper(string(s)[:1]) + strings.ReplaceAll(string(s)[1:], "_", " ")
}

// copying reports whether s is a step that writes the movie, timed with a
// progress bar: a rip, a backup and its remux, a set's join, or the extras.
func copying(s jobs.State) bool {
	return s == jobs.Ripping || s == jobs.BackingUp || s == jobs.Remuxing || s == jobs.Joining || s == jobs.RippingExtras
}

// remuxable reports whether j's disc can take the Backup + remux route: its
// titles come from Blu-ray playlists, which mkvmerge can remux (a DVD's
// don't). Whether mkvmerge is installed, and the space, are checked when
// the route starts.
func remuxable(j *jobs.Job) bool {
	if j == nil || j.Disc == nil {
		return false
	}
	for _, t := range j.Disc.Titles {
		if t.BluRaySource() {
			return true
		}
	}
	return false
}

// stateKind is the CSS class that colours a state.
func stateKind(s jobs.State) string {
	switch s {
	case jobs.Done:
		return "ok"
	case jobs.Failed:
		return "bad"
	case jobs.NeedsYou:
		return "ask"
	case jobs.Cancelled:
		return "off"
	}
	return "busy"
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return t.Local().Format("2 Jan 2006")
}

// sentence starts s with a capital and ends it with a full stop: the
// selector's reasons are clauses ("title 29 (1:45:14) is ...").
func sentence(s string) string {
	if s == "" {
		return s
	}
	r, n := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(r)) + s[n:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// className turns TheDiscDB's class into words: "DeletedScene" is
// "Deleted scene", "MainMovie" "Main movie".
func className(c string) string {
	var b strings.Builder
	for i, r := range c {
		if i > 0 && unicode.IsUpper(r) {
			b.WriteByte(' ')
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// discRadius is the radius of the drawn disc's outer ring in its 200 by 200
// picture (decision D90), and discArc the stroke-dasharray that draws the
// share done along that ring: an SVG attribute, which the strict
// Content-Security-Policy allows where an inline style is refused.
const discRadius = 94

func discArc(done float64) string {
	done = max(0, min(done, 1))
	ring := 2 * math.Pi * discRadius
	return fmt.Sprintf("%.1f %.1f", ring*done, ring)
}
