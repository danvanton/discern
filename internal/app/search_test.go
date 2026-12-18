package app

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/danvanton/discern/internal/discdb"
)

func TestTheDiscDBFilmList(t *testing.T) {
	ix := &discdb.Index{Discs: []discdb.Disc{
		{Movie: discdb.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}},
		{Movie: discdb.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}}, // a second disc of it
		{Movie: discdb.Movie{TMDbID: 604, Title: "The Matrix Reloaded", Year: 2003}},
		{Movie: discdb.Movie{TMDbID: 152, Title: "Star Trek: The Motion Picture", Year: 1979}},
		{Movie: discdb.Movie{TMDbID: 0, Title: "The Matrix Bootleg"}}, // no id: not offered
		{Movie: discdb.Movie{TMDbID: 9, Title: "Amatrix"}},            // "matrix" isn't a word start here
	}}
	s := discdbSearch{index: func() *discdb.Index { return ix }}
	ctx := context.Background()
	names := func(term string) string {
		found, err := s.Search(ctx, term)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, f := range found {
			out = append(out, fmt.Sprintf("%s (%d) %d", f.Title, f.Year, f.TMDbID))
		}
		return strings.Join(out, "; ")
	}
	for term, want := range map[string]string{
		"matrix":         "The Matrix (1999) 603; The Matrix Reloaded (2003) 604",
		"MATRIX reload":  "The Matrix Reloaded (2003) 604",
		"reloaded the":   "The Matrix Reloaded (2003) 604",
		"star trek: the": "Star Trek: The Motion Picture (1979) 152",
		"the matrix":     "The Matrix (1999) 603; The Matrix Reloaded (2003) 604",
		"zzz":            "",
		"  !! ":          "",
	} {
		if got := names(term); got != want {
			t.Errorf("%q: got %q, want %q", term, got, want)
		}
	}
	m, err := s.ByTMDb(ctx, 152)
	if err != nil || m.Title != "Star Trek: The Motion Picture" || m.Poster != "" {
		t.Errorf("ByTMDb(152) = %+v, %v", m, err)
	}
	if _, err := s.ByTMDb(ctx, 1); err == nil || !strings.Contains(err.Error(), "type the title") {
		t.Errorf("ByTMDb(1) err = %v", err)
	}
	if _, err := s.ByTMDb(ctx, 0); err == nil {
		t.Error("id 0 was found")
	}

	// An exact title comes first, before titles sorting ahead of it.
	ix.Discs = append(ix.Discs, discdb.Disc{Movie: discdb.Movie{TMDbID: 11, Title: "Alien Matrix", Year: 2010}})
	ix.Discs = append(ix.Discs, discdb.Disc{Movie: discdb.Movie{TMDbID: 12, Title: "Matrix", Year: 1993}})
	if got := names("matrix"); !strings.HasPrefix(got, "Matrix (1993)") {
		t.Errorf("exact title not first: %s", got)
	}

	// Results are bounded.
	ix.Discs = nil
	for i := 1; i <= 50; i++ {
		ix.Discs = append(ix.Discs, discdb.Disc{Movie: discdb.Movie{TMDbID: i, Title: fmt.Sprintf("Film %d", i)}})
	}
	if found, _ := s.Search(ctx, "film"); len(found) != maxDiscDBResults {
		t.Errorf("%d results", len(found))
	}

	none := discdbSearch{index: func() *discdb.Index { return nil }}
	// Without the index both calls say why, and what to do instead.
	if _, err := none.Search(ctx, "x"); err == nil || !strings.Contains(err.Error(), "DISCERN_DISCDB_URL is off") {
		t.Errorf("a search without an index: %v", err)
	}
	if _, err := none.ByTMDb(ctx, 152); err == nil || !strings.Contains(err.Error(), "isn't here") {
		t.Errorf("ByTMDb without an index: %v", err)
	}
}
