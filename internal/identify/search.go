package identify

import "context"

// Found is a movie a search found.
type Found struct {
	TMDbID  int
	Title   string
	Year    int
	Runtime int    // minutes, 0 when unknown
	Poster  string // the poster's address on TMDb's image server, "" when none
}

// Search is a movie search: Radarr's lookup, TMDb's own search, or
// TheDiscDB's film list (decision D98). Discern uses one, chosen at start.
type Search interface {
	// Search finds movies by name, best first.
	Search(ctx context.Context, term string) ([]Found, error)
	// ByTMDb looks one movie up by its TMDb id.
	ByTMDb(ctx context.Context, tmdbID int) (*Found, error)
}

// FromDisc works out which movie a disc holds from its two names, with s.
// It searches with MakeMKV's disc name first: that is the studio's full
// title from the disc's metadata ("Star Trek II: The Wrath of Khan"). The
// volume label is often abbreviated (STAR_TREK_II_TWOK finds nothing) and is
// searched only when the name finds no movie.
//
// A result counts only if its title shares a meaningful word with the term
// searched (TitleFits), so a fuzzy top hit doesn't become the movie. A year
// in either label picks among results; otherwise the first that fits wins.
//
// It returns nil, not an error, when the labels say nothing about the movie
// (generic labels such as DVD_VIDEO, bonus names such as "Special Features")
// or nothing fits: the user then picks the movie. A raw label is never
// searched, since a generic one would match a random film. A failed search
// doesn't stop the other term from being tried; its error is returned only
// if nothing fits.
func FromDisc(ctx context.Context, s Search, discName, volume string) (*Found, error) {
	name, vol := Parse(discName), Parse(volume)
	year := name.Year
	if year == 0 {
		year = vol.Year
	}
	terms := []string{name.Term}
	if vol.Term != name.Term {
		terms = append(terms, vol.Term)
	}
	var failed error
	for _, term := range terms {
		if term == "" {
			continue
		}
		results, err := s.Search(ctx, term)
		if err != nil {
			if failed == nil {
				failed = err
			}
			continue
		}
		if m := Pick(results, term, year); m != nil {
			return m, nil
		}
	}
	return nil, failed
}

// Pick takes the first result with a TMDb id whose title fits term, or the
// first such result from year when there is one.
func Pick(results []Found, term string, year int) *Found {
	pick := -1
	for i, m := range results {
		if m.TMDbID <= 0 || !TitleFits(term, m.Title) {
			continue
		}
		if pick < 0 {
			pick = i
		}
		if year != 0 && m.Year == year {
			pick = i
			break
		}
	}
	if pick < 0 {
		return nil
	}
	m := results[pick]
	return &m
}
