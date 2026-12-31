package web

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/importer"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/selector"
)

// Extras on the review page and the job page (decisions D121-D126).

// extraPick is a title's "Keep as an extra" on the review page.
type extraPick struct {
	Title int
	On    bool
	Name  string // TheDiscDB's, or as the user typed it
	Kind  jobs.ExtraKind
	// Repeat says what other title holds the same video, if one does
	// (selector.ExtraRepeats); Named is ticked by "Tick all", which leaves
	// the repeats out (decision D124).
	Repeat string
	Named  bool
}

// The names of the title's fields in the form: each title has its own.
func (x extraPick) NameField() string { return "extra_name_" + strconv.Itoa(x.Title) }
func (x extraPick) KindField() string { return "extra_kind_" + strconv.Itoa(x.Title) }

// extrasView is what the review page says about the disc's extras.
type extrasView struct {
	Problem string // why none can be kept; "" when they can
	Named   int    // how many titles "Tick all" ticks, and their size
	Bytes   int64
}

// offerExtras adds "Keep as an extra" to the titles that can be one, and
// returns how many "Tick all" would tick. Any title that isn't the film can
// be, except a loop (decision D116); of those nearly as long as the film,
// only one TheDiscDB says is an extra: the others may be another cut, and
// one cut is kept per film (decision D113).
func (g *titleGroups) offerExtras(j *jobs.Job) extrasView {
	var rows []*titleRow
	for _, group := range [][]titleRow{g.Cuts, g.Extras, g.Clips} {
		for i := range group {
			r := &group[i]
			// One ticked already stays, though the title picked as the film
			// since then may make it look like a cut.
			ticked := slices.ContainsFunc(j.Extras, func(x jobs.Extra) bool { return x.Title == r.Index })
			if selector.OverDisc(r.SizeBytes) || (r.CanEdit && !isExtraLabel(r.Label) && !ticked) {
				continue
			}
			rows = append(rows, r)
		}
	}
	// By title number, so that numbered names ("Trailer (2)") follow the disc.
	slices.SortFunc(rows, func(a, b *titleRow) int { return a.Index - b.Index })

	named := map[int]bool{}
	var offered []makemkv.Title
	for _, r := range rows {
		offered = append(offered, r.Title)
		named[r.Index] = isExtraLabel(r.Label) && r.Label.Name != ""
	}
	var film *makemkv.Title
	if len(g.Main) > 0 {
		film = &g.Main[0].Title
	}
	repeats := selector.ExtraRepeats(film, offered, named)

	var v extrasView
	taken := map[string]bool{}
	for _, r := range rows {
		x := &extraPick{Title: r.Index, Kind: jobs.OtherExtras, Repeat: repeats[r.Index]}
		if named[r.Index] {
			x.Kind = jobs.KindOfLabel(r.Label.Type)
			x.Name = freeName(taken, r.Label.Name, x.Kind)
			if x.Repeat == "" {
				x.Named = true
				v.Named++
				v.Bytes += r.SizeBytes
			}
		}
		for _, was := range j.Extras { // approved before, or ticked on the page
			if was.Title == r.Index {
				x.On, x.Name, x.Kind = true, was.Name, was.Kind
			}
		}
		r.Extra = x
	}
	return v
}

// isExtraLabel reports whether TheDiscDB says the title is something other
// than the film.
func isExtraLabel(l *jobs.TitleLabel) bool {
	return l != nil && l.Type != "" && l.Type != "MainMovie"
}

// freeName is name, with a number after it if another extra on the disc
// already takes its file: 198 of TheDiscDB's discs use a name twice.
func freeName(taken map[string]bool, name string, kind jobs.ExtraKind) string {
	try := name
	for n := 2; ; n++ {
		f, err := importer.ExtraFile(jobs.Extra{Name: try, Kind: kind})
		key := strings.ToLower(f)
		if err != nil || !taken[key] {
			taken[key] = true
			return try // one that can't be a file's name is the user's to change
		}
		try = importer.NumberedExtra(name, n)
	}
}

// setExtras fills in the extras as a refused approval, or a movie search
// (cuts.js), sent them.
func (g *titleGroups) setExtras(form url.Values) {
	ticked := form["extra"]
	for _, group := range [][]titleRow{g.Cuts, g.Extras, g.Clips} {
		for _, r := range group {
			if r.Extra == nil {
				continue
			}
			r.Extra.On = slices.Contains(ticked, strconv.Itoa(r.Index))
			if f := r.Extra.NameField(); form.Has(f) {
				r.Extra.Name = form.Get(f)
			}
			if k := jobs.ExtraKind(form.Get(r.Extra.KindField())); slices.Contains(jobs.ExtraKinds(), k) {
				r.Extra.Kind = k
			}
		}
	}
}

// postedExtras reads the ticked extras. The title picked as the film isn't
// one, whatever is ticked. The engine checks the rest.
func postedExtras(form url.Values, film []int) ([]jobs.Extra, error) {
	var out []jobs.Extra
	for _, v := range form["extra"] {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%q is not a title number", v)
		}
		if slices.Contains(film, n) {
			continue
		}
		x := extraPick{Title: n}
		out = append(out, jobs.Extra{Title: n, Name: form.Get(x.NameField()), Kind: jobs.ExtraKind(form.Get(x.KindField()))})
	}
	return out, nil
}

// extraLine is one of the job's extras on its page.
type extraLine struct {
	jobs.Extra
	State string // in words
	Class string // its colour: "ok", "bad", "busy" or "off"
}

// extraLines lists the job's extras with how each is going: they are ripped
// in order, so the first one waiting is the one being ripped.
func extraLines(j *jobs.Job) []extraLine {
	var out []extraLine
	busy := j.State == jobs.RippingExtras
	for _, x := range j.Extras {
		l := extraLine{Extra: x}
		switch x.Result {
		case jobs.ExtraKept:
			l.State, l.Class = "kept", "ok"
		case jobs.ExtraThere:
			l.State, l.Class = "already in the film's folder, left as it is", "off"
		case jobs.ExtraFailed:
			l.State, l.Class = "failed: "+x.Why, "bad"
		default:
			l.State, l.Class = "waiting", "off"
			if j.State != jobs.RippingExtras {
				l.State = "after the film"
			} else if busy {
				l.State, l.Class, busy = "ripping", "busy", false
			}
		}
		out = append(out, l)
	}
	return out
}

// canRetryExtras reports whether the job's failed extras can be tried again:
// while the disc may still be in the drive (decision D125).
func canRetryExtras(j *jobs.Job, tray drive.State) bool {
	return j.State == jobs.Done && j.FailedExtras() > 0 && tray != drive.NoDisc && tray != drive.TrayOpen
}

// extrasDoing says how a job's extras are going, or went, after where its
// film is; "" when there is nothing to say.
func extrasDoing(j *jobs.Job) string {
	switch failed := j.FailedExtras(); {
	case j.State == jobs.RippingExtras:
		n := 1
		for _, x := range j.Extras {
			if x.Result != jobs.ExtraWaiting {
				n++
			}
		}
		return fmt.Sprintf(", ripping extra %d of %d", min(n, len(j.Extras)), len(j.Extras))
	case failed == 1:
		return ", 1 extra failed"
	case failed > 1:
		return fmt.Sprintf(", %d extras failed", failed)
	}
	return ""
}
