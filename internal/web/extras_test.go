package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
)

// extrasBackend's job 1 has a film, a Play All of two named featurettes, a
// second cut, a named cut-length documentary, and a clip nobody names.
func extrasBackend() *fakeBackend {
	b := newBackend()
	t := func(n, minutes int, segs string) makemkv.Title {
		return makemkv.Title{Index: n, Duration: time.Duration(minutes) * time.Minute, SizeBytes: int64(minutes) * 100e6,
			SourceFile: "00800.mpls", SegmentMap: segs}
	}
	j := b.jobs[1]
	j.Disc = &makemkv.Disc{Volume: "SAMPLE", Titles: []makemkv.Title{
		t(0, 118, "1"), t(1, 30, "10,11"), t(2, 20, "10"), t(3, 10, "11"), t(4, 115, "2"), t(5, 110, "3"), t(6, 1, "4"),
	}}
	j.Selection = &jobs.Selection{Confidence: "high", Labels: map[int]jobs.TitleLabel{
		0: {Type: "MainMovie", Name: "The Matrix"}, 1: {Type: "Extra", Name: "All <Featurettes>"},
		2: {Type: "Featurette", Name: "Featurette"}, 3: {Type: "Featurette", Name: "Featurette"},
		5: {Type: "Extra", Name: "The Matrix Revisited"},
	}}
	return b
}

func extrasOf(g titleGroups) map[int]*extraPick {
	out := map[int]*extraPick{}
	for _, group := range [][]titleRow{g.Main, g.Cuts, g.Extras, g.Clips} {
		for _, r := range group {
			if r.Extra != nil {
				out[r.Index] = r.Extra
			}
		}
	}
	return out
}

// Which titles can be kept, with TheDiscDB's names and kinds; nothing is
// ticked (decisions D123, D124).
func TestOfferExtras(t *testing.T) {
	j := extrasBackend().jobs[1]
	g := groupTitles(j, j.Movie)
	v := g.offerExtras(j)
	x := extrasOf(g)
	if x[0] != nil || x[4] != nil {
		t.Error("the film, or what may be another cut of it, is offered as an extra")
	}
	for n, want := range map[int]extraPick{
		1: {Title: 1, Name: "All <Featurettes>", Kind: jobs.OtherExtras, Repeat: "Plays titles 2 and 3 together"},
		2: {Title: 2, Name: "Featurette", Kind: jobs.Featurettes, Named: true},
		3: {Title: 3, Name: "Featurette (2)", Kind: jobs.Featurettes, Named: true},
		5: {Title: 5, Name: "The Matrix Revisited", Kind: jobs.OtherExtras, Named: true},
		6: {Title: 6, Kind: jobs.OtherExtras},
	} {
		if x[n] == nil || *x[n] != want {
			t.Errorf("title %d: %+v, want %+v", n, x[n], want)
		}
	}
	if v.Named != 3 || v.Bytes != 140*100e6 {
		t.Errorf("Tick all has %d extras of %d bytes", v.Named, v.Bytes)
	}

	// A job approved before, back for a choice, has its extras as they were.
	j.Extras = []jobs.Extra{{Title: 6, Name: "Easter Egg", Kind: jobs.Scenes}}
	g = groupTitles(j, j.Movie)
	g.offerExtras(j)
	if got := extrasOf(g)[6]; !got.On || got.Name != "Easter Egg" || got.Kind != jobs.Scenes {
		t.Errorf("approved before: %+v", got)
	}

	// A loop isn't offered (decision D116).
	j.Disc.Titles[6].SizeBytes = 400e9
	g = groupTitles(j, j.Movie)
	g.offerExtras(j)
	if extrasOf(g)[6] != nil {
		t.Error("a title over any disc's size is offered")
	}
}

func TestReviewPageOffersExtras(t *testing.T) {
	b := extrasBackend()
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1")
	for _, want := range []string{
		`name="extra" value="2" data-named`, `name="extra" value="1">`, `value="All &lt;Featurettes&gt;"`,
		`name="extra_name_3"`, `value="Featurette (2)"`, `<option selected>Featurettes</option>`,
		"Plays titles 2 and 3 together", "TheDiscDB names 3 extras on this disc", "data-tick-extras hidden", "/static/extras.js",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page is missing %q", want)
		}
	}
	if strings.Contains(body, `data-named checked`) || strings.Contains(body, `value="2" checked`) {
		t.Error("an extra is ticked beforehand")
	}

	b.extrasErr = errors.New("Discern can't see Radarr's library folder")
	_, body = get(t, srv, "/jobs/1")
	if strings.Contains(body, `name="extra"`) || !strings.Contains(body, "Extras can't be kept: Discern can&#39;t see Radarr&#39;s library folder.") {
		t.Error("without a way to keep them, the page should say why and offer none")
	}
}

