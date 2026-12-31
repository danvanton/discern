package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/radarr"
)

// RadarrConfig is how Discern uses one Radarr.
type RadarrConfig struct {
	// RootFolder is the Radarr root folder new movies are added under, as
	// Radarr sees it, e.g. "/movies".
	RootFolder string
	// QualityProfile is the name of the profile new movies get. Movies are
	// added unmonitored, so it only matters for later upgrades.
	QualityProfile string
	// Staging maps Discern's staging folder to Radarr's view of it.
	Staging PathMap
	// Library maps Discern's library folder to RootFolder, to put extras in
	// a film's folder (decision D121); without a Local folder it can't.
	Library PathMap
	// CommandTimeout bounds one import from start to verified. Moving a
	// file is a rename when staging and library share a filesystem (the
	// design requires it), but Radarr may be busy with other work.
	CommandTimeout time.Duration
	// PollEvery is how often the import command's status is checked.
	PollEvery time.Duration
}

// Radarr imports finished rips into Radarr, and identifies discs with
// Radarr's movie lookup.
type Radarr struct {
	client *radarr.Client
	cfg    RadarrConfig

	// AudioLanguages, if set, reads the audio languages of a ripped file, as
	// lang.Canonical codes (main sets it to the mkvmerge reader). Import then
	// tells Radarr the file's languages, which Radarr can't work out from a
	// rip's name and files as "Unknown".
	AudioLanguages func(ctx context.Context, file string) ([]string, error)
	// Log, if set, is told about languages Radarr doesn't list.
	Log *slog.Logger
}

func NewRadarr(client *radarr.Client, cfg RadarrConfig) (*Radarr, error) {
	if cfg.RootFolder == "" {
		return nil, errors.New("radarr root folder is not set")
	}
	if cfg.Staging.Local == "" || cfg.Staging.Remote == "" {
		return nil, errors.New("radarr staging path mapping is not set")
	}
	if cfg.QualityProfile == "" {
		cfg.QualityProfile = "Any"
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 30 * time.Minute
	}
	if cfg.PollEvery <= 0 {
		cfg.PollEvery = 2 * time.Second
	}
	return &Radarr{client: client, cfg: cfg}, nil
}

// HasFile reports whether Radarr's library has a file for the movie with
// this TMDb id. Auto-import asks before ripping (decision D61): Import
// would refuse to replace the file anyway.
func (r *Radarr) HasFile(ctx context.Context, tmdbID int) (bool, error) {
	m, err := r.client.MovieByTMDb(ctx, tmdbID)
	if err != nil {
		return false, err
	}
	return m != nil && m.HasFile, nil
}

