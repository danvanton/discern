package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danvanton/discern/internal/jobs"
)

func trailer(name string) jobs.Extra { return jobs.Extra{Title: 1, Name: name, Kind: jobs.Trailers} }

func TestExtraFile(t *testing.T) {
	for name, want := range map[string]string{
		"Theatrical Trailer":     "Theatrical Trailer.mkv",
		"Alien: The Making Of":   "Alien - The Making Of.mkv",
		"../../../etc/passwd":    "", // whatever it cleans to, checked below
		"CON":                    "_CON.mkv",
		"What? Who/Where <1979>": "",
	} {
		got, err := ExtraFile(trailer(name))
		if err != nil {
			t.Errorf("%q: %v", name, err)
			continue
		}
		dir, file := filepath.Split(got)
		if filepath.Clean(dir) != "Trailers" || strings.ContainsAny(file, `/\:*?"<>|`) || strings.HasPrefix(file, ".") {
			t.Errorf("%q goes to %q", name, got)
		}
		if want != "" && file != want {
			t.Errorf("%q is named %q, want %q", name, file, want)
		}
	}
	long, err := ExtraFile(trailer(strings.Repeat("é", 200)))
	if err != nil || len(filepath.Base(long)) > maxName {
		t.Errorf("a long name: %d bytes, %v", len(filepath.Base(long)), err)
	}
	for _, bad := range []jobs.Extra{trailer("???"), trailer(""), {Name: "a", Kind: "Season 01"}} {
		if f, err := ExtraFile(bad); err == nil {
			t.Errorf("%+v was named %q", bad, f)
		}
	}
}

// Two extras never share a file, in any case (Windows, SMB); the same name
// in two kinds is two files.
func TestCheckExtras(t *testing.T) {
	two := func(a, b jobs.Extra) []jobs.Extra { a.Title, b.Title = 4, 7; return []jobs.Extra{a, b} }
	err := CheckExtras(two(trailer("Trailer"), trailer("TRAILER?")))
	if err == nil || !strings.Contains(err.Error(), "titles 4 and 7") {
		t.Errorf("the same file twice: %v", err)
	}
	if err := CheckExtras(two(trailer("Trailer"), jobs.Extra{Name: "Trailer", Kind: jobs.OtherExtras})); err != nil {
		t.Error(err)
	}
}

func TestPlaceExtra(t *testing.T) {
	root := t.TempDir()
	film, src := filepath.Join(root, "Alien (1979)"), filepath.Join(root, "rip.mkv")
	os.MkdirAll(film, 0o755)
	os.WriteFile(src, []byte("new"), 0o644)
	x := trailer("Theatrical Trailer")
	if there, err := HasExtra(film, x); there || err != nil {
		t.Fatalf("before: %v, %v", there, err)
	}
	if err := PlaceExtra(film, src, x); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(film, "Trailers", "Theatrical Trailer.mkv")
	if b, err := os.ReadFile(final); err != nil || string(b) != "new" || exists(src) {
		t.Errorf("moved: %q, %v; the rip is still there: %v", b, err, exists(src))
	}
	if there, _ := HasExtra(film, x); !there {
		t.Error("HasExtra doesn't see it")
	}

	// A file that is there is never replaced, and the rip stays.
	os.WriteFile(src, []byte("other"), 0o644)
	if err := PlaceExtra(film, src, x); !errors.Is(err, jobs.ErrExtraThere) {
		t.Errorf("a second one: %v", err)
	}
	if b, _ := os.ReadFile(final); string(b) != "new" || !exists(src) {
		t.Errorf("the file is now %q", b)
	}
	// A film folder that isn't there is an error, not made.
	if err := PlaceExtra(filepath.Join(root, "Gone"), src, x); err == nil || exists(filepath.Join(root, "Gone")) {
		t.Errorf("a missing film folder: %v", err)
	}
}

func TestToLocal(t *testing.T) {
	local := filepath.Join("mnt", "Movies")
	for remote, m := range map[string]string{"/movies": "/movies/Alien (1979)", "/": "/Alien (1979)", "/a/b/": "/a/b/Alien (1979)"} {
		got, err := PathMap{Local: local, Remote: remote}.ToLocal(m)
		if err != nil || got != filepath.Join(local, "Alien (1979)") {
			t.Errorf("%s in %s: %q, %v", m, remote, got, err)
		}
	}
	for _, out := range []string{"/movies", "/movies2/Alien", "/movies/../etc", "movies/Alien", ""} {
		if got, err := (PathMap{Local: local, Remote: "/movies"}).ToLocal(out); err == nil {
			t.Errorf("%q mapped to %q", out, got)
		}
	}
}

