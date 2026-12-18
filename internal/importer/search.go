package importer

import (
	"context"

	"github.com/danvanton/discern/internal/identify"
	"github.com/danvanton/discern/internal/radarr"
)

// RadarrSearch is Radarr's movie lookup as an identify.Search: Radarr asks
// TMDb, so a Radarr user needs no TMDb token (decision D98).
type RadarrSearch struct{ Client *radarr.Client }

func (s RadarrSearch) Search(ctx context.Context, term string) ([]identify.Found, error) {
	results, err := s.Client.Lookup(ctx, term)
	if err != nil {
		return nil, err
	}
	out := make([]identify.Found, 0, len(results))
	for i := range results {
		out = append(out, found(&results[i]))
	}
	return out, nil
}

func (s RadarrSearch) ByTMDb(ctx context.Context, tmdbID int) (*identify.Found, error) {
	m, err := s.Client.LookupTMDb(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	f := found(m)
	return &f, nil
}

func found(m *radarr.Movie) identify.Found {
	return identify.Found{TMDbID: m.TMDbID, Title: m.Title, Year: m.Year, Runtime: m.Minutes(), Poster: m.PosterURL()}
}
