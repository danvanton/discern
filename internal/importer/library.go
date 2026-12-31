package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/settings"
)

// Library is the Library target (decisions D96-D102): Discern names the
// film's folder and file itself and moves the rip into the library folder,
// for users without Radarr. The move is a rename, so staging and the
// library must be on one filesystem (D101); a copy is never made.
type Library struct {
	// Dir is the library folder, as Discern sees it (DISCERN_LIBRARY_DIR).
	Dir string
	// Naming returns the Settings page's naming preset (decision D99).
	Naming func(ctx context.Context) (settings.Naming, error)
	// Log, if set, is told where each film went.
	Log *slog.Logger
}

// InLibraryError is the import's refusal when the library already has the
// film (decisions D100, D105): nothing is ever overwritten.
type InLibraryError struct {
	Movie  jobs.Movie
	Folder string // the library's folder that holds it
}

func (e *InLibraryError) Error() string {
	return fmt.Sprintf("the library already has %s, in %q; nothing was changed. Move that copy out of the library, then retry",
		e.Movie.Name(), e.Folder)
}

// FailKind names the failure for the failure page.
func (e *InLibraryError) FailKind() string { return jobs.KindInLibrary }

// videoExts are the files that count as a film already in a folder.
var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true, ".wmv": true,
	".m2ts": true, ".ts": true, ".mpg": true, ".mpeg": true, ".vob": true, ".webm": true, ".iso": true,
}

// Import moves the job's one MKV from dir into the library, under the name
// LibraryNames gives. Every step is safe to run again:
//   - staging empty and the film's file in place, written after the job
//     started, is an import that already happened (before a crash, say);
//   - a library that already has the film (Has) refuses, as InLibraryError;
//   - the move is one rename: the file is either fully in the library or
//     still in staging.
//
// It then checks the file is in place with the size it had in staging.
func (l *Library) Import(ctx context.Context, j *jobs.Job, dir string) error {
	if j.Movie == nil {
		return errors.New("the job has no movie to import as")
	}
	n, err := l.naming(ctx)
	if err != nil {
		return err
	}
	folderName, fileName, err := LibraryNames(n, *j.Movie, j.Edition)
	if err != nil {
		return err
	}
	folder := filepath.Join(l.Dir, folderName)
	final := filepath.Join(folder, fileName+".mkv")
	if err := inside(l.Dir, final); err != nil {
		return err
	}
	if fi, err := os.Stat(l.Dir); err != nil {
		return fmt.Errorf("the library folder: %w", err)
	} else if !fi.IsDir() {
		return fmt.Errorf("the library folder %s isn't a folder", l.Dir)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if err != nil {
		return err
	}
	switch {
	case len(files) == 0:
		// Imported before a crash or a failed check, or the rip is gone.
		if fi, err := os.Stat(final); err == nil && fi.Mode().IsRegular() && !fi.ModTime().Before(j.CreatedAt) {
			return nil
		}
		return fmt.Errorf("nothing to import: no .mkv in %s, and %s isn't in the library", dir, j.Movie.Name())
	case len(files) > 1:
		return fmt.Errorf("found %d files to import; this version imports one title per movie", len(files))
	}
	if has, err := l.Has(ctx, *j.Movie); err != nil {
		return err
	} else if has != "" {
		return &InLibraryError{Movie: *j.Movie, Folder: has}
	}
	// The film's folder may exist without a video in it (a copy moved out by
	// hand, say).
	if err := realFolder(folder); err != nil {
		return err
	}
	size, err := moveFile(files[0], final)
	if err != nil {
		return err
	}
	if l.Log != nil {
		l.Log.Info("moved into the library", "job", j.ID, "file", final, "bytes", size)
	}
	return nil
}

// realFolder makes dir if it isn't there. If it is, it must be a real
// folder: a link could point a rename outside the library.
func realFolder(dir string) error {
	switch fi, err := os.Lstat(dir); {
	case errors.Is(err, os.ErrNotExist):
		return os.Mkdir(dir, 0o755)
	case err != nil:
		return err
	case !fi.IsDir():
		return fmt.Errorf("%s is in the way: it isn't a folder; nothing was changed", dir)
	}
	return nil
}

// moveFile moves a rip from staging to final, whose folder exists, by one
// rename, and checks it is there with the size it had, which it returns. It
// refuses to replace a file: it looks just before the rename, which would
// replace one on Linux.
func moveFile(src, final string) (int64, error) {
	staged, err := os.Stat(src)
	if err != nil {
		return 0, err
	}
	if _, err := os.Lstat(final); !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("%s is already in the library; nothing was changed", final)
	}
	if err := os.Rename(src, final); err != nil {
		var le *os.LinkError
		if errors.As(err, &le) && crossDevice(le.Err) {
			return 0, fmt.Errorf("staging and the library are on different filesystems, so the rip can't be moved by a rename (decision D101); nothing was copied: %w", err)
		}
		return 0, err
	}
	syncDir(filepath.Dir(final))
	syncDir(filepath.Dir(src))
	fi, err := os.Stat(final)
	switch {
	case err != nil:
		return 0, fmt.Errorf("the file isn't where it was moved: %w", err)
	case fi.Size() != staged.Size():
		return 0, fmt.Errorf("%s is %d bytes in the library but was %d in staging", final, fi.Size(), staged.Size())
	}
	return fi.Size(), nil
}

