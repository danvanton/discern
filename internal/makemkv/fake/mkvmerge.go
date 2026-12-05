package fake

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// MkvmergeEnvVar turns a test binary (or cmd/fake-mkvmerge) into a fake
// mkvmerge for the Backup + remux strategy. Its value is "on", or a file
// that each run's arguments are appended to, one line per run, so a test
// can check which tracks were asked for.
const MkvmergeEnvVar = "FAKE_MKVMERGE"

// The tracks the fake finds in a playlist or clip: Blu-ray-like, with the
// IDs mkvmerge would give them.
var sourceTracks = []map[string]any{
	{"id": 0, "type": "video", "codec": "HEVC/H.265/MPEG-H", "properties": map[string]any{"language": "und"}},
	{"id": 1, "type": "audio", "codec": "TrueHD Atmos", "properties": map[string]any{"language": "eng"}},
	{"id": 2, "type": "audio", "codec": "AC-3", "properties": map[string]any{"language": "eng"}},
	{"id": 3, "type": "audio", "codec": "AC-3", "properties": map[string]any{"language": "fre"}},
	{"id": 4, "type": "subtitles", "codec": "HDMV PGS", "properties": map[string]any{"language": "eng"}},
	{"id": 5, "type": "subtitles", "codec": "HDMV PGS", "properties": map[string]any{"language": "fre"}},
}

// The tracks the fake reports for a finished MKV.
var fileTracks = []map[string]any{
	{"id": 0, "type": "video", "codec": "HEVC/H.265/MPEG-H", "properties": map[string]any{"language": "und"}},
	{"id": 1, "type": "audio", "codec": "TrueHD Atmos", "properties": map[string]any{"language": "eng"}},
	{"id": 2, "type": "subtitles", "codec": "HDMV PGS", "properties": map[string]any{"language": "eng"}},
}

// frenchFileTracks is fileTracks with French audio: an MKV whose tracks
// don't line up with fileTracks'.
var frenchFileTracks = []map[string]any{
	{"id": 0, "type": "video", "codec": "HEVC/H.265/MPEG-H", "properties": map[string]any{"language": "und"}},
	{"id": 1, "type": "audio", "codec": "TrueHD Atmos", "properties": map[string]any{"language": "fre"}},
	{"id": 2, "type": "subtitles", "codec": "HDMV PGS", "properties": map[string]any{"language": "eng"}},
}

// writeOptions are the options Discern passes when it writes a file, each
// with the form of its value (nil: no value), as the image's mkvmerge v92
// lists them (--default-track-flag <TID[:bool]>, checked in its binary on
// 2026-11-17). Anything else is refused, so a misspelled option or a wrong
// value fails a test instead of the first real remux.
var writeOptions = map[string]*regexp.Regexp{
	"--gui-mode":           nil,
	"--no-audio":           nil,
	"--no-subtitles":       nil,
	"-o":                   regexp.MustCompile(`.`),
	"--audio-tracks":       regexp.MustCompile(`^[0-9]+(,[0-9]+)*$`),
	"--subtitle-tracks":    regexp.MustCompile(`^[0-9]+(,[0-9]+)*$`),
	"--default-track-flag": regexp.MustCompile(`^[0-9]+:[01]$`),
	"--track-order":        regexp.MustCompile(`^0:[0-9]+(,0:[0-9]+)*$`),
}

// otherTracks marks an MKV the fake identifies with fileTracks' French
// version, for tests of parts whose tracks don't line up.
const otherTracks = "other-tracks"

// Mkvmerge is the fake mkvmerge. It understands the uses Discern has:
// "-J <file>" identifies a playlist, clip or MKV (an MKV is 1 ms long per
// byte); "--gui-mode -o <out> ... <source>" writes out as large as the
// backup's stream file, and "--gui-mode -o <out> a.mkv + b.mkv" appends the
// MKVs, both with GUI-mode progress lines.
func Mkvmerge(args []string, stdout, stderr io.Writer) int {
	if log := os.Getenv(MkvmergeEnvVar); log != "" && log != "on" {
		if f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintln(f, strings.Join(args, " "))
			f.Close()
		}
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "fake mkvmerge: "+format+"\n", a...)
		return 2
	}
	if len(args) == 2 && args[0] == "-J" {
		info, err := os.Stat(args[1])
		if err != nil {
			return fail("%v", err)
		}
		tracks, props := sourceTracks, map[string]any{}
		if strings.HasSuffix(strings.ToLower(args[1]), ".mkv") {
			tracks = fileTracks
			if strings.Contains(filepath.Base(args[1]), otherTracks) {
				tracks = frenchFileTracks
			}
			props["duration"] = info.Size() * 1_000_000 // ns: 1 ms per byte
		}
		json.NewEncoder(stdout).Encode(map[string]any{
			"container": map[string]any{"recognized": true, "supported": true, "properties": props},
			"tracks":    tracks,
		})
		return 0
	}
	// Options first, then the sources: one, or MKVs joined by "+".
	var out string
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "-"); i++ {
		value, known := writeOptions[args[i]]
		if !known {
			return fail("Error: unknown option %q", args[i])
		}
		if value == nil {
			continue
		}
		if i+1 >= len(args) || !value.MatchString(args[i+1]) {
			return fail("Error: %s needs a value like %s", args[i], value)
		}
		if args[i] == "-o" {
			out = args[i+1]
		}
		i++
	}
	var sources []string
	for k, a := range args[i:] {
		if (k%2 == 1) != (a == "+") {
			return fail("Error: sources must be joined by \"+\", got %q", args[i:])
		}
		if a != "+" {
			sources = append(sources, a)
		}
	}
	if out == "" || len(sources) == 0 {
		return fail("usage: -J <file> | --gui-mode -o <out> ... <source> [+ <source>...]")
	}
	// One playlist or clip: the backup's stream file stands in for it.
	inputs := sources
	if len(sources) == 1 && !strings.HasSuffix(strings.ToLower(sources[0]), ".mkv") {
		inputs = []string{filepath.Join(filepath.Dir(filepath.Dir(sources[0])), "STREAM", "00000.m2ts")}
	}
	f, err := os.Create(out)
	if err != nil {
		return fail("%v", err)
	}
	defer f.Close()
	for _, pct := range []int{0, 50} {
		fmt.Fprintf(stdout, "#GUI#progress %d%%\n", pct)
	}
	for _, name := range inputs {
		in, err := os.Open(name)
		if err != nil {
			return fail("%v", err)
		}
		_, err = io.Copy(f, in)
		in.Close()
		if err != nil {
			return fail("%v", err)
		}
	}
	fmt.Fprintln(stdout, "#GUI#progress 100%")
	fmt.Fprintln(stdout, "Multiplexing took 1 second.")
	return 0
}