func TestRadarrFilmFolder(t *testing.T) {
	ctx := context.Background()
	s := newSetup(t)
	film := *s.job.Movie
	if _, err := s.imp.FilmFolder(ctx, film); err == nil || !strings.Contains(err.Error(), "DISCERN_LIBRARY_DIR isn't set") {
		t.Errorf("without a library folder: %v", err)
	}
	s.imp.cfg.Library = PathMap{Local: s.fake.Library, Remote: "/movies"}
	if _, err := s.imp.FilmFolder(ctx, film); err == nil || !strings.Contains(err.Error(), "has no file") {
		t.Errorf("a movie Radarr doesn't know: %v", err)
	}
	s.fake.AddLibraryMovie(348, "Alien", 1979, false)
	if _, err := s.imp.FilmFolder(ctx, jobs.Movie{TMDbID: 348}); err == nil || !strings.Contains(err.Error(), "has no file") {
		t.Errorf("a movie without a file: %v", err)
	}
	if _, err := s.imp.Import(ctx, s.job, s.staging); err != nil {
		t.Fatal(err)
	}
	got, err := s.imp.FilmFolder(ctx, film)
	if err != nil || got != filepath.Join(s.fake.Library, "The Matrix (1999)") {
		t.Errorf("folder %q, %v", got, err)
	}
	// Another folder that also has "The Matrix (1999)" in it isn't Radarr's:
	// the film's file isn't there.
	wrong := t.TempDir()
	os.MkdirAll(filepath.Join(wrong, "The Matrix (1999)"), 0o755)
	s.imp.cfg.Library.Local = wrong
	if _, err := s.imp.FilmFolder(ctx, film); err == nil || !strings.Contains(err.Error(), "must be Radarr's root folder") {
		t.Errorf("the wrong library folder: %v", err)
	}
	s.imp.cfg.Library = PathMap{Local: s.fake.Library, Remote: "/other"}
	if _, err := s.imp.FilmFolder(ctx, film); err == nil || !strings.Contains(err.Error(), "outside Radarr's root folder") {
		t.Errorf("another root folder: %v", err)
	}
	// That is known before the rip; a film Radarr doesn't list is no problem.
	if err := s.imp.CheckFolder(ctx, film); err == nil || !strings.Contains(err.Error(), "outside Radarr's root folder") {
		t.Errorf("CheckFolder, another root folder: %v", err)
	}
	if err := s.imp.CheckFolder(ctx, jobs.Movie{TMDbID: 999}); err != nil {
		t.Errorf("CheckFolder, a film Radarr doesn't list: %v", err)
	}
	s.imp.cfg.Library.Remote = "/movies"
	if err := s.imp.CheckFolder(ctx, film); err != nil {
		t.Errorf("CheckFolder: %v", err)
	}
}

// A long name keeps its number, whatever cleaning adds to it.
func TestNumberedExtra(t *testing.T) {
	if got := NumberedExtra("Trailer", 2); got != "Trailer (2)" {
		t.Errorf("got %q", got)
	}
	for _, name := range []string{strings.Repeat("映", 100), strings.Repeat(": ", 100), strings.Repeat("a", 200)} {
		x := trailer(NumberedExtra(name, 999))
		if f, err := ExtraFile(x); err != nil || !strings.HasSuffix(f, " (999).mkv") {
			t.Errorf("%.10q...: %q, %v", name, f, err)
		}
	}
}

// The check before a rip tries the folder the extra will go in, and leaves
// nothing there.
func TestCanPlaceExtra(t *testing.T) {
	film := t.TempDir()
	if err := CanPlaceExtra(film, trailer("T")); err != nil {
		t.Error(err)
	}
	if left, _ := os.ReadDir(film); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	os.WriteFile(filepath.Join(film, "Trailers"), nil, 0o644)
	if there, err := HasExtra(film, trailer("T")); there || err != nil {
		t.Errorf("HasExtra with a file in the way: %v, %v", there, err)
	}
	if err := CanPlaceExtra(film, trailer("T")); err == nil || !strings.Contains(err.Error(), "isn't a folder") {
		t.Errorf("a file in the way: %v", err)
	}
	if err := CanPlaceExtra(filepath.Join(film, "gone"), trailer("T")); err == nil || !strings.Contains(err.Error(), "can't write") {
		t.Errorf("a folder it can't write to: %v", err)
	}
}

func TestLibraryFilmFolder(t *testing.T) {
	ctx := context.Background()
	lib, j, staging := libraryJob(t)
	if _, err := lib.FilmFolder(ctx, *j.Movie); err == nil {
		t.Error("a folder before the import")
	}
	if err := lib.Import(ctx, j, staging); err != nil {
		t.Fatal(err)
	}
	got, err := lib.FilmFolder(ctx, *j.Movie)
	if err != nil || got != filepath.Join(lib.Dir, "Alien (1979) {tmdb-348}") {
		t.Errorf("folder %q, %v", got, err)
	}
}
