// Package tmdb is a small client for TMDb's movie search, used when Radarr
// isn't set up and the user has given a TMDb token (decision D98).
//
// The token is TMDb's API Read Access Token, sent only in the
// Authorization header, never in a URL (TMDb's older v3 api_key parameter
// would put it in every request line and log). Responses are untrusted:
// each is size-limited, and what is kept from it is checked.
package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/identify"
)

// DefaultBase is TMDb's API.
const DefaultBase = "https://api.themoviedb.org/3"

// imageBase is where TMDb serves pictures; the poster cache picks the size
// (decision D31).
const imageBase = "https://image.tmdb.org/t/p/original"

// Limits on what is read from TMDb.
const (
	maxBody    = 1 << 20 // bytes in one response
	maxResults = 20
	maxTitle   = 200 // characters
	timeout    = 15 * time.Second
)

// posterPath is what a poster's path may look like: "/abc123.jpg".
var posterPath = regexp.MustCompile(`^/[A-Za-z0-9_-]{1,100}\.(jpg|png)$`)

// Client asks TMDb.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// New returns a client for base (DefaultBase, or a test server) with token.
func New(base, token string) (*Client, error) {
	if token == "" {
		return nil, errors.New("TMDb needs a token")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("TMDb's address %q isn't an http(s) URL", base)
	}
	return &Client{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Timeout: timeout}}, nil
}

var _ identify.Search = (*Client)(nil)

// movie is what Discern reads of TMDb's movie.
type movie struct {
	ID          int    `json:"id"`
	Title       string `json:"title"`
	ReleaseDate string `json:"release_date"` // "1999-03-30", or ""
	Runtime     int    `json:"runtime"`      // minutes; only in the details
	PosterPath  string `json:"poster_path"`
}

// Search finds movies by name: TMDb's own search, best first.
func (c *Client) Search(ctx context.Context, term string) ([]identify.Found, error) {
	var page struct {
		Results []movie `json:"results"`
	}
	q := url.Values{"query": {term}, "include_adult": {"false"}}
	if err := c.get(ctx, "/search/movie", q, &page); err != nil {
		return nil, err
	}
	var out []identify.Found
	for _, m := range page.Results {
		if len(out) == maxResults {
			break
		}
		if f, ok := m.found(); ok {
			out = append(out, f)
		}
	}
	return out, nil
}

// ByTMDb looks one movie up, with its runtime.
func (c *Client) ByTMDb(ctx context.Context, tmdbID int) (*identify.Found, error) {
	if tmdbID <= 0 {
		return nil, fmt.Errorf("%d isn't a TMDb id", tmdbID)
	}
	var m movie
	if err := c.get(ctx, "/movie/"+strconv.Itoa(tmdbID), nil, &m); err != nil {
		return nil, err
	}
	f, ok := m.found()
	if !ok || f.TMDbID != tmdbID {
		return nil, fmt.Errorf("TMDb has no movie %d", tmdbID)
	}
	return &f, nil
}

// found checks a movie from TMDb and keeps what Discern uses. One with no
// id or title, or a title that isn't text, is dropped.
func (m movie) found() (identify.Found, bool) {
	title := strings.TrimSpace(m.Title)
	if m.ID <= 0 || title == "" || !utf8.ValidString(title) || utf8.RuneCountInString(title) > maxTitle {
		return identify.Found{}, false
	}
	f := identify.Found{TMDbID: m.ID, Title: title}
	if len(m.ReleaseDate) >= 4 {
		if y, err := strconv.Atoi(m.ReleaseDate[:4]); err == nil && y >= 1870 && y <= 2200 {
			f.Year = y
		}
	}
	if m.Runtime > 0 && m.Runtime <= 24*60 {
		f.Runtime = m.Runtime
	}
	if posterPath.MatchString(m.PosterPath) {
		f.Poster = imageBase + m.PosterPath
	}
	return f, true
}

// StatusError is TMDb answering with an error status.
type StatusError struct{ Code int }

func (e *StatusError) Error() string {
	switch e.Code {
	case http.StatusUnauthorized:
		return "TMDb refused the token (401): check DISCERN_TMDB_TOKEN is the API Read Access Token, not the v3 API key"
	case http.StatusNotFound:
		return "TMDb has no such movie (404)"
	case http.StatusTooManyRequests:
		return "TMDb is limiting requests (429): try again in a moment"
	}
	return fmt.Sprintf("TMDb answered %d", e.Code)
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// The URL holds no secret, so the error can say where it went.
		return fmt.Errorf("asking TMDb: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		return &StatusError{Code: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fmt.Errorf("reading TMDb's answer: %w", err)
	}
	if len(body) > maxBody {
		return fmt.Errorf("TMDb's answer is over %d bytes", maxBody)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("TMDb's answer doesn't parse: %w", err)
	}
	return nil
}
