package web

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danvanton/discern/internal/app"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/selector"
	"github.com/danvanton/discern/internal/settings"
)

// The review page, where the user approves a disc (decisions D32-D34): the
// suggested title first, the others grouped by length, the movie found by
// name if it is wrong, and this disc's languages.

// review is what the review page shows beyond the job itself.
type review struct {
	Groups titleGroups
	Langs  langChoice
	Search *search   // results of a movie search, if one was made
	Pick   *pickView // a movie chosen on this page, not yet saved
	Movie  int       // the TMDb id the approve form sends
	// Typed is a movie typed in by title and year (decision D106), which
	// the approve form sends instead of an id; TypedForm is what was typed,
	// kept in the form even when it was refused. Offline is true when the
	// movie search is TheDiscDB's film list alone: the page then offers
	// typing one.
	Typed     *jobs.Movie
	TypedForm typedForm
	Offline   bool

	// Decision is the selector's; nil for a job selected before it was
	// saved.
	Decision *decisionView
	// DiscDBSays is the movie TheDiscDB names for the disc when it isn't
	// the job's movie (decision D47), offered as one tap.
	DiscDBSays *jobs.Movie
	// DiscDBAgrees is true when TheDiscDB names the job's movie.
	DiscDBAgrees bool
	// Part is the "Part _ of _" control (decision D75).
	Part partForm
	// Extras says what can be kept beside the film (decisions D121-D124).
	Extras extrasView
	// Target is where the rip will go once approved (decision D104), or
	// TargetProblem why no target can take it now.
	Target        jobs.Target
	TargetProblem string
}

// partForm is the review page's "Part _ of _" (decision D75): the job's part,
// or what the disc suggests, for the user to confirm, change or clear.
type partForm struct {
	On         bool // ticked: the disc is one part of the movie
	Number, Of int  // Number 0: unknown, the user fills it in
	Why        string
}

// partFormFor fills the control from j's part, or from the disc's clues
// (selector.SuggestPart) for movie m: the one picked on the page, or j's.
func partFormFor(j *jobs.Job, m *jobs.Movie) partForm {
	if j.Part != nil {
		return partForm{On: true, Number: j.Part.Number, Of: j.Part.Of}
	}
	if g, ok := selector.SuggestPart(j.Disc, j.Titles, m); ok {
		return partForm{On: true, Number: g.Number, Of: g.Of, Why: g.Why}
	}
	return partForm{Of: 2}
}

// titleRow is one title in the review page's list.
type titleRow struct {
	makemkv.Title
	Chosen bool
	Label  *jobs.TitleLabel // what TheDiscDB says it is, if it knows the disc

	// CanEdit is true for a title that may be the film: its row has a box
	// for the edition (decision D110), filled with Edition.
	CanEdit bool
	Edition string
	// For cuts shown side by side (decision D110): how much longer than the
	// shortest of them this one is, and whether its length is the nearest
	// to the film's listed runtime (decision D109).
	Longer  time.Duration
	Nearest bool

	// Extra is the row's "Keep as an extra"; nil for a title that can't be.
	Extra *extraPick
}

// EditionField is the name of the row's edition box in the form.
func (r titleRow) EditionField() string { return editionField(r.Index) }

// editionField names title idx's edition box: each title has its own, and
// only the chosen title's counts.
func editionField(idx int) string { return "edition_" + strconv.Itoa(idx) }

// decisionView is the selector's decision as the page shows it
// (decision D43): how sure it is, what would stop it acting alone, and
// what the evidence was.
type decisionView struct {
	Badge   string // e.g. "Check"
	Class   string // the badge's colour
	Summary string // the decisive reason, when nothing holds it
	Holds   []string
	Reasons []string
	// Auto is what auto-import made of the disc, when it is on or on
	// trial (decisions D60-D62).
	Auto string
	// Has says the import target already has the film (decision D105).
	Has string
}

func viewDecision(sel *jobs.Selection) *decisionView {
	if sel == nil {
		return nil
	}
	v := &decisionView{Holds: sel.Holds, Reasons: sel.Reasons, Has: sel.Has}
	switch sel.Confidence {
	case jobs.High:
		v.Badge, v.Class = "Known disc", "ok"
	case jobs.Medium:
		v.Badge, v.Class = "Likely", "busy"
	default:
		v.Badge, v.Class = "Check", "ask"
	}
	if len(sel.Holds) == 0 {
		v.Summary = sel.Reason
	}
	switch {
	case sel.Trial:
		v.Auto = "Trial: Discern would have ripped the ticked title on its own."
	case sel.Wait != "" && sel.Wait != sel.Has: // Has is shown on its own
		v.Auto = "Not ripped on its own: " + sel.Wait + "."
	}
	return v
}

