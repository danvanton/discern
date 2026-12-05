package selector

import (
	"strings"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
)

// The clues for "one part of a split movie" (decision D75): a part number in
// the disc's name or label, and a main title of 40 minutes or more under 60%
// of the film's runtime. With the runtime known the title must be short;
// without it the name alone is enough.
func TestSuggestPart(t *testing.T) {
	main := func(name, volume string, length time.Duration) *makemkv.Disc {
		return &makemkv.Disc{Name: name, Volume: volume, Titles: []makemkv.Title{{Index: 4, Duration: length}}}
	}
	movie := func(title string, runtime int) *jobs.Movie { return &jobs.Movie{Title: title, Runtime: runtime} }
	killBill := 112*time.Minute + 43*time.Second
	wba := movie("Kill Bill: The Whole Bloody Affair", 247)
	for name, c := range map[string]struct {
		disc   *makemkv.Disc
		movie  *jobs.Movie
		ok     bool
		number int
		of     int
		whyHas string
	}{
		"Kill Bill disc 1":       {main("Kill Bill: The Whole Bloody Affair Disc 1", "THE_WHOLE_BLOODY_AFFAIR_UHD_D1", killBill), wba, true, 1, 2, "1:52:43 of the film's 4:07:00"},
		"the label only":         {main("", "THE_WHOLE_BLOODY_AFFAIR_UHD_D1", killBill), nil, true, 1, 2, "THE_WHOLE_BLOODY_AFFAIR_UHD_D1"},
		"of N":                   {main("Gone with the Wind - Disc 2 of 3", "", 90*time.Minute), movie("Gone with the Wind", 238), true, 2, 3, "Disc 2 of 3"},
		"part, length short":     {main("", "LAWRENCE_PART_1", 110*time.Minute), movie("Lawrence of Arabia", 228), true, 1, 2, "LAWRENCE_PART_1"},
		"the length only":        {main("Kill Bill", "", killBill), wba, true, 0, 2, "its main title"},
		"a full-length disc 1":   {main("Star Trek III Disc 1", "", 105*time.Minute), movie("Star Trek III", 105), false, 0, 0, ""},
		"an extras disc":         {main("Star Trek III Disc 2", "", 30*time.Minute), nil, false, 0, 0, ""},
		"UHD is not D1":          {main("", "STAR_TREK_III_TSFS_UHD", 105*time.Minute), nil, false, 0, 0, ""},
		"no part number above N": {main("Disc 3 of 2", "", 90*time.Minute), nil, false, 0, 0, ""},
		// Whole films called "Part 1": the word alone, with no runtime to
		// show the title is short, isn't a part.
		"Part 1, movie unknown": {main("", "HP7_PART_1", 146*time.Minute), nil, false, 0, 0, ""},
		"Part 1, its own title": {main("Harry Potter and the Deathly Hallows: Part 1", "", 146*time.Minute), movie("Harry Potter and the Deathly Hallows: Part 1", 146), false, 0, 0, ""},
		// A part number the film's own title carries isn't the disc's; the
		// length still says it is short.
		"in the title, short": {main("", "PART_1_THE_JOURNEY_PART_1", killBill), movie("Part 1: The Journey", 247), true, 0, 2, "its main title"},
	} {
		g, ok := SuggestPart(c.disc, []int{4}, c.movie)
		if ok != c.ok || g.Number != c.number || g.Of != c.of || !strings.Contains(g.Why, c.whyHas) {
			t.Errorf("%s: %+v, %v; want part %d of %d, %v, why with %q", name, g, ok, c.number, c.of, c.ok, c.whyHas)
		}
	}
	d := main("Kill Bill Disc 1", "", killBill)
	if _, ok := SuggestPart(d, []int{4, 5}, wba); ok {
		t.Error("two titles chosen suggested a part")
	}
	if _, ok := SuggestPart(nil, []int{4}, wba); ok {
		t.Error("no scan suggested a part")
	}
	// The label is disc data: the reason quotes at most 80 characters of it.
	long := main(strings.Repeat("x", 500)+" Disc 1", "", killBill)
	if g, ok := SuggestPart(long, []int{4}, nil); !ok || len([]rune(g.Why)) > 140 {
		t.Errorf("a long label: %v, reason of %d characters", ok, len([]rune(g.Why)))
	}
}

// A disc that looks like a part never auto-imports (decision D75), however
// sure TheDiscDB is.
func TestUnsureHoldsAPart(t *testing.T) {
	ix := sampleIndex(t)
	d := ownerScan(t, "scan-star-trek-iii-uhd.json")
	part := *d
	part.Name = "Star Trek III: The Search for Spock Disc 1"
	// As if TMDb's runtime were twice the disc's film.
	spock := &jobs.Movie{TMDbID: 157, Title: "Star Trek III: The Search for Spock", Year: 1984, Runtime: 250}
	in := Input{Disc: &part, Match: ix.Match(&part, nil), Indexed: true, Movie: spock}
	if why := Unsure(in, Decide(in)); !strings.Contains(why, "one part of a movie split across discs") {
		t.Errorf("a disc that looks like a part: %q", why)
	}
	spock.Runtime = 105 // the real one: the film is whole
	if why := Unsure(in, Decide(in)); why != "" {
		t.Errorf("the whole film with Disc 1 in its name: %q", why)
	}
}