// Import hands the rip in dir to Radarr and checks that Radarr filed it.
//
// It is safe to run again after a crash, as the engine requires: if the
// staging folder is empty and the movie has a file added since the job
// started, the import already happened and Import returns nil. A file older
// than the job is someone else's: then the rip has gone missing, and that is
// an error, not a success.
//
// If a Manual Import for this file is already running in Radarr (a retry
// after a timeout), Import waits for that one instead of starting another.
//
// Before anything is sent, it refuses: a job without a movie, more than one
// file (v0.1 imports one title per movie), a movie Radarr already has a file
// for (no silent replacement), a resolution it can't name a quality for, and
// a folder outside the staging mapping.
//
// Last, it gives the filed movie the job's edition (setEdition). The note, if
// any, is for the user: the import is done, but something is worth knowing.
func (r *Radarr) Import(ctx context.Context, j *jobs.Job, dir string) (note string, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.CommandTimeout)
	defer cancel()
	if j.Movie == nil || j.Movie.TMDbID == 0 {
		return "", errors.New("the job has no movie to import as")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.mkv"))
	if err != nil {
		return "", err
	}
	existing, err := r.client.MovieByTMDb(ctx, j.Movie.TMDbID)
	if err != nil {
		return "", err
	}

	switch {
	case len(files) == 0 && importedForJob(existing, j):
		// Imported before a crash or a failed check. Nothing is left to
		// move, but a Retry mustn't call an import filed as Unknown done.
		// Any known quality is accepted: the user may have set a different
		// one in Radarr on purpose.
		got, err := fileQuality(existing)
		if err != nil {
			return "", err
		}
		if got == "" || got == "Unknown" {
			return "", fmt.Errorf("radarr has %s (%d) with quality Unknown: set the quality under Manage Files in Radarr, then retry",
				existing.Title, existing.Year)
		}
		if has := existing.MovieFile.Edition; j.Edition != "" && !strings.Contains(letters(j.Edition), letters(has)) {
			// Someone chose this one in Radarr since the import, so it stays,
			// as a changed quality does. Part of the job's own name isn't a
			// choice: Radarr reads "Extended" from "Extended Edition".
			return fmt.Sprintf("Radarr has the edition %q for this film, so %q wasn't set", has, j.Edition), nil
		}
		return r.setEdition(ctx, existing, j.Edition)
	case len(files) == 0 && existing != nil && existing.HasFile:
		return "", fmt.Errorf("the rip is missing from %s, and Radarr's file for %s (%d) is older than this job, so it isn't this rip; nothing was changed",
			dir, existing.Title, existing.Year)
	case len(files) == 0:
		return "", fmt.Errorf("nothing to import: no .mkv in %s", dir)
	case len(files) > 1:
		return "", fmt.Errorf("found %d files to import; this version imports one title per movie", len(files))
	case existing != nil && existing.HasFile:
		return "", fmt.Errorf("radarr already has a file for %s (%d); replacing it isn't supported yet, so nothing was changed",
			existing.Title, existing.Year)
	}
	file := files[0]

	qualityName, err := QualityName(j)
	if err != nil {
		return "", err
	}
	remoteDir, err := r.cfg.Staging.ToRemote(dir)
	if err != nil {
		return "", err
	}
	quality, err := r.client.QualityNamed(ctx, qualityName)
	if err != nil {
		return "", err
	}
	// Scan before adding the movie: if Radarr can't see the file (a wrong
	// path mapping, say), nothing has been added to its library.
	entry, err := r.scanEntry(ctx, remoteDir, filepath.Base(file))
	if err != nil {
		return "", err
	}

	cmdID, err := r.runningImport(ctx, entry)
	if err != nil {
		return "", err
	}
	movie := existing
	if cmdID == 0 {
		// The file's languages are read before the movie is added too, for
		// the same reason as the scan. They are only needed to start an
		// import: one that is already running may move the file any moment.
		langs, err := r.fileLanguages(ctx, file)
		if err != nil {
			return "", err
		}
		if movie == nil {
			if movie, err = r.addMovie(ctx, j.Movie); err != nil {
				return "", err
			}
		}
		entry["movieId"] = movie.ID
		entry["quality"] = radarr.QualityModel(quality, entry["quality"])
		// Radarr guesses a release group from the folder name ("staging");
		// a rip from a disc has none.
		entry["releaseGroup"] = ""
		if _, ok := entry["languages"]; !ok {
			entry["languages"] = []any{}
		}
		if len(langs) > 0 {
			entry["languages"] = langs
		}
		cmd, err := r.client.StartManualImport(ctx, []map[string]any{entry})
		if err != nil {
			return "", err
		}
		cmdID = cmd.ID
	} else if movie == nil {
		// The running import was started by an earlier attempt, which added
		// the movie; look it up again.
		if movie, err = r.client.MovieByTMDb(ctx, j.Movie.TMDbID); err != nil {
			return "", err
		}
		if movie == nil {
			return "", fmt.Errorf("a Radarr import for %s is running, but the movie isn't in Radarr", filepath.Base(file))
		}
	}
	done, err := r.client.WaitForCommand(ctx, cmdID, r.cfg.PollEvery)
	if err != nil {
		return "", err
	}
	if done.Status != "completed" {
		return "", fmt.Errorf("radarr's import ended %s: %s%s", done.Status, done.Message, suffix(done.Exception))
	}
	filed, err := r.verify(ctx, movie.ID, file, qualityName)
	if err != nil {
		return "", err
	}
	return r.setEdition(ctx, filed, j.Edition)
}

// importedForJob reports whether the movie's file arrived after the job
// started, so it can be this job's rip.
func importedForJob(m *radarr.Movie, j *jobs.Job) bool {
	return m != nil && m.HasFile && m.MovieFile != nil && !m.MovieFile.DateAdded.IsZero() &&
		!m.MovieFile.DateAdded.Before(j.CreatedAt)
}

