// Package config reads Discern's settings from environment variables, so a
// container can be configured entirely from its compose file. Secrets can
// come from files instead (Docker secrets): set NAME_FILE to a path, and the
// file's content is used for NAME.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultDiscDBURL is where the daily workflow publishes TheDiscDB's index
// (decision D38, .github/workflows/discdb-index.yml).
const DefaultDiscDBURL = "https://github.com/danvanton/discern/releases/download/discdb-index/discdb-index.json.gz"

// Config is every setting, after defaults.
type Config struct {
	Listen     string        // address for the web UI, e.g. ":8790"
	DataDir    string        // database and other state
	StagingDir string        // where rips wait to be imported; same filesystem as the library
	LibraryDir string        // the Library target's folder (decision D97); optional when Radarr is set up
	MakeMKVCon string        // path to makemkvcon; empty: Discern installs MakeMKV and uses that
	MakeMKVDir string        // where Discern installs MakeMKV
	AcceptEULA bool          // MAKEMKV_ACCEPT_EULA=yes: the user accepts MakeMKV's licence
	MakeMKVKey string        // written into MakeMKV's settings; empty leaves them alone
	Drives     []string      // optical drives to watch
	DrivePoll  time.Duration // how often drives are checked
	DiscDBURL  string        // the TheDiscDB index to download daily (decision D38); empty: none

	RadarrURL            string
	RadarrAPIKey         string
	RadarrRootFolder     string // as Radarr sees it
	RadarrStagingDir     string // StagingDir as Radarr sees it
	RadarrQualityProfile string

	// TMDbToken is TMDb's API Read Access Token, for the movie search when
	// Radarr isn't set up (decision D98); empty: none.
	TMDbToken string

	Username     string // web UI login
	Password     string
	NoAuth       bool   // development only: turn the login off
	APIKey       string // for scripts reading /api/v1/ and /metrics (decision D88); empty: none
	SecureCookie bool   // mark the login cookie Secure, behind HTTPS (decision D89)
}

// Getenv and ReadFile are what Load uses to read the environment and secret
// files; tests pass their own.
type (
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
)

// Load reads the settings and checks them. All errors are reported at once,
// so a fresh install can be fixed in one pass.
func Load(getenv Getenv, readFile ReadFile) (Config, error) {
	r := reader{getenv: getenv, readFile: readFile}
	c := Config{
		Listen:     r.str("DISCERN_LISTEN", ":8790"),
		DataDir:    r.str("DISCERN_DATA_DIR", "/config"),
		StagingDir: r.str("DISCERN_STAGING_DIR", "/media/staging"),
		LibraryDir: r.str("DISCERN_LIBRARY_DIR", ""),
		MakeMKVCon: r.str("DISCERN_MAKEMKVCON", ""),
		MakeMKVDir: r.str("DISCERN_MAKEMKV_DIR", ""),
		AcceptEULA: r.eula("MAKEMKV_ACCEPT_EULA"),
		MakeMKVKey: r.secret("MAKEMKV_KEY"),
		Drives:     r.list("DISCERN_DRIVES", "/dev/sr0"),
		DrivePoll:  r.duration("DISCERN_DRIVE_POLL", 2*time.Second),
		DiscDBURL:  r.str("DISCERN_DISCDB_URL", DefaultDiscDBURL),

		RadarrURL:            r.str("DISCERN_RADARR_URL", ""),
		RadarrAPIKey:         r.secret("DISCERN_RADARR_API_KEY"),
		RadarrRootFolder:     r.str("DISCERN_RADARR_ROOT_FOLDER", ""),
		RadarrQualityProfile: r.str("DISCERN_RADARR_QUALITY_PROFILE", "Any"),
		TMDbToken:            r.secret("DISCERN_TMDB_TOKEN"),

		Username: r.str("DISCERN_USERNAME", ""),
		Password: r.secret("DISCERN_PASSWORD"),
		NoAuth:   r.boolean("DISCERN_INSECURE_NO_AUTH", false),

		APIKey:       r.secret("DISCERN_API_KEY"),
		SecureCookie: r.boolean("DISCERN_SECURE_COOKIE", false),
	}
	// Folders are made absolute: the staging path is handed to Radarr, which
	// can't resolve a path relative to Discern's working directory.
	if strings.EqualFold(c.DiscDBURL, "off") {
		c.DiscDBURL = ""
	} else if !strings.HasPrefix(c.DiscDBURL, "https://") {
		r.fail("DISCERN_DISCDB_URL must be an https:// address, or off")
	}
	c.DataDir = r.abs("DISCERN_DATA_DIR", c.DataDir)
	c.StagingDir = r.abs("DISCERN_STAGING_DIR", c.StagingDir)
	if c.LibraryDir != "" {
		c.LibraryDir = r.abs("DISCERN_LIBRARY_DIR", c.LibraryDir)
	}
	if c.MakeMKVDir == "" {
		c.MakeMKVDir = filepath.Join(c.DataDir, "makemkv")
	}
	c.MakeMKVDir = r.abs("DISCERN_MAKEMKV_DIR", c.MakeMKVDir)
	// Radarr usually sees the staging folder at the same path; set this when
	// its container mounts it elsewhere. It must be absolute: Radarr has no
	// idea of Discern's working directory.
	c.RadarrStagingDir = r.str("DISCERN_RADARR_STAGING_DIR", filepath.ToSlash(c.StagingDir))
	if !strings.HasPrefix(c.RadarrStagingDir, "/") && !filepath.IsAbs(filepath.FromSlash(c.RadarrStagingDir)) {
		r.fail("DISCERN_RADARR_STAGING_DIR must be an absolute path, as Radarr sees it (got %q)", c.RadarrStagingDir)
	}

	// Each import target is optional, but Discern needs one (decisions D96,
	// D97). Radarr's settings come all or none: some of them set is a
	// mistake, not a choice.
	radarr := map[string]string{
		"DISCERN_RADARR_URL":         c.RadarrURL,
		"DISCERN_RADARR_API_KEY":     c.RadarrAPIKey,
		"DISCERN_RADARR_ROOT_FOLDER": c.RadarrRootFolder,
	}
	if c.RadarrURL != "" || c.RadarrAPIKey != "" || c.RadarrRootFolder != "" {
		for _, name := range []string{"DISCERN_RADARR_URL", "DISCERN_RADARR_API_KEY", "DISCERN_RADARR_ROOT_FOLDER"} {
			if radarr[name] == "" {
				r.fail("%s is required when any DISCERN_RADARR_ setting is set (Radarr's settings come all or none)", name)
			}
		}
	} else if c.LibraryDir == "" {
		r.fail("set up an import target: Radarr (DISCERN_RADARR_URL, DISCERN_RADARR_API_KEY, DISCERN_RADARR_ROOT_FOLDER), or a library folder (DISCERN_LIBRARY_DIR), or both")
	}
	if !c.NoAuth {
		r.require("DISCERN_USERNAME", c.Username)
		r.require("DISCERN_PASSWORD", c.Password)
		if c.Password != "" && len(c.Password) < 12 {
			r.fail("DISCERN_PASSWORD must be at least 12 characters")
		}
	}
	if c.APIKey != "" && len(c.APIKey) < 24 {
		r.fail("DISCERN_API_KEY must be at least 24 characters")
	}
	if len(c.Drives) == 0 {
		r.fail("DISCERN_DRIVES lists no drives")
	}
	if c.DrivePoll < 500*time.Millisecond {
		r.fail("DISCERN_DRIVE_POLL must be at least 500ms")
	}
	if len(r.errs) > 0 {
		return Config{}, errors.Join(r.errs...)
	}
	return c, nil
}