// Has returns the library's folder that already holds the film, or "" when
// none does (decision D107): a folder at the top of the library with a video
// file in it, whose name
//   - has the film's id tag in either preset's form,
//   - is the film's own folder name, or that name without the id tag
//     ("Alien (1979)", as a film typed in by title and year goes in: D106),
//     alone or followed by Plex's edition ("Alien (1979) {edition-Final
//     Cut}"): one cut per film (D113),
//   - or, for a typed film, which has no id, is that name followed by any
//     id tag ("Alien (1979) {tmdb-348}"): the same title and year is the
//     best sign there is, and a wrong guess only refuses, never replaces.
//
// A folder with another film's id tag isn't this film, whatever its title
// and year. A title too long for a file name is matched as LibraryNames cut
// it for that folder (cutToFit).
//
// An empty folder doesn't count, so a folder left by an import that stopped
// halfway doesn't block the retry.
func (l *Library) Has(ctx context.Context, m jobs.Movie) (string, error) {
	n, err := l.naming(ctx)
	if err != nil {
		return "", err
	}
	name, err := LibraryName(n, m)
	if err != nil {
		return "", err
	}
	// The name without a tag is the same in both presets.
	bare, err := LibraryName(settings.NamingPlex, jobs.Movie{Title: m.Title, Year: m.Year})
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		return "", fmt.Errorf("reading the library folder: %w", err)
	}
	var tags []string
	if m.TMDbID > 0 {
		tags = []string{fmt.Sprintf("{tmdb-%d}", m.TMDbID), fmt.Sprintf("[tmdbid-%d]", m.TMDbID)}
	}
	starts := []string{bare + " {edition-", bare + " {tmdb-", bare + " [tmdbid-"}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		match := e.Name() == name || e.Name() == bare
		for _, tag := range tags {
			match = match || strings.Contains(e.Name(), tag)
		}
		if m.TMDbID == 0 || !idTag.MatchString(e.Name()) {
			for _, s := range starts {
				match = match || strings.HasPrefix(e.Name(), s)
			}
			match = match || l.cutToFit(e.Name(), m)
		}
		if !match {
			continue
		}
		video, err := holdsVideo(filepath.Join(l.Dir, e.Name()))
		if err != nil {
			return "", err
		}
		if video {
			return e.Name(), nil
		}
	}
	return "", nil
}

// idTag is a film's id in a folder's name, in either preset's form.
var idTag = regexp.MustCompile(`\{tmdb-(\d+)\}|\[tmdbid-(\d+)\]`)

// cutToFit reports whether folder is the one LibraryNames gives m with the id
// and the edition folder has. It is for a long title: the longer the tags and
// the edition, the shorter the title is cut, so the names don't start alike.
func (l *Library) cutToFit(folder string, m jobs.Movie) bool {
	title, _, _ := strings.Cut(folder, " {")
	title, _, _ = strings.Cut(title, " [tmdbid-")
	title = strings.TrimSuffix(title, fmt.Sprintf(" (%d)", m.Year))
	if full := CleanTitle(m.Title); title == full || !strings.HasPrefix(full, title) {
		return false // not cut, or another title: no need to look inside
	}
	film := jobs.Movie{Title: m.Title, Year: m.Year}
	if id := idTag.FindStringSubmatch(folder); id != nil {
		film.TMDbID, _ = strconv.Atoi(id[1] + id[2])
	}
	editions := []string{""}
	if tag := editionTag.FindStringSubmatch(folder); tag != nil {
		editions = append(editions, tag[1])
	}
	// Jellyfin's edition is only on the file.
	files, _ := os.ReadDir(filepath.Join(l.Dir, folder)) // holdsVideo reports an error
	for _, f := range files {
		if label, ok := strings.CutPrefix(strings.TrimSuffix(f.Name(), ".mkv"), folder+" - "); ok {
			editions = append(editions, label)
		}
	}
	for _, n := range []settings.Naming{settings.NamingPlex, settings.NamingJellyfin} {
		for _, edition := range editions {
			if name, _, err := LibraryNames(n, film, edition); err == nil && name == folder {
				return true
			}
		}
	}
	return false
}

// naming is the Settings page's preset, Plex's without one.
func (l *Library) naming(ctx context.Context) (settings.Naming, error) {
	if l.Naming == nil {
		return settings.NamingPlex, nil
	}
	n, err := l.Naming(ctx)
	if err != nil {
		return "", fmt.Errorf("the naming preset can't be read: %w", err)
	}
	return n, nil
}

// holdsVideo reports whether dir has a video file directly in it.
func holdsVideo(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if !e.IsDir() && videoExts[strings.ToLower(filepath.Ext(e.Name()))] {
			return true, nil
		}
	}
	return false, nil
}

// inside checks that p is within root: LibraryName can't make a name that
// leaves it, and this makes sure.
func inside(root, p string) error {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%s is outside the library folder %s", p, root)
	}
	return nil
}

// syncDir asks the filesystem to write a folder's entries to disk, so a
// rename survives a power cut. Windows can't sync a folder; it doesn't need
// to for NTFS's journal.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if f, err := os.Open(dir); err == nil {
		f.Sync()
		f.Close()
	}
}
