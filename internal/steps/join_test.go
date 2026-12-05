package steps

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv/fake"
)

// partDir is a part's staging folder holding one MKV of size bytes.
func partDir(t *testing.T, name string, size int) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func joinSteps(t *testing.T) (*Steps, string) {
	t.Helper()
	exe, _ := os.Executable()
	log := filepath.Join(t.TempDir(), "args.log")
	t.Setenv(fake.MkvmergeEnvVar, log)
	s := &Steps{Mkvmerge: exe, FreeSpace: func(string) (int64, error) { return 1 << 50, nil }}
	return s, log
}

// The parts' MKVs are appended in order (mkvmerge's "+") into one file in
// out, which is then checked: part 1's tracks, the parts' length together.
func TestJoinAppendsTheParts(t *testing.T) {
	s, log := joinSteps(t)
	one, two := partDir(t, "Movie_t04.mkv", 3000), partDir(t, "Movie_t02.mkv", 5000)
	out := filepath.Join(t.TempDir(), "joined")
	var last float64
	if err := s.Join(ctx, &jobs.Job{}, []string{one, two}, out, func(p float64) { last = p }); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(out, "Movie_t04.mkv"))
	if err != nil || info.Size() != 8000 || last != 1 {
		t.Fatalf("joined file %v, %v; last progress %v", info, err, last)
	}
	b, _ := os.ReadFile(log)
	want := filepath.Join(one, "Movie_t04.mkv") + " + " + filepath.Join(two, "Movie_t02.mkv")
	if !strings.Contains(string(b), want) {
		t.Errorf("mkvmerge was asked for:\n%s", b)
	}
}

// Nothing is joined when the tracks don't line up (decision D79), when
// staging is short of room (decision D81, wrapping ErrNoRoom), or when a part
// hasn't exactly one MKV.
func TestJoinFailsClosed(t *testing.T) {
	s, _ := joinSteps(t)
	one := partDir(t, "Movie_t04.mkv", 3000)
	cases := map[string]struct {
		parts []string
		free  int64
		want  string
	}{
		"tracks differ": {[]string{one, partDir(t, "Movie_other-tracks_t02.mkv", 5000)}, 1 << 50, "line up"},
		"no room":       {[]string{one, partDir(t, "Movie_t02.mkv", 5000)}, 4000, "free in staging"},
		"no file":       {[]string{one, t.TempDir()}, 1 << 50, "0 MKV files"},
		"one part":      {[]string{one}, 1 << 50, "2 parts or more"},
	}
	for name, c := range cases {
		free := c.free
		s.FreeSpace = func(string) (int64, error) { return free, nil }
		out := filepath.Join(t.TempDir(), "joined")
		err := s.Join(ctx, &jobs.Job{}, c.parts, out, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
		if name == "no room" && !errors.Is(err, jobs.ErrNoRoom) {
			t.Errorf("no room: %v doesn't wrap ErrNoRoom", err)
		}
		if files, _ := filepath.Glob(filepath.Join(out, "*.mkv")); len(files) > 0 {
			t.Errorf("%s: a joined file was written: %v", name, files)
		}
	}
}

// Track lists line up only one to one: number, then type, codec and
// language in order.
func TestTrackDiff(t *testing.T) {
	a := []sourceTrack{{Type: "video", Codec: "HEVC"}, {Type: "audio", Codec: "DTS-HD Master Audio", Lang: "eng"}}
	if d := trackDiff(a, a); d != "" {
		t.Errorf("the same tracks: %q", d)
	}
	if d := trackDiff(a, a[:1]); !strings.Contains(d, "1 tracks against 2") {
		t.Errorf("fewer tracks: %q", d)
	}
	b := []sourceTrack{a[0], {Type: "audio", Codec: "DTS-HD Master Audio", Lang: "fre"}}
	if d := trackDiff(a, b); !strings.Contains(d, "track 2") {
		t.Errorf("another language: %q", d)
	}
}
