package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/danvanton/discern/internal/jobs"
)

// Extras go in the film's own folder, in the subfolders Plex and Jellyfin
// read (decision D121). Discern moves them there itself for both targets:
// Radarr has no import for them, and skips those subfolders.

// ExtraFile is where an extra goes inside the film's folder:
// "Trailers/Theatrical Trailer.mkv". The name is cleaned as a film's title
// is; one that leaves nothing is an error.
func ExtraFile(x jobs.Extra) (string, error) {
	if err := x.Validate(); err != nil {
		return "", err
	}
	name := trimEnds(cutBytes(CleanTitle(x.Name), maxName-len("_.mkv")))
	if name == "" {
		return "", fmt.Errorf("the name %q of title %d leaves nothing to name a file with", x.Name, x.Title)
	}
	if reserved(name) {
		name = "_" + name
	}
	return filepath.Join(string(x.Kind), name+".mkv"), nil
}

// CheckExtras refuses extras whose files can't be named, or two that would
// get the same file: the second would be taken for one already there. Case
// doesn't count, as it doesn't on Windows and SMB shares.
func CheckExtras(extras []jobs.Extra) error {
	taken := map[string]int{}
	for _, x := range extras {
		f, err := ExtraFile(x)
		if err != nil {
			return err
		}
		key := strings.ToLower(f)
		if other, ok := taken[key]; ok {
			return fmt.Errorf("titles %d and %d would both be %s: give one another name", other, x.Title, filepath.ToSlash(f))
		}
		taken[key] = x.Title
	}
	return nil
}

// HasExtra reports whether the film's folder already has the extra's file.
func HasExtra(film string, x jobs.Extra) (bool, error) {
	f, err := ExtraFile(x)
	if err != nil {
		return false, err
	}
	switch _, err := os.Lstat(filepath.Join(film, f)); {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		// ENOTDIR is Linux's word for a file where the subfolder should be,
		// which CanPlaceExtra explains.
		return false, nil
	default:
		return false, err
	}
}

// numberedBytes keeps a numbered name inside every limit: MaxExtraName, and
// maxName after CleanTitle, which can make a name half as long again.
const numberedBytes = 160

// NumberedExtra is name with a number after it, "Trailer (2)". A long name
// is cut first: ExtraFile would cut the number off.
func NumberedExtra(name string, n int) string {
	return fmt.Sprintf("%s (%d)", strings.TrimSpace(cutBytes(name, numberedBytes)), n)
}

// CanPlaceExtra checks that PlaceExtra will be able to write in the film's
// folder, or in the extra's subfolder if that is there already. It leaves
// nothing behind.
func CanPlaceExtra(film string, x jobs.Extra) error {
	f, err := ExtraFile(x)
	if err != nil {
		return err
	}
	dir := filepath.Dir(filepath.Join(film, f))
	if fi, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		dir = film
	} else if err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("%s is in the way: it isn't a folder", dir)
	}
	t, err := os.CreateTemp(dir, ".discern-write-check-*")
	if err != nil {
		return fmt.Errorf("Discern can't write to %s: %w", dir, err)
	}
	t.Close()
	return os.Remove(t.Name())
}

// PlaceExtra moves src into the film's folder as extra x. Nothing is ever
// replaced: a file of that name is jobs.ErrExtraThere.
func PlaceExtra(film, src string, x jobs.Extra) error {
	f, err := ExtraFile(x)
	if err != nil {
		return err
	}
	final := filepath.Join(film, f)
	if err := inside(film, final); err != nil {
		return err
	}
	if err := realFolder(filepath.Dir(final)); err != nil {
		return err
	}
	if there, err := HasExtra(film, x); err != nil {
		return err
	} else if there {
		return jobs.ErrExtraThere
	}
	_, err = moveFile(src, final)
	return err
}

// FilmFolder is the library's folder that holds the film.
func (l *Library) FilmFolder(ctx context.Context, m jobs.Movie) (string, error) {
	has, err := l.Has(ctx, m)
	if err != nil {
		return "", err
	}
	if has == "" {
		return "", fmt.Errorf("the library has no folder with %s", m.Name())
	}
	return filepath.Join(l.Dir, has), nil
}

// CheckFolder says why Discern couldn't reach the folder Radarr has for a
// film it already lists: one under another root folder. A film Radarr
// doesn't list yet is added under the mapped one.
func (r *Radarr) CheckFolder(ctx context.Context, m jobs.Movie) error {
	film, err := r.client.MovieByTMDb(ctx, m.TMDbID)
	if err != nil || film == nil {
		return err
	}
	_, err = r.cfg.Library.ToLocal(film.Path)
	return err
}

// FilmFolder is the folder Radarr keeps the film in, as Discern sees it.
// Radarr is asked, never guessed at: a film can be anywhere under its root
// folder. The film's own file must be there too, or the library mapping
// (RadarrConfig.Library) points at some other folder.
func (r *Radarr) FilmFolder(ctx context.Context, m jobs.Movie) (string, error) {
	if r.cfg.Library.Local == "" {
		return "", errors.New("Discern can't see Radarr's library folder (DISCERN_LIBRARY_DIR isn't set)")
	}
	film, err := r.client.MovieByTMDb(ctx, m.TMDbID)
	if err != nil {
		return "", err
	}
	if film == nil || film.MovieFile == nil || film.MovieFile.RelativePath == "" {
		return "", fmt.Errorf("Radarr has no file for %s", m.Name())
	}
	folder, err := r.cfg.Library.ToLocal(film.Path)
	if err != nil {
		return "", err
	}
	file := filepath.Join(folder, filepath.FromSlash(film.MovieFile.RelativePath))
	if err := inside(folder, file); err != nil {
		return "", err
	}
	if fi, err := os.Stat(file); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("Radarr has the film at %s, but Discern doesn't see its file in %s: DISCERN_LIBRARY_DIR must be Radarr's root folder %s, as Discern sees it",
			film.Path, folder, r.cfg.Library.Remote)
	}
	return folder, nil
}