// HasRadarr reports whether Radarr is set up as an import target.
func (c Config) HasRadarr() bool { return c.RadarrURL != "" }

// FromEnvironment loads from the real environment.
func FromEnvironment() (Config, error) { return Load(os.Getenv, os.ReadFile) }

// reader collects every problem instead of stopping at the first.
type reader struct {
	getenv   Getenv
	readFile ReadFile
	errs     []error
}

func (r *reader) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

func (r *reader) str(name, def string) string {
	if v := strings.TrimSpace(r.getenv(name)); v != "" {
		return v
	}
	return def
}

// secret reads NAME, or the file NAME_FILE points at. Setting both is an
// error: it would be unclear which one wins.
func (r *reader) secret(name string) string {
	v, file := r.getenv(name), r.getenv(name+"_FILE")
	switch {
	case v != "" && file != "":
		r.fail("set %s or %s_FILE, not both", name, name)
		return ""
	case file != "":
		b, err := r.readFile(file)
		if err != nil {
			r.fail("%s_FILE: %w", name, err)
			return ""
		}
		return strings.TrimRight(string(b), "\r\n")
	}
	return v
}

// abs makes a folder absolute, relative to the working directory.
func (r *reader) abs(name, p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		r.fail("%s: %v", name, err)
		return p
	}
	return a
}

func (r *reader) list(name, def string) []string {
	var out []string
	for _, p := range strings.Split(r.str(name, def), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (r *reader) duration(name string, def time.Duration) time.Duration {
	v := r.str(name, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.fail("%s: %q is not a duration like 2s or 500ms", name, v)
		return def
	}
	return d
}

func (r *reader) boolean(name string, def bool) bool {
	v := r.str(name, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail("%s: %q is not true or false", name, v)
		return def
	}
	return b
}

// eula reads the licence acceptance. Only "yes" accepts; anything else that
// is set ("true", "1", "y") is an error rather than a guess at what was
// meant.
func (r *reader) eula(name string) bool {
	switch v := r.str(name, ""); {
	case v == "":
		return false
	case strings.EqualFold(v, "yes"):
		return true
	default:
		r.fail("%s: set it to yes to accept MakeMKV's licence (got %q)", name, v)
		return false
	}
}

func (r *reader) require(name, v string) {
	if v == "" {
		r.fail("%s is required", name)
	}
}