func TestApproveSendsTheExtras(t *testing.T) {
	b := extrasBackend()
	srv := newServer(t, b)
	form := url.Values{"title": {"0"}, "tmdb_id": {"603"}, "extra": {"2", "6", "0"},
		"extra_name_2": {"Featurette"}, "extra_kind_2": {"Featurettes"},
		"extra_name_6": {"Easter Egg"}, "extra_kind_6": {"Scenes"},
		"extra_name_3": {"not ticked"}, "extra_kind_3": {"Featurettes"}}
	if resp, body := do(t, srv, "POST", "/jobs/1/approve", form, true, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("%d: %s", resp.StatusCode, body)
	}
	want := []jobs.Extra{{Title: 2, Name: "Featurette", Kind: jobs.Featurettes}, {Title: 6, Name: "Easter Egg", Kind: jobs.Scenes}}
	if !slices.Equal(b.extras, want) {
		t.Errorf("approved %+v, want %+v (the film isn't its own extra)", b.extras, want)
	}

	// A refused approval, and a movie search, bring the form back as it was.
	b.failNext = errors.New("no room")
	_, body := do(t, srv, "POST", "/jobs/1/approve", form, true, nil)
	_, search := get(t, srv, "/jobs/1?"+form.Encode())
	for name, page := range map[string]string{"refused": body, "search": search} {
		if !strings.Contains(page, `name="extra" value="6" checked`) || !strings.Contains(page, `value="Easter Egg"`) || !strings.Contains(page, "<option selected>Scenes</option>") {
			t.Errorf("%s: the ticked extra is lost", name)
		}
		if !strings.Contains(page, `value="not ticked"`) || strings.Contains(page, `value="3" checked`) {
			t.Errorf("%s: the unticked title's name is lost, or it is ticked", name)
		}
	}
	b.failNext = nil
	form.Set("extra", "x")
	if resp, _ := do(t, srv, "POST", "/jobs/1/approve", form, true, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a title that is no number: %d", resp.StatusCode)
	}
}

// Extras can be ticked before a title is picked, and one stays offered when
// the title picked later makes it long enough to be another cut.
func TestTickedExtrasSurviveAMovieSearch(t *testing.T) {
	b := extrasBackend()
	b.jobs[1].Titles = nil // two cuts, say: nothing is picked yet
	srv := newServer(t, b)
	tick := url.Values{"extra": {"6"}, "extra_name_6": {"Easter Egg"}, "extra_kind_6": {"Scenes"}}
	if _, page := get(t, srv, "/jobs/1?"+tick.Encode()); !strings.Contains(page, `name="extra" value="6" checked`) || !strings.Contains(page, `value="Easter Egg"`) {
		t.Error("with no title picked, the ticked extra is lost")
	}

	// Title 1, half an hour, has no label now; next to title 5 cut to 35
	// minutes it could be a cut.
	d := b.jobs[1].Disc.Titles
	d[5].Duration = 35 * time.Minute
	delete(b.jobs[1].Selection.Labels, 1)
	form := url.Values{"title": {"5"}, "extra": {"1"}, "extra_name_1": {"Documentary"}, "extra_kind_1": {"Other"}}
	if _, page := get(t, srv, "/jobs/1?"+form.Encode()); !strings.Contains(page, `name="extra" value="1" checked`) || !strings.Contains(page, `value="Documentary"`) {
		t.Error("a ticked extra that could be a cut is lost")
	}
	form.Del("extra")
	if _, page := get(t, srv, "/jobs/1?"+form.Encode()); strings.Contains(page, `name="extra" value="1"`) {
		t.Error("unticked, a possible cut is offered as an extra")
	}
}

// Two long names that are the same get a number each, and the page is drawn.
func TestFreeNameOfLongNames(t *testing.T) {
	taken, seen := map[string]bool{}, map[string]bool{}
	for range 3 {
		seen[freeName(taken, strings.Repeat("映", 100), jobs.Trailers)] = true
	}
	if len(seen) != 3 {
		t.Errorf("%d names for 3 extras", len(seen))
	}
}

// The job page lists the extras and how each is going, and offers to stop
// them or to try the failed ones again.
func TestJobPageShowsTheExtras(t *testing.T) {
	b := extrasBackend()
	j := b.jobs[1]
	j.State, j.Target = jobs.RippingExtras, jobs.TargetRadarr
	j.Extras = []jobs.Extra{
		{Title: 1, Name: "Play <All>", Kind: jobs.OtherExtras, Result: jobs.ExtraThere},
		{Title: 2, Name: "Featurette", Kind: jobs.Featurettes},
		{Title: 3, Name: "Another", Kind: jobs.Featurettes},
	}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1")
	for _, want := range []string{
		"Play &lt;All&gt;", `<span class="extra-state off">already in the film&#39;s folder, left as it is</span>`,
		`<span class="extra-state busy">ripping</span>`, `<span class="extra-state off">waiting</span>`,
		"In Radarr, ripping extra 2 of 3", "Stop the extras", `<li class="now"><span>Extras</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("while ripping them, the page is missing %q", want)
		}
	}
	if strings.Contains(body, "Try the failed extras again") || strings.Contains(body, "Cancel job") {
		t.Error("the page offers a retry, or to cancel a job whose film is in")
	}

	j.State = jobs.Done
	j.Extras[1].Result, j.Extras[2].Result, j.Extras[2].Why = jobs.ExtraKept, jobs.ExtraFailed, "read <error>"
	_, body = get(t, srv, "/jobs/1")
	for _, want := range []string{"In Radarr, 1 extra failed", "failed: read &lt;error&gt;", "Try the failed extras again"} {
		if !strings.Contains(body, want) {
			t.Errorf("done, the page is missing %q", want)
		}
	}
	if resp, _ := do(t, srv, "POST", "/jobs/1/retry-extras", nil, true, nil); resp.StatusCode != http.StatusSeeOther || b.retriedExtras != 1 {
		t.Errorf("retry: %d, job %d", resp.StatusCode, b.retriedExtras)
	}

	for tray, want := range map[drive.State]bool{drive.DiscOK: true, drive.NoDisc: false, drive.TrayOpen: false} {
		if canRetryExtras(j, tray) != want {
			t.Errorf("a retry with the drive %s: %v", tray, !want)
		}
	}
	j.Extras = nil
	if _, body := get(t, srv, "/jobs/1"); strings.Contains(body, ">Extras<") {
		t.Error("a job without extras shows an Extras step or list")
	}
}
