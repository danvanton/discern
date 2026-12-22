package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/settings"
)

func TestLibraryName(t *testing.T) {
	alien := jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}
	for _, c := range []struct {
		naming settings.Naming
		movie  jobs.Movie
		want   string
	}{
		{"", alien, "Alien (1979) {tmdb-348}"},
		{settings.NamingPlex, alien, "Alien (1979) {tmdb-348}"},
		{settings.NamingJellyfin, alien, "Alien (1979) [tmdbid-348]"},
		{"", jobs.Movie{Title: "Alien", Year: 1979}, "Alien (1979)"}, // typed in, no id (D106)
		{"", jobs.Movie{Title: "Alien"}, "Alien"},
		{"", jobs.Movie{TMDbID: 152, Title: "Star Trek: The Motion Picture", Year: 1979}, "Star Trek - The Motion Picture (1979) {tmdb-152}"},
		{"", jobs.Movie{TMDbID: 1, Title: "AC/DC: Let There Be Rock", Year: 1980}, "AC-DC - Let There Be Rock (1980) {tmdb-1}"},
		{"", jobs.Movie{TMDbID: 1, Title: "Alien³", Year: 1992}, "Alien³ (1992) {tmdb-1}"},
		{"", jobs.Movie{TMDbID: 1, Title: "What?  \"Me\"  *Worry*|<>", Year: 2000}, "What Me Worry (2000) {tmdb-1}"},
		{"", jobs.Movie{TMDbID: 1, Title: "../../etc/passwd"}, "-..-etc-passwd {tmdb-1}"},
		{"", jobs.Movie{TMDbID: 1, Title: "...Hidden.  "}, "Hidden {tmdb-1}"},
		{"", jobs.Movie{Title: "CON"}, "_CON"},
		{"", jobs.Movie{Title: "com1"}, "_com1"},
		{"", jobs.Movie{TMDbID: 1, Title: "Line\nbreak\ttab\x00"}, "Line break tab {tmdb-1}"},
	} {
		got, err := LibraryName(c.naming, c.movie)
		if err != nil || got != c.want {
			t.Errorf("LibraryName(%q, %+v) = %q, %v; want %q", c.naming, c.movie, got, err, c.want)
		}
	}
}

// A title that cleans to nothing, or a preset Discern doesn't know, is an
// error, never a made-up name (decision D99).
func TestLibraryNameFailsClosed(t *testing.T) {
	for _, m := range []jobs.Movie{{Title: ""}, {Title: "..."}, {Title: "???"}} {
		if got, err := LibraryName("", m); err == nil {
			t.Errorf("LibraryName(%q) = %q, want an error", m.Title, got)
		}
	}
	if _, err := LibraryName("emby", jobs.Movie{Title: "Alien"}); err == nil {
		t.Error("an unknown preset named a file")
	}
}

// Long titles give way, without splitting a character, so the file name
// with ".mkv" fits in 255 bytes and keeps its year and id.
func TestLibraryNameFitsLongTitles(t *testing.T) {
	// An odd byte budget for the title (255 - 4 - 22 = 229) would split
	// the two-byte "é" if cut blindly.
	m := jobs.Movie{TMDbID: 12345, Title: strings.Repeat("é", 300), Year: 2001}
	got, err := LibraryName(settings.NamingJellyfin, m)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got + ".mkv"); n > maxName {
		t.Errorf("file name is %d bytes", n)
	}
	if !utf8.ValidString(got) || !strings.HasSuffix(got, "é (2001) [tmdbid-12345]") {
		t.Errorf("got %q", got)
	}
}

// libraryJob makes a staging folder holding one rip and an empty library.
func libraryJob(t *testing.T) (*Library, *jobs.Job, string) {
	t.Helper()
	root := t.TempDir()
	lib, staging := filepath.Join(root, "Movies"), filepath.Join(root, "staging", "7")
	for _, d := range []string{lib, staging} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(staging, "Alien_t00.mkv"), make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	j := &jobs.Job{ID: 7, Movie: &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}, CreatedAt: time.Now().Add(-time.Hour)}
	return &Library{Dir: lib}, j, staging
}

