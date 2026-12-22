package importer

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/settings"
)

// maxName is the longest file or folder name, in bytes, that Linux, Windows
// and SMB shares all accept.
const maxName = 255

// LibraryName is the film's folder name in the library when it has no
// edition, which is also its file's name before ".mkv".
func LibraryName(n settings.Naming, m jobs.Movie) (string, error) {
	folder, _, err := LibraryNames(n, m, "")
	return folder, err
}

// LibraryNames are the film's folder in the library and its file, without
// ".mkv" (decisions D99, D112). An edition goes where each media server reads
// it: Plex on both, Jellyfin after the folder's exact name, on the file only.
//
//	Plex:     Alien (1979) {tmdb-348} {edition-Director's Cut}
//	Jellyfin: Alien (1979) [tmdbid-348] / Alien (1979) [tmdbid-348] - Director's Cut
//
// A film with no TMDb id has no id tag, and one with no year no year
// (decision D106). The title is cleaned of what file names can't hold
// (CleanTitle), and a title that cleans to nothing is an error: Discern
// never invents a name. An edition that can't be in a file name is an error
// too: approval already refused those (jobs.CheckEdition).
func LibraryNames(n settings.Naming, m jobs.Movie, edition string) (folder, file string, err error) {
	if err := n.Validate(); err != nil {
		return "", "", err
	}
	if err := jobs.CheckEdition(edition); err != nil {
		return "", "", err
	}
	title := CleanTitle(m.Title)
	if title == "" {
		return "", "", fmt.Errorf("the title %q leaves nothing to name a file with", m.Title)
	}
	var tail string
	if m.Year > 0 {
		tail += fmt.Sprintf(" (%d)", m.Year)
	}
	if m.TMDbID > 0 {
		if n.Or() == settings.NamingJellyfin {
			tail += fmt.Sprintf(" [tmdbid-%d]", m.TMDbID)
		} else {
			tail += fmt.Sprintf(" {tmdb-%d}", m.TMDbID)
		}
	}
	var label string // on the file only
	switch {
	case edition == "":
	case n.Or() == settings.NamingJellyfin:
		label = " - " + edition
	default:
		tail += " {edition-" + edition + "}"
	}
	// The file adds ".mkv", so the title gives way to fit the name in.
	title = trimEnds(cutBytes(title, maxName-len(tail)-len(label)-len(".mkv")))
	if title == "" {
		return "", "", errors.New("the film's name is too long to fit in a file name")
	}
	folder = title + tail
	if reserved(folder) {
		folder = "_" + folder
	}
	return folder, folder + label, nil
}

// CleanTitle makes a film's title safe as a file name on Linux, Windows and
// SMB shares:
//   - a colon before a space becomes a dash ("Alien: Covenant" becomes
//     "Alien - Covenant"), and any other colon, slash or backslash becomes a
//     dash too ("AC/DC" becomes "AC-DC");
//   - < > " | ? * and control characters are removed;
//   - runs of spaces become one, and spaces and dots are trimmed from the
//     ends (Windows drops trailing ones, and a leading dot hides a file).
//
// What is left can't name a folder outside the library: there is no
// separator, and ".." trims to nothing.
func CleanTitle(title string) string {
	title = strings.ReplaceAll(title, ": ", " - ")
	var b strings.Builder
	for _, r := range title {
		switch {
		case r == ':' || r == '/' || r == '\\':
			b.WriteRune('-')
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		case strings.ContainsRune(`<>"|?*`, r), unicode.IsControl(r), r == utf8.RuneError:
			// dropped
		default:
			b.WriteRune(r)
		}
	}
	return trimEnds(strings.Join(strings.Fields(b.String()), " "))
}

// trimEnds trims spaces and dots from both ends.
func trimEnds(s string) string { return strings.Trim(s, " .") }

// cutBytes shortens s to at most n bytes without splitting a character.
func cutBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// reserved reports whether Windows refuses name as a file name: CON, PRN,
// AUX, NUL, COM1-9 and LPT1-9, alone or before a dot, in any case.
func reserved(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	switch u := strings.ToUpper(strings.TrimSpace(base)); {
	case u == "CON", u == "PRN", u == "AUX", u == "NUL":
		return true
	case len(u) == 4 && (strings.HasPrefix(u, "COM") || strings.HasPrefix(u, "LPT")) && u[3] >= '1' && u[3] <= '9':
		return true
	}
	return false
}