// titleGroups is the disc's titles grouped against the chosen ones (D32).
type titleGroups struct {
	// Choice is true when Main holds cuts to choose one of, shown side by
	// side (decision D110).
	Choice bool
	Main   []titleRow // the chosen titles: the suggestion, until the user changes it
	Cuts   []titleRow // at least cutShare of the main length: maybe another cut
	Extras []titleRow // from clipLength up to that
	Clips  []titleRow // shorter than clipLength
}

const (
	cutShare   = 0.75
	clipLength = 2 * time.Minute
	// A cut is only said to be nearest the film's listed length when it is
	// this near: runtimes are whole minutes, and discs add logos.
	nearRuntime = 3 * time.Minute
)

// editions are the names the edition boxes suggest (decision D109); any
// other can be typed.
var editions = []string{
	"Theatrical Cut", "Director's Cut", "Extended Edition", "Extended Cut", "Unrated", "Uncut", "Ultimate Cut",
	"Final Cut", "Special Edition", "Collector's Edition", "Anniversary Edition", "Criterion Collection",
	"Remastered", "Redux", "Roadshow Version", "IMAX",
}

// groupTitles sorts the disc's titles into the review page's groups, each
// longest first. The chosen titles come first, with the cuts the user must
// choose between (decisions D49, D108). The main length is the longest of
// those, or the longest title's if there are none. m is the movie as the
// page shows it, nil if unknown: its runtime can hint at a cut.
func groupTitles(j *jobs.Job, m *jobs.Movie) titleGroups {
	var g titleGroups
	if j.Disc == nil {
		return g
	}
	var choices []int
	var labels map[int]jobs.TitleLabel
	var names map[int]string
	if j.Selection != nil {
		choices, labels, names = j.Selection.Choices, j.Selection.Labels, j.Selection.Editions
	}
	isMain := func(idx int) bool { return slices.Contains(j.Titles, idx) || slices.Contains(choices, idx) }
	var main time.Duration
	for _, t := range j.Disc.Titles {
		if isMain(t.Index) {
			main = max(main, t.Duration)
		}
	}
	if main == 0 {
		for _, t := range j.Disc.Titles {
			main = max(main, t.Duration)
		}
	}
	for _, t := range j.Disc.Titles {
		row := titleRow{Title: t, Chosen: slices.Contains(j.Titles, t.Index), Edition: names[t.Index]}
		if row.Chosen && j.Target != "" {
			// Approved before (a backup short of room): the user's answer,
			// even an empty one, over the suggestion.
			row.Edition = j.Edition
		}
		if l, ok := labels[t.Index]; ok {
			row.Label = &l
		}
		switch {
		case isMain(t.Index):
			row.CanEdit = true
			g.Main = append(g.Main, row)
		case float64(t.Duration) >= cutShare*float64(main) && !selector.OverDisc(t.SizeBytes): // a loop is no cut (D116)
			row.CanEdit = true
			g.Cuts = append(g.Cuts, row)
		case t.Duration >= clipLength:
			g.Extras = append(g.Extras, row)
		default:
			g.Clips = append(g.Clips, row)
		}
	}
	for _, rows := range [][]titleRow{g.Main, g.Cuts, g.Extras, g.Clips} {
		slices.SortStableFunc(rows, func(a, b titleRow) int { return cmp.Compare(b.Duration, a.Duration) })
	}
	if len(choices) > 1 {
		g.Choice = true
		compareCuts(g.Main, m)
	}
	return g
}

// compareCuts fills in how the cuts, longest first, differ in length, and
// which is nearest to the runtime of m. Nothing is said when two of them
// are as near as each other.
func compareCuts(cuts []titleRow, m *jobs.Movie) {
	shortest := cuts[len(cuts)-1].Duration
	for i := range cuts {
		cuts[i].Longer = cuts[i].Duration - shortest
	}
	if m == nil || m.Runtime == 0 {
		return
	}
	runtime := time.Duration(m.Runtime) * time.Minute
	off := func(r titleRow) time.Duration { return (r.Duration - runtime).Abs() }
	best := 0
	for i := range cuts {
		if off(cuts[i]) < off(cuts[best]) {
			best = i
		}
	}
	ties := 0
	for _, c := range cuts {
		if off(c) == off(cuts[best]) {
			ties++
		}
	}
	cuts[best].Nearest = ties == 1 && off(cuts[best]) <= nearRuntime
}

