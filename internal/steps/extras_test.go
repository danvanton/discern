package steps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/danvanton/discern/internal/importer"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
)

// What stops an extra before anything is ripped: there is no runner here, so
// a rip would crash the test.
func TestExtraChecksBeforeRipping(t *testing.T) {
	root := t.TempDir()
	s := New(makemkv.NewRunner("no-such-makemkvcon"), nil, &importer.Library{Dir: root})
	was := titles(makemkv.Title{Index: 0, SizeBytes: 10, SourceFile: "00800.mpls"}, makemkv.Title{Index: 1, SizeBytes: 5, SourceFile: "00801.mpls"})
	s.info = func(context.Context, string) (*makemkv.Disc, error) {
		return titles(makemkv.Title{Index: 0, SizeBytes: 99, SourceFile: "00100.mpls"}), nil
	}
	j := &jobs.Job{ID: 7, Target: jobs.TargetLibrary, Titles: []int{0}, Disc: was,
		Movie: &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}}
	x := jobs.Extra{Title: 1, Name: "Trailer", Kind: jobs.Trailers}
	dir := filepath.Join(root, "staging")
	extra := func() error { return s.Extra(ctx, j, x, "", dir, func(float64) {}) }
	var all jobs.AllExtras

	if err := extra(); !errors.As(err, &all) {
		t.Errorf("no folder with the film: %v; every extra would meet that", err)
	}
	film := filepath.Join(root, "Alien (1979) {tmdb-348}")
	os.MkdirAll(filepath.Join(film, "Trailers"), 0o755)
	writeFile(t, filepath.Join(film, "Alien (1979) {tmdb-348}.mkv"), 10)
	if err := extra(); !errors.As(err, &all) || !errors.Is(err, jobs.ErrDiscChanged) {
		t.Errorf("another disc in the drive: %v; every extra would meet that", err)
	}
	// A folder it can't write in is found first: the disc isn't even checked.
	os.Remove(filepath.Join(film, "Trailers"))
	writeFile(t, filepath.Join(film, "Trailers"), 1)
	if err := extra(); err == nil || errors.Is(err, jobs.ErrDiscChanged) {
		t.Errorf("a file in place of the folder: %v", err)
	}
	os.Remove(filepath.Join(film, "Trailers"))
	os.Mkdir(filepath.Join(film, "Trailers"), 0o755)
	writeFile(t, filepath.Join(film, "Trailers", "Trailer.mkv"), 3)
	if err := extra(); !errors.Is(err, jobs.ErrExtraThere) || errors.As(err, &all) {
		t.Errorf("a file of that name in the folder: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(film, "Trailers", "Trailer.mkv")); fi.Size() != 3 {
		t.Error("the file that was there changed")
	}
}

// A backup leaves room for the extras made from it too.
func TestBackupRoomCountsTheExtras(t *testing.T) {
	j := &jobs.Job{Titles: []int{0}, Disc: titles(makemkv.Title{Index: 0, SizeBytes: 1000}, makemkv.Title{Index: 1, SizeBytes: 300}, makemkv.Title{Index: 2, SizeBytes: 50})}
	film := backupNeeds(j)
	j.Extras = []jobs.Extra{{Title: 1}}
	if got := backupNeeds(j) - film; got != 300 {
		t.Errorf("one extra of 300 bytes adds %d", got)
	}
}