// runningImport returns the id of a Manual Import already running in Radarr
// for the scanned file, or 0.
func (r *Radarr) runningImport(ctx context.Context, entry map[string]any) (int, error) {
	remote, _ := entry["path"].(string)
	cmds, err := r.client.Commands(ctx)
	if err != nil {
		return 0, err
	}
	for _, c := range cmds {
		if !c.Done() && c.ImportsPath(remote) {
			return c.ID, nil
		}
	}
	return 0, nil
}

// addMovie adds the job's movie to Radarr, unmonitored and without a search.
func (r *Radarr) addMovie(ctx context.Context, m *jobs.Movie) (*radarr.Movie, error) {
	profiles, err := r.client.QualityProfiles(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(profiles, func(p radarr.QualityProfile) bool { return p.Name == r.cfg.QualityProfile })
	if i < 0 {
		names := make([]string, len(profiles))
		for k, p := range profiles {
			names[k] = p.Name
		}
		return nil, fmt.Errorf("radarr has no quality profile named %q (it has: %s)", r.cfg.QualityProfile, strings.Join(names, ", "))
	}
	return r.client.AddMovie(ctx, radarr.NewMovie{
		TMDbID:           m.TMDbID,
		Title:            m.Title,
		Year:             m.Year,
		QualityProfileID: profiles[i].ID,
		RootFolderPath:   r.cfg.RootFolder,
	})
}

// scanEntry asks Radarr to scan the job's staging folder and returns its
// entry for the file. Using Radarr's own entry, rather than building one,
// means the path and languages are what Radarr itself read.
func (r *Radarr) scanEntry(ctx context.Context, remoteDir, name string) (map[string]any, error) {
	entries, err := r.client.ManualImportScan(ctx, remoteDir)
	if err != nil {
		return nil, err
	}
	var seen []string
	for _, e := range entries {
		p, _ := e["path"].(string)
		if path.Base(p) == name {
			return e, nil
		}
		seen = append(seen, path.Base(p))
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("radarr's scan of %s found nothing; can Radarr see that folder? (check the staging path mapping)", remoteDir)
	}
	return nil, fmt.Errorf("radarr's scan of %s has no %q (it saw: %s)", remoteDir, name, strings.Join(seen, ", "))
}

// verify checks the import really happened: Radarr says the movie has a file
// of the expected quality, and the file has left the staging folder.
func (r *Radarr) verify(ctx context.Context, movieID int, staged, qualityName string) (*radarr.Movie, error) {
	m, err := r.client.Movie(ctx, movieID)
	if err != nil {
		return nil, err
	}
	got, err := fileQuality(m)
	if err != nil {
		return nil, err
	}
	if got != qualityName {
		return nil, fmt.Errorf("radarr filed %s (%d) as %s, expected %s: set the quality under Manage Files in Radarr, then retry",
			m.Title, m.Year, got, qualityName)
	}
	if _, err := os.Stat(staged); err == nil {
		return nil, fmt.Errorf("radarr reported the import complete, but %s is still in staging", staged)
	}
	return m, nil
}

// setEdition records edition on the file Radarr filed for m, then has Radarr
// rename that file (decision D111): its manual import can't be told an
// edition. Running it again after a crash or a failure sets the same edition
// and gives the same name. With no edition nothing is changed, and Radarr
// keeps whatever it read from the file's name.
//
// The note says when the file's name has no edition tag, because Radarr's
// naming settings leave it out: Radarr knows the edition, but Plex reads it
// from the tag. The words alone don't count: they can be part of the film's
// title, or of the disc's name when Radarr doesn't rename files.
func (r *Radarr) setEdition(ctx context.Context, m *radarr.Movie, edition string) (note string, err error) {
	if edition == "" {
		return "", nil
	}
	failed := func(err error) (string, error) {
		return "", fmt.Errorf("%s (%d) is in Radarr, but its edition %q isn't set yet: %w. Retry sets it", m.Title, m.Year, edition, err)
	}
	if m.MovieFile.ID == 0 {
		return failed(errors.New("radarr gave no id for the file"))
	}
	if m.MovieFile.Edition != edition {
		if err := r.client.SetEdition(ctx, m.MovieFile.ID, edition); err != nil {
			return failed(err)
		}
	}
	cmd, err := r.client.StartRename(ctx, m.ID, m.MovieFile.ID)
	if err != nil {
		return failed(err)
	}
	if cmd, err = r.client.WaitForCommand(ctx, cmd.ID, r.cfg.PollEvery); err != nil {
		return failed(err)
	}
	if cmd.Status != "completed" {
		return failed(fmt.Errorf("radarr's rename ended %s: %s%s", cmd.Status, cmd.Message, suffix(cmd.Exception)))
	}
	now, err := r.client.Movie(ctx, m.ID)
	if err != nil {
		return failed(err)
	}
	if now.MovieFile == nil || now.MovieFile.Edition != edition {
		return failed(errors.New("radarr doesn't show it on the file"))
	}
	if tag := editionTag.FindStringSubmatch(now.MovieFile.RelativePath); tag == nil || !strings.Contains(letters(tag[1]), letters(edition)) {
		return fmt.Sprintf("Radarr has the edition %q, but the file's name has no {edition-...} tag for it, so Plex won't show it. In Radarr's Media Management settings, "+
			"turn on Rename Movies and add {edition-{Edition Tags}} to the Standard Movie Format, then rename the movie there", edition), nil
	}
	return "", nil
}

// editionTag is Plex's edition tag in a file or folder name.
var editionTag = regexp.MustCompile(`(?i)\{edition-([^{}]*)\}`)

// letters is s's letters and digits in lower case. Radarr writes an edition
// in its own capitals, and its naming may change spaces and punctuation.
func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// fileLanguages returns the file's audio languages as Radarr's own language
// objects, matched by name, each once. A language Discern can't name or
// Radarr doesn't list is left out and logged, so a gap shows up in the log
// instead of as a silent "Unknown". With none, Import leaves the languages
// Radarr's scan gave.
func (r *Radarr) fileLanguages(ctx context.Context, file string) ([]radarr.Language, error) {
	if r.AudioLanguages == nil {
		return nil, nil
	}
	codes, err := r.AudioLanguages(ctx, file)
	if err != nil {
		return nil, fmt.Errorf("reading the languages of %s: %w", filepath.Base(file), err)
	}
	if len(codes) == 0 {
		return nil, nil
	}
	known, err := r.client.Languages(ctx)
	if err != nil {
		return nil, err
	}
	var out []radarr.Language
	var unmatched []string
	for _, code := range codes {
		name := lang.Name(code)
		i := slices.IndexFunc(known, func(l radarr.Language) bool { return name != "" && strings.EqualFold(l.Name, name) })
		switch {
		case i < 0:
			unmatched = append(unmatched, code)
		case !slices.Contains(out, known[i]):
			out = append(out, known[i])
		}
	}
	if len(unmatched) > 0 && r.Log != nil {
		r.Log.Warn("radarr was not told about some of the file's audio languages: it doesn't list them",
			"file", filepath.Base(file), "codes", unmatched)
	}
	return out, nil
}

// fileQuality is the quality Radarr filed the movie's file with. A wrong one
// is not fixed here: the user sets it in Radarr, then retries.
func fileQuality(m *radarr.Movie) (string, error) {
	if !m.HasFile || m.MovieFile == nil {
		return "", fmt.Errorf("radarr reported the import complete, but %s (%d) has no file", m.Title, m.Year)
	}
	return m.MovieFile.Quality.Quality.Name, nil
}

// QualityName is the Radarr quality for the job's rip, from the chosen
// title's resolution (makemkv.Title.Resolution). Discs are ripped without
// re-encoding, so Blu-ray rips are remuxes.
func QualityName(j *jobs.Job) (string, error) {
	if j.Disc == nil || len(j.Titles) == 0 {
		return "", errors.New("no scanned title to take the quality from")
	}
	for _, t := range j.Disc.Titles {
		if t.Index != j.Titles[0] {
			continue
		}
		res, ok := t.Resolution()
		if !ok {
			return "", fmt.Errorf("title %d has no readable video size, so its quality is unknown; not importing", t.Index)
		}
		switch res {
		case 2160:
			return "Remux-2160p", nil
		case 1080:
			return "Remux-1080p", nil
		case 720:
			return "Bluray-720p", nil
		default:
			return "DVD", nil
		}
	}
	return "", fmt.Errorf("title %d is not in the scan", j.Titles[0])
}

func suffix(s string) string {
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}