func TestLibraryImportMovesTheFile(t *testing.T) {
	ctx := context.Background()
	for _, naming := range []settings.Naming{settings.NamingPlex, settings.NamingJellyfin} {
		l, j, staging := libraryJob(t)
		l.Naming = func(context.Context) (settings.Naming, error) { return naming, nil }
		if err := l.Import(ctx, j, staging); err != nil {
			t.Fatal(err)
		}
		name, _ := LibraryName(naming, *j.Movie)
		fi, err := os.Stat(filepath.Join(l.Dir, name, name+".mkv"))
		if err != nil || fi.Size() != 4096 {
			t.Fatalf("%s: the film isn't in place: %v", naming, err)
		}
		if left, _ := filepath.Glob(filepath.Join(staging, "*")); len(left) != 0 {
			t.Errorf("%s: staging still holds %v", naming, left)
		}
		// Run again (a crash after the move, or a failed check): done, and
		// nothing changes.
		if err := l.Import(ctx, j, staging); err != nil {
			t.Errorf("%s: a second run failed: %v", naming, err)
		}
	}
}

// A second run with an empty staging folder succeeds only if the film's
// file was written after the job started: an older one is the user's own
// copy, so the rip has gone missing.
func TestLibraryImportRerunNeedsThisJobsFile(t *testing.T) {
	l, j, staging := libraryJob(t)
	os.Remove(filepath.Join(staging, "Alien_t00.mkv"))
	name, _ := LibraryName("", *j.Movie)
	os.Mkdir(filepath.Join(l.Dir, name), 0o755)
	old := filepath.Join(l.Dir, name, name+".mkv")
	os.WriteFile(old, []byte("x"), 0o644)
	os.Chtimes(old, j.CreatedAt.Add(-time.Hour), j.CreatedAt.Add(-time.Hour))
	if err := l.Import(context.Background(), j, staging); err == nil || !strings.Contains(err.Error(), "nothing to import") {
		t.Errorf("err = %v", err)
	}
}