// setEditions fills the edition boxes as a refused approval, or a movie
// search (cuts.js), sent them.
func (g *titleGroups) setEditions(form url.Values) {
	for _, rows := range [][]titleRow{g.Main, g.Cuts} {
		for i := range rows {
			if f := rows[i].EditionField(); form.Has(f) {
				rows[i].Edition = form.Get(f)
			}
		}
	}
}

// strayEdition finds a cut that isn't the picked one but whose edition box
// was filled in or changed: the user meant that cut, or changed their mind.
// Ripping the picked one without asking could be the wrong film.
func strayEdition(j *jobs.Job, picked int, form url.Values) (int, bool) {
	g := groupTitles(j, nil)
	if !g.Choice {
		return 0, false
	}
	for _, row := range g.Main {
		v := strings.TrimSpace(form.Get(row.EditionField()))
		if row.Index != picked && v != "" && v != row.Edition {
			return row.Index, true
		}
	}
	return 0, false
}

// langChoice is the review page's language panel (D34): the Settings page's
// choice, summed up, and the disc's own languages to pick from.
type langChoice struct {
	Default    *settings.Languages // the Settings page's; nil is MakeMKV's default
	Unreadable bool                // the Settings page's choice can't be read
	On         bool                // the disc has (or the form sent) its own choice
	Audio      []langBox
	Subtitles  []langBox
	ForcedOnly bool
	Commentary bool
}

type langBox struct {
	lang.Language
	On bool // ticked to start with
}

// langChoiceFor offers the disc's languages that Discern can name and
// store: every title's, since the choice applies to whichever titles are
// ticked, with the chosen titles' languages first. They start ticked as the
// job's own choice has them, if it has one (a Retry, or a refused approval
// shown again), or else as the Settings page has them: audio in its order
// first, and with MakeMKV's default on, all the disc's audio.
func langChoiceFor(j *jobs.Job, def *settings.Languages) langChoice {
	c := langChoice{Default: def, On: j.Languages != nil}
	want := def
	if c.On {
		want = j.Languages
	}
	var audio, subs []string
	if j.Disc != nil {
		titles := slices.Clone(j.Disc.Titles)
		slices.SortStableFunc(titles, func(a, b makemkv.Title) int {
			return cmp.Compare(notChosen(j, a), notChosen(j, b))
		})
		for _, t := range titles {
			for _, s := range t.Streams {
				code := lang.Canonical(s.Lang)
				if !lang.Offered(code) {
					continue
				}
				switch s.Type {
				case "Audio":
					audio = appendNew(audio, code)
				case "Subtitles":
					subs = appendNew(subs, code)
				}
			}
		}
	}
	var wantAudio, wantSubs []string
	if want != nil {
		wantAudio, wantSubs = want.Audio, want.Subtitles
		c.ForcedOnly, c.Commentary = want.ForcedOnly, want.Commentary
	}
	slices.SortStableFunc(audio, func(a, b string) int { return cmp.Compare(rank(wantAudio, a), rank(wantAudio, b)) })
	for _, code := range audio {
		c.Audio = append(c.Audio, langBox{lang.Language{Code: code, Name: lang.Name(code)}, want == nil || slices.Contains(wantAudio, code)})
	}
	for _, code := range subs {
		c.Subtitles = append(c.Subtitles, langBox{lang.Language{Code: code, Name: lang.Name(code)}, slices.Contains(wantSubs, code)})
	}
	return c
}

// notChosen sorts the chosen titles before the others: 0 for chosen, 1 not.
func notChosen(j *jobs.Job, t makemkv.Title) int {
	if slices.Contains(j.Titles, t.Index) {
		return 0
	}
	return 1
}

// Summary says in one line what the Settings page keeps.
func (c langChoice) Summary() string {
	if c.Unreadable {
		return "The Settings page's languages can't be read: open Settings to fix them before ripping"
	}
	l := c.Default
	if l == nil {
		return "All tracks: MakeMKV's default selection"
	}
	s := "Audio " + names(l.Audio) + " · "
	if len(l.Subtitles) == 0 {
		s += "no subtitles"
	} else {
		s += "Subtitles " + names(l.Subtitles)
		if l.ForcedOnly {
			s += ", forced only"
		}
	}
	if l.Commentary {
		s += " · commentary kept"
	}
	return s
}

