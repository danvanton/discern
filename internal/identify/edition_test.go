package identify

import "testing"

func TestEditionIn(t *testing.T) {
	for _, c := range []struct{ name, title, want string }{
		{"Alien (Director's Cut)", "Alien", "Director's Cut"},
		{"Alien - Theatrical Version", "Alien", "Theatrical Version"},
		{"Director’s Cut", "Alien", "Director's Cut"},
		{"Blade Runner: The Final Cut", "Blade Runner", "Final Cut"},
		{"BLADE RUNNER [ Extended  Edition ]", "Blade Runner", "Extended Edition"},
		{"The Fellowship of the Ring (Extended Edition)", "The Lord of the Rings: The Fellowship of the Ring", "Extended Edition"},
		{"Unrated Director's Cut", "Taken", "Unrated Director's Cut"},
		// A short title is only taken out as a whole word.
		{"It (Theatrical Edition)", "It", "Theatrical Edition"},
		{"Remastered", "Red", "Remastered"},
		{"Amélie (Extended Cut)", "Amélie", "Extended Cut"},
		{"éIt Uncut", "It", "éIt Uncut"},
		{"1979 Theatrical Release", "9", "1979 Theatrical Release"},
		{"That Thing You Do! (Extended Version)", "That Thing You Do!", "Extended Version"},
		// Plex's own form.
		{"Watchmen (2009).4k {edition-Ultimate Cut}", "Watchmen", "Ultimate Cut"},
		{"Evil Dead (2013) 4K {Edition-Unrated Cut}", "Evil Dead", "Unrated Cut"},
		// The part of a split film isn't the edition; a cut's number is.
		{"The Two Towers Special Extended Edition Part 1", "The Two Towers", "Special Extended Edition"},
		{"The Two Towers Special Extended Edition Part Two", "The Two Towers", "Special Extended Edition"},
		{"Alexander Revisited: The Final Cut - Part II", "Alexander Revisited", "Final Cut"},
		{"Stripes (Unrated Cut 2)", "Stripes", "Unrated Cut 2"},
		// No edition: the film's own title, or a name that says something else.
		{"The Final Cut", "The Final Cut", ""},
		{"Uncut Gems", "Uncut Gems", ""},
		{"Star Trek II: The Wrath of Khan", "Star Trek II: The Wrath of Khan", ""},
		{"A Grand Day Out", "A Close Shave", ""},
		{"Executive meeting", "", ""}, // "cut" inside a word
		{"", "Alien", ""},
		{"Alien", "", ""},
		{"$1 (Uncut)", "$1", "Uncut"},
	} {
		if got := EditionIn(c.name, c.title); got != c.want {
			t.Errorf("EditionIn(%q, %q) = %q; want %q", c.name, c.title, got, c.want)
		}
	}
}
