package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/makemkv/fake"
	"github.com/danvanton/discern/internal/settings"
)

// extrasWorld is a world whose disc has two titles of the same size, as the
// fake rips every title at one size.
func extrasWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, 0, "")
	w.useScan(t, strings.Replace(scan, `TINFO:1,11,0,"65536"`, `TINFO:1,11,0,"1048576"`, 1), nil)
	return w
}

// useScan gives the fake makemkvcon another scan, and changes the rest of
// its scenario with edit.
func (w *world) useScan(t *testing.T, text string, edit func(*fake.Scenario)) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "scan.txt")
	os.WriteFile(file, []byte(text), 0o644)
	sc := fake.Scenario{Info: fake.Info{File: file}, Mkv: fake.Mkv{TitleName: "The Matrix", TotalBytes: 1 << 20, ChunkBytes: 64 << 10}}
	if edit != nil {
		edit(&sc)
	}
	raw, _ := json.Marshal(sc)
	w.runner.Env = []string{fake.EnvVar + "=" + string(raw)}
}

func (w *world) approveWithTrailer(t *testing.T, s jobs.Strategy) (int64, error) {
	t.Helper()
	ctx := context.Background()
	j, err := w.app.DiscInserted(ctx, "/dev/sr0")
	if err != nil {
		t.Fatal(err)
	}
	waiting := w.waitFor(t, j.ID, jobs.NeedsYou)
	return j.ID, w.app.Approve(ctx, j.ID, jobs.Approval{Titles: waiting.Titles, Strategy: s,
		Extras: []jobs.Extra{{Title: 1, Name: "Theatrical Trailer", Kind: jobs.Trailers}}})
}

// One disc gives the film and an extra, which Discern puts in the folder
// Radarr made for the film (decision D121); the disc is ejected after both.
func TestAnExtraGoesBesideTheFilm(t *testing.T) {
	for name, strategy := range map[string]jobs.Strategy{"from the disc": jobs.Direct, "from the backup": jobs.Backup} {
		t.Run(name, func(t *testing.T) {
			w := extrasWorld(t)
			if strategy == jobs.Backup {
				w.useScan(t, strings.Replace(scan, `TINFO:1,11,0,"65536"`, `TINFO:1,11,0,"1048576"`, 1), func(sc *fake.Scenario) {
					sc.Backup = fake.Backup{Mkv: fake.Mkv{TotalBytes: 1 << 20, ChunkBytes: 64 << 10}, Playlists: []string{"00800.mpls", "00801.mpls"}}
				})
				exe, _ := os.Executable()
				w.steps.Mkvmerge = exe
				w.steps.FreeSpace = func(string) (int64, error) { return 1 << 50, nil }
				t.Setenv(fake.MkvmergeEnvVar, "on")
			}
			var mu sync.Mutex
			ejected := 0
			w.app.Eject = func(string) error { mu.Lock(); ejected++; mu.Unlock(); return nil }
			id, err := w.approveWithTrailer(t, strategy)
			if err != nil {
				t.Fatal(err)
			}
			done := w.waitFor(t, id, jobs.Done)
			w.app.Wait(5 * time.Second)
			if done.Extras[0].Result != jobs.ExtraKept {
				t.Fatalf("the extra: %+v", done.Extras[0])
			}
			film := filepath.Join(w.library, "The Matrix (1999)")
			if fi, err := os.Stat(filepath.Join(film, "Trailers", "Theatrical Trailer.mkv")); err != nil || fi.Size() != 1<<20 {
				t.Errorf("the extra's file: %v, %v", fi, err)
			}
			if films, _ := filepath.Glob(filepath.Join(film, "*.mkv")); len(films) != 1 || len(w.radarr.Imports()) != 1 {
				t.Errorf("films %v, %d imports", films, len(w.radarr.Imports()))
			}
			if left, _ := os.ReadDir(w.staging); len(left) != 0 {
				t.Errorf("staging still holds %v", left)
			}
			mu.Lock()
			defer mu.Unlock()
			if ejected != 1 {
				t.Errorf("ejected %d times", ejected)
			}
		})
	}
}

