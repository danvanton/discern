package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/danvanton/discern/internal/discdb"
	"github.com/danvanton/discern/internal/identify"
)

// The movie search (decision D98): Radarr's lookup when Radarr is set up,
// else TMDb's with a token, else TheDiscDB's film list alone.

// The movie searches, by the name the pages show.
const (
	SearchRadarr = "Radarr"
	SearchTMDb   = "TMDb"
	SearchDiscDB = "TheDiscDB" // offline, and only TheDiscDB's films
)

// UseSearch sets the movie search Discern uses, and its name.
func (a *App) UseSearch(s identify.Search, name string) { a.movies, a.searchSrc = s, name }

// MovieSearch names the movie search in use: SearchRadarr, SearchTMDb or
// SearchDiscDB.
func (a *App) MovieSearch() string { return a.searchSrc }

// discdbSearch finds films in TheDiscDB's index, offline: for a setup with
// neither Radarr nor a TMDb token (decision D98). It knows only the films
// TheDiscDB has discs of, and has no posters or runtimes.
type discdbSearch struct{ index func() *discdb.Index }

// maxDiscDBResults bounds a search of the film list.
const maxDiscDBResults = 20

// errNoFilmList is the search's answer before the index is there: it comes
// a few seconds after start, or never with DISCERN_DISCDB_URL=off and no
// saved copy. Typing the film in still works.
var errNoFilmList = errors.New("TheDiscDB's film list isn't here: it is downloaded a few seconds after start, unless DISCERN_DISCDB_URL is off. Type the film's title and year instead")

// Search lists the films whose titles have a word starting with each word
// of term, in any order: "matrix" and "the mat" both find The Matrix. A
// title equal to term comes first, then the rest by title.
func (s discdbSearch) Search(_ context.Context, term string) ([]identify.Found, error) {
	ix := s.index()
	if ix == nil {
		return nil, errNoFilmList
	}
	want := words(term)
	if len(want) == 0 {
		return nil, nil
	}
	seen := map[int]bool{}
	var out []identify.Found
	for _, d := range ix.Discs {
		m := d.Movie
		if m.TMDbID <= 0 || seen[m.TMDbID] || !hasEvery(words(m.Title), want) {
			continue
		}
		seen[m.TMDbID] = true
		out = append(out, identify.Found{TMDbID: m.TMDbID, Title: m.Title, Year: m.Year})
	}
	exact := strings.Join(want, " ")
	sort.SliceStable(out, func(i, j int) bool {
		ei, ej := strings.Join(words(out[i].Title), " ") == exact, strings.Join(words(out[j].Title), " ") == exact
		if ei != ej {
			return ei
		}
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].Year < out[j].Year
	})
	if len(out) > maxDiscDBResults {
		out = out[:maxDiscDBResults]
	}
	return out, nil
}

// ByTMDb finds a film of TheDiscDB's by its TMDb id.
func (s discdbSearch) ByTMDb(_ context.Context, tmdbID int) (*identify.Found, error) {
	ix := s.index()
	if ix == nil {
		return nil, errNoFilmList
	}
	for _, d := range ix.Discs {
		if d.Movie.TMDbID == tmdbID && tmdbID > 0 {
			return &identify.Found{TMDbID: tmdbID, Title: d.Movie.Title, Year: d.Movie.Year}, nil
		}
	}
	return nil, fmt.Errorf("TheDiscDB has no film with TMDb id %d: without Radarr or a TMDb token, type the title and year instead", tmdbID)
}

// words lowercases s and splits it into runs of letters and digits.
func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// hasEvery reports whether each wanted word starts some word of title.
func hasEvery(title, want []string) bool {
	for _, w := range want {
		ok := false
		for _, t := range title {
			if strings.HasPrefix(t, w) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}