// The library already having the film refuses the import, whichever preset
// named it, or its own folder name; nothing moves (decisions D100, D107).
func TestLibraryImportNeverOverwrites(t *testing.T) {
	for name, folder := range map[string]string{
		"plex tag":       "Alien (1979) {tmdb-348}",
		"jellyfin tag":   "Alien - Director's Cut [tmdbid-348]",
		"tag, other ext": "Whatever {tmdb-348}",
		"own name":       "Alien (1979) {tmdb-348}",
	} {
		l, j, staging := libraryJob(t)
		os.Mkdir(filepath.Join(l.Dir, folder), 0o755)
		file := "film.mkv"
		if name == "tag, other ext" {
			file = "film.MP4"
		}
		os.WriteFile(filepath.Join(l.Dir, folder, file), []byte("theirs"), 0o644)
		err := l.Import(context.Background(), j, staging)
		var in *InLibraryError
		if !errors.As(err, &in) || in.Folder != folder || in.FailKind() != jobs.KindInLibrary {
			t.Errorf("%s: err = %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(staging, "Alien_t00.mkv")); err != nil {
			t.Errorf("%s: the rip left staging: %v", name, err)
		}
		if b, _ := os.ReadFile(filepath.Join(l.Dir, folder, file)); string(b) != "theirs" {
			t.Errorf("%s: the library's copy changed", name)
		}
	}
}

// What doesn't count as having the film: another film's id that merely
// starts the same, an empty folder (an import that stopped halfway), a
// folder holding only a poster, and a file rather than a folder.
func TestLibraryHasIgnoresWhatIsntTheFilm(t *testing.T) {
	l, j, staging := libraryJob(t)
	for _, d := range []string{"Other (2000) {tmdb-3480}", "Alien (1979) {tmdb-348}", "Poster only [tmdbid-348]"} {
		os.Mkdir(filepath.Join(l.Dir, d), 0o755)
	}
	os.WriteFile(filepath.Join(l.Dir, "Other (2000) {tmdb-3480}", "o.mkv"), nil, 0o644)
	os.WriteFile(filepath.Join(l.Dir, "Poster only [tmdbid-348]", "poster.jpg"), nil, 0o644)
	os.WriteFile(filepath.Join(l.Dir, "Loose {tmdb-348}.mkv"), nil, 0o644)
	if has, err := l.Has(context.Background(), *j.Movie); has != "" || err != nil {
		t.Fatalf("Has = %q, %v", has, err)
	}
	if err := l.Import(context.Background(), j, staging); err != nil {
		t.Errorf("import into the empty folder failed: %v", err)
	}
}

func TestLibraryImportRefusals(t *testing.T) {
	ctx := context.Background()

	l, j, staging := libraryJob(t)
	j.Movie = nil
	if err := l.Import(ctx, j, staging); err == nil {
		t.Error("imported a job with no movie")
	}

	l, j, staging = libraryJob(t)
	os.WriteFile(filepath.Join(staging, "Alien_t01.mkv"), nil, 0o644)
	if err := l.Import(ctx, j, staging); err == nil || !strings.Contains(err.Error(), "2 files") {
		t.Errorf("two files: %v", err)
	}

	l, j, staging = libraryJob(t)
	os.RemoveAll(l.Dir)
	if err := l.Import(ctx, j, staging); err == nil || !strings.Contains(err.Error(), "library folder") {
		t.Errorf("no library folder: %v", err)
	}

	// Something not a folder where the film's folder goes.
	l, j, staging = libraryJob(t)
	name, _ := LibraryName("", *j.Movie)
	os.WriteFile(filepath.Join(l.Dir, name), []byte("x"), 0o644)
	if err := l.Import(ctx, j, staging); err == nil || !strings.Contains(err.Error(), "in the way") {
		t.Errorf("file in the way: %v", err)
	}

	l, j, staging = libraryJob(t)
	l.Naming = func(context.Context) (settings.Naming, error) { return "", errors.New("bad row") }
	if err := l.Import(ctx, j, staging); err == nil || !strings.Contains(err.Error(), "bad row") {
		t.Errorf("unreadable preset: %v", err)
	}
}

// A link where the film's folder goes is refused: it could point the move
// outside the library.
func TestLibraryImportRefusesALinkedFolder(t *testing.T) {
	l, j, staging := libraryJob(t)
	name, _ := LibraryName("", *j.Movie)
	if err := os.Symlink(t.TempDir(), filepath.Join(l.Dir, name)); err != nil {
		t.Skipf("can't make a link here: %v", err)
	}
	if err := l.Import(context.Background(), j, staging); err == nil || !strings.Contains(err.Error(), "in the way") {
		t.Errorf("err = %v", err)
	}
}

func TestInside(t *testing.T) {
	root := filepath.Join(t.TempDir(), "lib")
	if err := inside(root, filepath.Join(root, "a", "a.mkv")); err != nil {
		t.Error(err)
	}
	for _, p := range []string{filepath.Join(root, "..", "x"), root + "x", filepath.Dir(root)} {
		if err := inside(root, p); err == nil {
			t.Errorf("%s counted as inside %s", p, root)
		}
	}
}

// The id tag doesn't hide a film (decision D107): a film typed in without
// an id sees the same title and year with any tag, and a film with an id
// sees its name without the tag. Another year, title or id still doesn't
// count, nor does a folder with no video.
func TestLibraryHasAcrossTheIDTag(t *testing.T) {
	ctx := context.Background()
	typed := jobs.Movie{Title: "Alien", Year: 1979}
	withID := jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}
	for _, c := range []struct {
		folder string
		movie  jobs.Movie
		want   bool
	}{
		{"Alien (1979) {tmdb-348}", typed, true},
		{"Alien (1979) [tmdbid-348]", typed, true},
		{"Alien (1979)", typed, true},
		{"Alien (1979)", withID, true},
		{"Alien (1980) {tmdb-1}", typed, false},
		{"Aliens (1986) {tmdb-679}", typed, false},
		{"Alien (1979) Director's Cut", typed, false},
		{"Alien (1979) {tmdb-999}", withID, false},
		{"Alien {tmdb-348}", jobs.Movie{Title: "Alien"}, true}, // typed with no year
		{"Alien (1979) {tmdb-348}", jobs.Movie{Title: "Alien"}, false},
	} {
		l, _, _ := libraryJob(t)
		dir := filepath.Join(l.Dir, c.folder)
		os.Mkdir(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "film.mkv"), nil, 0o644)
		has, err := l.Has(ctx, c.movie)
		if err != nil || (has != "") != c.want {
			t.Errorf("%q for %+v: Has = %q, %v; want found %v", c.folder, c.movie, has, err, c.want)
		}
	}
	// A typed film's tagged folder with no video doesn't count either.
	l, _, _ := libraryJob(t)
	os.Mkdir(filepath.Join(l.Dir, "Alien (1979) {tmdb-348}"), 0o755)
	if has, err := l.Has(ctx, typed); has != "" || err != nil {
		t.Errorf("empty tagged folder: Has = %q, %v", has, err)
	}
}

