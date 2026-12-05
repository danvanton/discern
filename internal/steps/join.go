package steps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/danvanton/discern/internal/format"
	"github.com/danvanton/discern/internal/jobs"
)

// Movies split across discs (DESIGN section 6, decisions D74-D81): the last
// part's job appends every part's MKV into one file with mkvmerge.

// joinTolerance is how far the joined file's length may be from the parts'
// together: mkvmerge's lengths are rounded to frames, and a join can shift
// the end by a frame or two per part.
const joinTolerance = 2 * time.Second

// Join appends the MKV in each of partDirs, in that order, into one file in
// out. Before writing anything it checks that every part's tracks line up
// with part 1's (decision D79) and that staging has room (decision D81).
// After, it checks the joined file has part 1's tracks and the parts' length
// together.
func (s *Steps) Join(ctx context.Context, j *jobs.Job, partDirs []string, out string, progress func(float64)) error {
	if s.Mkvmerge == "" {
		return errors.New("mkvmerge isn't installed, so the parts can't be joined")
	}
	if len(partDirs) < 2 {
		return fmt.Errorf("a set needs 2 parts or more to join, and has %d", len(partDirs))
	}
	var (
		files []string
		first []sourceTrack
		size  int64
		long  time.Duration
	)
	for i, dir := range partDirs {
		f, err := onlyMKV(dir)
		if err != nil {
			return fmt.Errorf("part %d: %w", i+1, err)
		}
		info, err := os.Stat(f)
		if err != nil {
			return fmt.Errorf("part %d: %w", i+1, err)
		}
		tracks, length, err := s.probe(ctx, f)
		if err != nil {
			return fmt.Errorf("part %d: %w", i+1, err)
		}
		if i == 0 {
			first = tracks
		} else if diff := trackDiff(first, tracks); diff != "" {
			return fmt.Errorf("part %d's tracks don't line up with part 1's, so the parts aren't joined: %s", i+1, diff)
		}
		files = append(files, f)
		size += info.Size()
		long += length
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	if err := s.joinRoom(out, size); err != nil {
		return err
	}

	// mkvmerge -o joined.mkv part1.mkv + part2.mkv: "+" appends.
	joined := filepath.Join(out, filepath.Base(files[0]))
	args := []string{"--gui-mode", "-o", joined, files[0]}
	for _, f := range files[1:] {
		args = append(args, "+", f)
	}
	if err := s.runMkvmerge(ctx, args, progress); err != nil {
		return err
	}

	tracks, length, err := s.probe(ctx, joined)
	if err != nil {
		return fmt.Errorf("the joined file: %w", err)
	}
	if diff := trackDiff(first, tracks); diff != "" {
		return fmt.Errorf("the joined file's tracks aren't the parts': %s", diff)
	}
	if d := length - long; d > joinTolerance || d < -joinTolerance {
		return fmt.Errorf("the joined file is %s long, the parts together %s", format.Clock(length), format.Clock(long))
	}
	return nil
}

// joinRoom checks that the staging filesystem holding dir can take the
// joined file: the parts' size, plus the backup's margin (decision D81). It
// returns an error wrapping jobs.ErrNoRoom that says how much is missing.
func (s *Steps) joinRoom(dir string, parts int64) error {
	read := s.FreeSpace
	if read == nil {
		read = freeSpace
	}
	free, err := read(dir)
	if err != nil {
		return fmt.Errorf("reading staging's free space: %w", err)
	}
	if need := parts + backupMargin; free < need {
		return fmt.Errorf("%w: joining needs about %s free in staging, and %s is free",
			jobs.ErrNoRoom, format.Bytes(need), format.Bytes(free))
	}
	return nil
}

// onlyMKV is the one MKV directly in a part's staging folder. A part rips one
// title, so none or several is an error.
func onlyMKV(dir string) (string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if err != nil {
		return "", err
	}
	if len(files) != 1 {
		return "", fmt.Errorf("its staging folder holds %d MKV files, not 1", len(files))
	}
	return files[0], nil
}

// trackDiff describes the first way b's tracks differ from a's, in number,
// order, codec or language, or returns "" when they line up one to one.
func trackDiff(a, b []sourceTrack) string {
	if len(a) != len(b) {
		return fmt.Sprintf("%d tracks against %d", len(b), len(a))
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Type != y.Type || x.Codec != y.Codec || x.Lang != y.Lang {
			return fmt.Sprintf("track %d is %s %s %s, not %s %s %s", i+1, y.Type, y.Codec, y.Lang, x.Type, x.Codec, x.Lang)
		}
	}
	return ""
}