func names(codes []string) string {
	var out []string
	for _, c := range codes {
		if n := lang.Name(c); n != "" {
			out = append(out, n)
		} else {
			out = append(out, c)
		}
	}
	return strings.Join(out, ", ")
}

// rank is code's place in want, with codes not in it after all those that are.
func rank(want []string, code string) int {
	if i := slices.Index(want, code); i >= 0 {
		return i
	}
	return len(want)
}

func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// search is a movie search on the review page (D33).
type search struct {
	Query   string
	Results []pickView
	Err     string
}

// typedForm is the "Type its title and year" form as the user left it.
type typedForm struct{ Name, Year string }

// pickView is a movie the user can choose, with whether its poster is cached.
type pickView struct {
	jobs.Movie
	Poster bool
}

// discLanguages reads the review form's language panel. It returns nil
// unless "Choose languages for this disc" is ticked: the Settings page's
// choice then applies. Codes are taken as the page sent them; the app
// checks them before the rip.
func discLanguages(form url.Values) *lang.Choice {
	if form.Get("disc_langs") != "on" {
		return nil
	}
	return &lang.Choice{
		Audio:      form["disc_audio"],
		Subtitles:  form["disc_subtitles"],
		ForcedOnly: form.Get("disc_forced") == "on",
		Commentary: form.Get("disc_commentary") == "on",
	}
}

// postedTitles reads the titles ticked in the review form, skipping any
// that isn't a number (the approve handler refuses those).
func postedTitles(form url.Values) []int {
	var out []int
	for _, v := range form["title"] {
		if n, err := strconv.Atoi(v); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// reviewFor builds the review page's data. pick is a TMDb id chosen on the
// page (from a search result or typed), 0 if none; q is a search, "" if
// none. A failed lookup is reported on the page, never as a page error.
func (s *server) reviewFor(ctx context.Context, j *jobs.Job, pick int, q string, typed *jobs.Movie) (review, string) {
	st, err := s.b.Settings(ctx)
	rv := review{Decision: viewDecision(j.Selection), Langs: langChoiceFor(j, st.Languages)}
	rv.Offline = s.b.MovieSearch() == app.SearchDiscDB
	rv.Langs.Unreadable = err != nil
	if t, err := s.b.Target(ctx); err != nil {
		rv.TargetProblem = err.Error()
	} else {
		rv.Target = t
	}
	if j.Selection != nil && j.Selection.Movie != nil {
		if j.Movie != nil && j.Movie.TMDbID == j.Selection.Movie.TMDbID {
			rv.DiscDBAgrees = true
		} else {
			rv.DiscDBSays = j.Selection.Movie
		}
	}
	if j.Movie != nil {
		rv.Movie = j.Movie.TMDbID
	}
	var problem string
	if typed != nil {
		rv.Pick, rv.Typed, rv.Movie = &pickView{Movie: *typed}, typed, 0
	} else if pick > 0 && (j.Movie == nil || pick != j.Movie.TMDbID) {
		m, err := s.b.LookupMovie(ctx, pick)
		if err != nil {
			problem = "TMDb " + strconv.Itoa(pick) + " couldn't be looked up: " + err.Error()
		} else {
			_, _, has := s.b.Poster(m.TMDbID)
			rv.Pick, rv.Movie = &pickView{Movie: *m, Poster: has}, m.TMDbID
		}
	}
	// The part suggestion and the cuts' lengths are judged against the movie
	// the page will approve: one picked here, or the job's.
	movie := j.Movie
	if rv.Pick != nil {
		movie = &rv.Pick.Movie
	}
	rv.Part = partFormFor(j, movie)
	rv.Groups = groupTitles(j, movie)
	if rv.TargetProblem == "" { // else the page says that alone
		if err := s.b.ExtrasReady(rv.Target); err != nil {
			rv.Extras.Problem = err.Error()
		} else {
			rv.Extras = rv.Groups.offerExtras(j)
		}
	}
	if q = strings.TrimSpace(q); q != "" {
		rv.Search = &search{Query: q}
		found, err := s.b.SearchMovies(ctx, q)
		if err != nil {
			rv.Search.Err = err.Error()
		}
		for _, m := range found {
			_, _, has := s.b.Poster(m.TMDbID)
			rv.Search.Results = append(rv.Search.Results, pickView{Movie: m, Poster: has})
		}
	}
	return rv, problem
}