// A film typed in without a TMDb id (decision D106) goes in as "Title
// (Year)", and is found again by that folder name.
func TestLibraryTypedMovieWithoutAnID(t *testing.T) {
	ctx := context.Background()
	l, j, staging := libraryJob(t)
	j.Movie = &jobs.Movie{Title: "Home Movie: The Lake", Year: 1987}
	os.Mkdir(filepath.Join(l.Dir, "Other {tmdb-0}"), 0o755)
	os.WriteFile(filepath.Join(l.Dir, "Other {tmdb-0}", "o.mkv"), nil, 0o644)
	if has, err := l.Has(ctx, *j.Movie); has != "" || err != nil {
		t.Fatalf("Has before the import = %q, %v", has, err)
	}
	if err := l.Import(ctx, j, staging); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(l.Dir, "Home Movie - The Lake (1987)", "Home Movie - The Lake (1987).mkv")
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
	if has, err := l.Has(ctx, *j.Movie); has == "" || err != nil {
		t.Errorf("Has after the import = %q, %v", has, err)
	}
}

// An edition goes where each media server reads it (decision D112).
func TestLibraryNamesWithAnEdition(t *testing.T) {
	alien := jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}
	for _, c := range []struct {
		naming       settings.Naming
		movie        jobs.Movie
		folder, file string
	}{
		{"", alien, "Alien (1979) {tmdb-348} {edition-Director's Cut}", "Alien (1979) {tmdb-348} {edition-Director's Cut}"},
		{settings.NamingJellyfin, alien, "Alien (1979) [tmdbid-348]", "Alien (1979) [tmdbid-348] - Director's Cut"},
		{"", jobs.Movie{Title: "Alien"}, "Alien {edition-Director's Cut}", "Alien {edition-Director's Cut}"},
		{settings.NamingJellyfin, jobs.Movie{Title: "CON"}, "_CON", "_CON - Director's Cut"},
	} {
		folder, file, err := LibraryNames(c.naming, c.movie, "Director's Cut")
		if err != nil || folder != c.folder || file != c.file {
			t.Errorf("%q, %+v: %q / %q, %v", c.naming, c.movie, folder, file, err)
		}
	}
	for _, naming := range []settings.Naming{settings.NamingPlex, settings.NamingJellyfin} {
		folder, file, err := LibraryNames(naming, jobs.Movie{TMDbID: 1, Title: strings.Repeat("é", 300), Year: 2001}, strings.Repeat("é", 60))
		if err != nil || len(file+".mkv") > maxName || !utf8.ValidString(file) || !strings.HasPrefix(file, folder) || !strings.Contains(file, strings.Repeat("é", 60)) {
			t.Errorf("%s: %q / %q, %v", naming, folder, file, err)
		}
		if _, _, err := LibraryNames(naming, alien, "../../Cut"); err == nil {
			t.Errorf("%s: an edition with a path in it was used", naming)
		}
	}
}

