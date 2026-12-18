package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danvanton/discern/internal/poster"
)

const token = "eyJ.test-token.sig"

// fakeTMDb answers like TMDb's search and details, and records every
// request line so the test can check the token never appears in one.
func fakeTMDb(t *testing.T, search, details any) (*httptest.Server, *[]string) {
	t.Helper()
	var lines []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lines = append(lines, r.URL.String())
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/3/search/movie":
			json.NewEncoder(w).Encode(search)
		case strings.HasPrefix(r.URL.Path, "/3/movie/603"):
			json.NewEncoder(w).Encode(details)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &lines
}

func TestSearchAndDetails(t *testing.T) {
	search := map[string]any{"results": []map[string]any{
		{"id": 603, "title": "The Matrix", "release_date": "1999-03-30", "poster_path": "/f89U3ADr1oiB1s9GkdPOEpXUk5H.jpg"},
		{"id": 0, "title": "no id"},
		{"id": 5, "title": "   "},
		{"id": 6, "title": "Bad poster", "poster_path": "/../../etc/passwd"},
		{"id": 7, "title": "No date", "release_date": ""},
	}}
	details := map[string]any{"id": 603, "title": "The Matrix", "release_date": "1999-03-30", "runtime": 136, "poster_path": "/f89U3ADr1oiB1s9GkdPOEpXUk5H.jpg"}
	srv, lines := fakeTMDb(t, search, details)
	c, err := New(srv.URL+"/3", token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	found, err := c.Search(ctx, "the matrix")
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 3 || found[0].TMDbID != 603 || found[0].Year != 1999 || found[1].Poster != "" || found[2].Year != 0 {
		t.Fatalf("found %+v", found)
	}
	// The poster's address is one the poster cache accepts.
	if _, err := poster.Sized(found[0].Poster); err != nil {
		t.Errorf("poster %q: %v", found[0].Poster, err)
	}
	m, err := c.ByTMDb(ctx, 603)
	if err != nil || m.Runtime != 136 || m.Title != "The Matrix" {
		t.Fatalf("details %+v, %v", m, err)
	}
	if _, err := c.ByTMDb(ctx, 999); err == nil {
		t.Error("an unknown id was found")
	}
	for _, l := range *lines {
		if strings.Contains(l, token) || strings.Contains(l, "api_key") {
			t.Errorf("the token went into a URL: %s", l)
		}
	}
}

func TestErrorsNameTheProblem(t *testing.T) {
	srv, _ := fakeTMDb(t, nil, nil)
	c, _ := New(srv.URL+"/3", "wrong")
	_, err := c.Search(context.Background(), "x")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 401 || !strings.Contains(err.Error(), "Read Access Token") {
		t.Errorf("err = %v", err)
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Error("the token is in the error")
	}
	if _, err := New(srv.URL, ""); err == nil {
		t.Error("a client without a token")
	}
	if _, err := New("ftp://x", token); err == nil {
		t.Error("an ftp address")
	}
}

// An answer over the limit is refused, not read whole.
func TestAnswersAreBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"results":[`))
		w.Write([]byte(strings.Repeat(`{"id":1,"title":"x"},`, maxBody/20)))
		w.Write([]byte(`{"id":1,"title":"x"}]}`))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, token)
	if _, err := c.Search(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("err = %v", err)
	}
}