// The same for the Library target.
func TestAnExtraGoesIntoTheLibrary(t *testing.T) {
	w := extrasWorld(t)
	if err := w.app.SaveSettings(context.Background(), settings.Settings{Target: jobs.TargetLibrary}); err != nil {
		t.Fatal(err)
	}
	id, err := w.approveWithTrailer(t, jobs.Direct)
	if err != nil {
		t.Fatal(err)
	}
	w.waitFor(t, id, jobs.Done)
	if files, _ := filepath.Glob(filepath.Join(w.library, "The Matrix (1999)*", "Trailers", "Theatrical Trailer.mkv")); len(files) != 1 {
		t.Errorf("the extra isn't in the library: %v", files)
	}
}

// An extra that doesn't verify costs neither the film nor the job. The disc
// stays in, and trying again keeps it once the cause is gone (D125).
func TestAFailedExtraCanBeTriedAgain(t *testing.T) {
	w := extrasWorld(t)
	var mu sync.Mutex
	ejected := 0
	w.app.Eject = func(string) error { mu.Lock(); ejected++; mu.Unlock(); return nil }
	// The scan says 4 MiB, the rip gives 1: too small.
	big := strings.Replace(scan, `TINFO:1,11,0,"65536"`, `TINFO:1,11,0,"4194304"`, 1)
	w.useScan(t, big, nil)
	id, err := w.approveWithTrailer(t, jobs.Direct)
	if err != nil {
		t.Fatal(err)
	}
	done := w.waitFor(t, id, jobs.Done)
	w.app.Wait(5 * time.Second)
	if done.FailedExtras() != 1 || done.Extras[0].Why == "" || len(w.radarr.Imports()) != 1 {
		t.Fatalf("extras %+v, %d imports", done.Extras, len(w.radarr.Imports()))
	}
	mu.Lock()
	if ejected != 0 {
		t.Error("the disc was ejected with an extra to try again")
	}
	mu.Unlock()

	w.useScan(t, big, func(sc *fake.Scenario) { sc.Mkv.TotalBytes = 4 << 20 })
	if err := w.app.RetryExtras(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	w.app.Wait(20 * time.Second)
	if done = w.waitFor(t, id, jobs.Done); done.Extras[0].Result != jobs.ExtraKept {
		t.Errorf("after the retry: %+v", done.Extras[0])
	}
	mu.Lock()
	defer mu.Unlock()
	if ejected != 1 {
		t.Errorf("ejected %d times after the retry", ejected)
	}
}

// A disc whose film needed backup + remux is backed up again for the extras
// that are tried again: ripped directly, they would stall as the film did.
func TestARetryBacksTheDiscUpAgain(t *testing.T) {
	w := extrasWorld(t)
	use := func(total int64) {
		w.useScan(t, strings.Replace(scan, `TINFO:1,11,0,"65536"`, `TINFO:1,11,0,"1048576"`, 1), func(sc *fake.Scenario) {
			sc.Mkv.TotalBytes = total // a direct rip
			sc.Backup = fake.Backup{Mkv: fake.Mkv{TotalBytes: 1 << 20, ChunkBytes: 64 << 10}, Playlists: []string{"00800.mpls", "00801.mpls"}}
		})
	}
	use(1 << 10) // would fail the check: only the backup can work
	exe, _ := os.Executable()
	w.steps.Mkvmerge = exe
	w.steps.FreeSpace = func(string) (int64, error) { return 1 << 50, nil }
	t.Setenv(fake.MkvmergeEnvVar, "on")
	// The film's folder has a file where the extras' folder should be.
	inTheWay := filepath.Join(w.library, "The Matrix (1999)", "Trailers")
	os.MkdirAll(filepath.Dir(inTheWay), 0o755)
	os.WriteFile(inTheWay, nil, 0o644)

	id, err := w.approveWithTrailer(t, jobs.Backup)
	if err != nil {
		t.Fatal(err)
	}
	done := w.waitFor(t, id, jobs.Done)
	w.app.Wait(5 * time.Second)
	if done.FailedExtras() != 1 || !strings.Contains(done.Extras[0].Why, "in the way") {
		t.Fatalf("extras %+v", done.Extras)
	}
	if left, _ := os.ReadDir(w.staging); len(left) != 0 {
		t.Errorf("staging still holds %v", left)
	}

	os.Remove(inTheWay)
	if err := w.app.RetryExtras(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	w.app.Wait(20 * time.Second)
	if done = w.waitFor(t, id, jobs.Done); done.Extras[0].Result != jobs.ExtraKept {
		t.Errorf("after the retry: %+v", done.Extras[0])
	}
	if left, _ := os.ReadDir(w.staging); len(left) != 0 {
		t.Errorf("after the retry, staging still holds %v", left)
	}
}

// Languages chosen for the disc are the film's; an extra with no audio in
// them keeps its own, or it would be ripped without sound.
func TestAnExtraKeepsItsOwnAudio(t *testing.T) {
	w := newWorld(t, 0, "")
	job := &jobs.Job{State: jobs.Ripping, Titles: []int{0}, Languages: &settings.Languages{Audio: []string{"jpn"}},
		Disc: &makemkv.Disc{Titles: []makemkv.Title{{Index: 0, Streams: []makemkv.Stream{{Type: "Audio", Lang: "eng"}}}}}}
	for state, want := range map[jobs.State]string{jobs.Ripping: "(jpn|nolang|", jobs.RippingExtras: "(jpn|eng|nolang|"} {
		job.State = state
		if err := w.app.ApplyLanguages(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(w.app.MakeMKVSettings); !strings.Contains(string(b), want) {
			t.Errorf("%s: %q; want %q", state, b, want)
		}
	}
}

// Extras that could only fail later are refused before the rip.
func TestApproveChecksTheExtras(t *testing.T) {
	ctx := context.Background()
	w := extrasWorld(t)
	w.useScan(t, strings.Replace(scan, `TINFO:1,11,0,"65536"`, `TINFO:1,11,0,"200000000000"`, 1), nil)
	id, err := w.approveWithTrailer(t, jobs.Direct)
	if err == nil || !strings.Contains(err.Error(), "loop") {
		t.Errorf("a loop: %v", err)
	}
	w.app.Cancel(ctx, id)

	w.useScan(t, scan, nil)
	j, _ := w.app.DiscInserted(ctx, "/dev/sr0")
	id = w.waitFor(t, j.ID, jobs.NeedsYou).ID
	bad := []jobs.Extra{{Title: 1, Name: "???", Kind: jobs.Trailers}}
	if err := w.app.Approve(ctx, id, jobs.Approval{Titles: []int{0}, Extras: bad}); err == nil || !strings.Contains(err.Error(), "leaves nothing") {
		t.Errorf("a name no file can have: %v", err)
	}

	dir := w.app.LibraryDir
	w.app.LibraryDir = ""
	x := []jobs.Extra{{Title: 1, Name: "Trailer", Kind: jobs.Trailers}}
	if err := w.app.Approve(ctx, id, jobs.Approval{Titles: []int{0}, Extras: x}); err == nil || !strings.Contains(err.Error(), "DISCERN_LIBRARY_DIR") {
		t.Errorf("Radarr's library not mounted: %v", err)
	}
	w.app.LibraryDir = dir
	// The film chosen on approval is the one asked about.
	real, asked := w.app.ExtrasFolder, 0
	w.app.ExtrasFolder = func(_ context.Context, _ jobs.Target, m jobs.Movie) error {
		asked = m.TMDbID
		return errors.New("another root folder")
	}
	other := &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}
	if err := w.app.Approve(ctx, id, jobs.Approval{Titles: []int{0}, Movie: other, Extras: x}); err == nil || !strings.Contains(err.Error(), "another root folder") || asked != 348 {
		t.Errorf("a film in another root folder: %v, asked about %d", err, asked)
	}
	w.app.ExtrasFolder = real
	if err := w.app.ExtrasReady(jobs.TargetRadarr); err != nil {
		t.Errorf("with it: %v", err)
	}
	if j, _ := w.store.Job(ctx, id); j.State != jobs.NeedsYou || len(j.Extras) != 0 {
		t.Errorf("a refused approval left %s with %v", j.State, j.Extras)
	}
}