// A cut is moved in under its edition, a second run finds it done, and the
// library then has the film, whichever cut is asked about (D107, D113).
func TestLibraryImportWithAnEdition(t *testing.T) {
	ctx := context.Background()
	for _, id := range []int{348, 0} {
		for _, naming := range []settings.Naming{settings.NamingPlex, settings.NamingJellyfin} {
			l, j, staging := libraryJob(t)
			l.Naming = func(context.Context) (settings.Naming, error) { return naming, nil }
			j.Edition, j.Movie.TMDbID = "Director's Cut", id
			for range 2 {
				if err := l.Import(ctx, j, staging); err != nil {
					t.Fatal(err)
				}
			}
			folder, file, _ := LibraryNames(naming, *j.Movie, j.Edition)
			if _, err := os.Stat(filepath.Join(l.Dir, folder, file+".mkv")); err != nil {
				t.Errorf("%s: %v", naming, err)
			}
			if has, err := l.Has(ctx, *j.Movie); has != folder || err != nil {
				t.Errorf("%s, id %d: has %q, %v", naming, id, has, err)
			}
			// The same film found with its id later is still the same film.
			if has, _ := l.Has(ctx, jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}); has != folder {
				t.Errorf("%s, id %d: asked with the id, has %q", naming, id, has)
			}
		}
	}
}

// A title too long for a file name is cut shorter to make room for an
// edition or an id, and the library still has the film (D107, D113).
func TestLibraryHasALongTitleWithAnEdition(t *testing.T) {
	ctx := context.Background()
	long := strings.Repeat("長い映画の題名", 12) // 252 bytes
	for _, naming := range []settings.Naming{settings.NamingPlex, settings.NamingJellyfin} {
		for _, id := range []int{0, 5} {
			for _, edition := range []string{"", "Director's Cut"} {
				l, j, staging := libraryJob(t)
				l.Naming = func(context.Context) (settings.Naming, error) { return naming, nil }
				j.Movie, j.Edition = &jobs.Movie{TMDbID: id, Title: long, Year: 1979}, edition
				if err := l.Import(ctx, j, staging); err != nil {
					t.Fatal(err)
				}
				for _, asked := range []int{0, 5} {
					if has, err := l.Has(ctx, jobs.Movie{TMDbID: asked, Title: long, Year: 1979}); has == "" || err != nil {
						t.Errorf("%s, id %d, edition %q: asked with id %d, has %q, %v", naming, id, edition, asked, has, err)
					}
				}
				for _, other := range []jobs.Movie{{Title: long, Year: 1980}, {Title: "長い" + long, Year: 1979}} {
					if has, _ := l.Has(ctx, other); has != "" {
						t.Errorf("%s: %q (%d) was found as %q", naming, other.Title, other.Year, has)
					}
				}
			}
		}
	}
}

// Two films can share a title and a year: a folder with another film's id
// isn't this one, wherever the edition stands in its name.
func TestLibraryHasIgnoresAnotherFilmsID(t *testing.T) {
	ctx := context.Background()
	for folder, want := range map[string]bool{
		"Pinocchio (2022) {edition-Extended Cut} {tmdb-111}":  false,
		"Pinocchio (2022) {edition-Extended Cut} [tmdbid-11]": false,
		"Pinocchio (2022) {edition-Extended Cut} {tmdb-222}":  true,
		"Pinocchio (2022) {edition-Extended Cut}":             true,
	} {
		l, _, _ := libraryJob(t)
		dir := filepath.Join(l.Dir, folder)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "film.mkv"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if has, err := l.Has(ctx, jobs.Movie{TMDbID: 222, Title: "Pinocchio", Year: 2022}); (has != "") != want || err != nil {
			t.Errorf("%s: has %q, %v", folder, has, err)
		}
	}
}
