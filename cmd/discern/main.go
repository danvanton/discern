// Command discern is the Discern server: it watches optical drives, rips the
// chosen titles with MakeMKV and imports them into Radarr. Settings come from
// environment variables (internal/config).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/danvanton/discern/internal/app"
	"github.com/danvanton/discern/internal/config"
	"github.com/danvanton/discern/internal/discdb"
	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/importer"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/makemkv/install"
	"github.com/danvanton/discern/internal/metrics"
	"github.com/danvanton/discern/internal/poster"
	"github.com/danvanton/discern/internal/radarr"
	"github.com/danvanton/discern/internal/samefs"
	"github.com/danvanton/discern/internal/steps"
	"github.com/danvanton/discern/internal/store"
	"github.com/danvanton/discern/internal/tmdb"
	"github.com/danvanton/discern/internal/web"
)

// checkStagingFilesystem warns when staging and the library are on different
// filesystems. Then Radarr's "move" is a full copy of every rip (tens of
// gigabytes, possibly over the network) instead of an instant rename, and a
// long copy can outlast the import timeout. The Library target refuses to
// run then (decision D101): the Settings page and /readyz say why.
func checkStagingFilesystem(log *slog.Logger, staging, library string) {
	if library == "" {
		log.Info("DISCERN_LIBRARY_DIR is not set, so Discern can't check that staging and the library share a filesystem")
		return
	}
	same, err := samefs.Check(staging, library)
	switch {
	case err != nil:
		log.Warn("could not compare the staging and library filesystems", "err", err)
	case !same:
		log.Warn("staging and the library are on different filesystems: imports into Radarr copy the whole rip instead of moving it, and the Library target can't be used",
			"staging", staging, "library", library)
	}
}

// setUpMakeMKV installs the pinned MakeMKV release unless DISCERN_MAKEMKVCON
// names a makemkvcon to use instead (the fake, in development), writes the
// key into MakeMKV's settings, and returns the makemkvcon to run.
//
// It runs before the web server starts, so a container that can't install
// MakeMKV stops with the reason in its log, as a bad setting does, and
// Docker's restart policy tries again.
func setUpMakeMKV(ctx context.Context, log *slog.Logger, cfg config.Config) (makemkvcon, settingsPath string, err error) {
	makemkvcon = cfg.MakeMKVCon
	if makemkvcon != "" {
		log.Info("using the makemkvcon in DISCERN_MAKEMKVCON; Discern installs nothing", "path", makemkvcon)
	} else {
		pin, err := install.Pinned()
		if err != nil {
			return "", "", err
		}
		in := &install.Installer{Dir: cfg.MakeMKVDir, Release: pin, AcceptEULA: cfg.AcceptEULA, Arch: runtime.GOARCH}
		did, err := in.Ensure(ctx)
		if err != nil {
			return "", "", fmt.Errorf("MakeMKV %s: %w", pin.Version, err)
		}
		makemkvcon = in.Makemkvcon()
		if did {
			log.Info("MakeMKV installed", "version", pin.Version, "path", makemkvcon)
		} else {
			log.Info("MakeMKV is installed", "version", pin.Version)
		}
	}
	// MakeMKV's settings file: the key goes in now, the language choice
	// before each rip. This is the one place its path is worked out.
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("finding MakeMKV's settings: %w", err)
	}
	settingsPath = install.SettingsPath(home)
	if cfg.MakeMKVKey != "" {
		changed, err := install.WriteKey(settingsPath, cfg.MakeMKVKey)
		if err != nil {
			return "", "", fmt.Errorf("writing the MakeMKV key: %w", err)
		}
		if changed {
			log.Info("MakeMKV key saved in its settings")
		}
	}
	return makemkvcon, settingsPath, nil
}

// version is set at build time with -ldflags "-X main.version=v0.1.0".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		if os.Args[1] == "healthcheck" {
			os.Exit(healthcheck())
		}
		fmt.Fprintf(os.Stderr, "usage: discern [healthcheck]\nunknown command %q\n", os.Args[1])
		os.Exit(2)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("discern stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.FromEnvironment()
	if err != nil {
		return fmt.Errorf("settings:\n%w", err)
	}
	log.Info("starting", "version", version, "listen", cfg.Listen, "drives", cfg.Drives)

	// SIGTERM is what `docker stop` sends. On it: stop taking new work, let
	// running jobs stop at a safe point, then exit.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, dir := range []string{cfg.DataDir, cfg.StagingDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	checkStagingFilesystem(log, cfg.StagingDir, cfg.LibraryDir)
	st, err := store.Open(ctx, filepath.Join(cfg.DataDir, "discern.db"))
	if err != nil {
		return fmt.Errorf("opening the database: %w", err)
	}
	defer st.Close()

	// The import targets set up (decisions D96, D97): either may be absent.
	var (
		rc  *radarr.Client
		imp *importer.Radarr
		lib *importer.Library
	)
	if cfg.HasRadarr() {
		if rc, err = radarr.New(cfg.RadarrURL, cfg.RadarrAPIKey); err != nil {
			return err
		}
		imp, err = importer.NewRadarr(rc, importer.RadarrConfig{
			RootFolder:     cfg.RadarrRootFolder,
			QualityProfile: cfg.RadarrQualityProfile,
			Staging:        importer.PathMap{Local: cfg.StagingDir, Remote: cfg.RadarrStagingDir},
			Library:        importer.PathMap{Local: cfg.LibraryDir, Remote: cfg.RadarrRootFolder},
		})
		if err != nil {
			return err
		}
	}
	if cfg.LibraryDir != "" {
		lib = &importer.Library{Dir: cfg.LibraryDir, Log: log}
	}
	makemkvcon, makemkvSettings, err := setUpMakeMKV(ctx, log, cfg)
	if err != nil {
		if ctx.Err() != nil {
			// Stopped mid-install (docker stop): an interruption, not a
			// failure. The next start installs from scratch.
			log.Info("stopped while installing MakeMKV; the install starts again at the next start")
			return nil
		}
		return err
	}
	runner := makemkv.NewRunner(makemkvcon)
	tracker := drive.NewTracker()
	jobSteps := steps.New(runner, imp, lib)
	jobSteps.Tray = tracker
	jobSteps.Log = log
	jobSteps.WaitReady = func(ctx context.Context, d string) error {
		return drive.WaitReady(ctx, d, 2*time.Minute, time.Second)
	}
	engine := jobs.NewEngine(st, jobSteps, cfg.StagingDir, log)
	// The strategy history keys on MakeMKV's version (decision D66); a
	// makemkvcon from DISCERN_MAKEMKVCON has none Discern knows.
	if cfg.MakeMKVCon == "" {
		if pin, err := install.Pinned(); err == nil {
			engine.MakeMKVVersion = pin.Version
		}
	}

	a := app.New(ctx, st, engine, rc, log)
	a.Drives, a.MakeMKVCon = cfg.Drives, makemkvcon
	// A job takes the target chosen on the Settings page when it is approved
	// (decision D104), and not for a film the target already has (D105).
	a.LibraryDir, a.StagingDir, a.SameFilesystem = cfg.LibraryDir, cfg.StagingDir, samefs.Check
	engine.Target, engine.Has = a.Target, jobSteps.Has
	a.ExtrasFolder = jobSteps.ExtrasFolder
	if lib != nil {
		lib.Naming = a.Naming
	}
	// One movie search (decision D98): Radarr's lookup, else TMDb's with a
	// token, else TheDiscDB's film list, which names only the films it has
	// discs of and doesn't identify a disc by its name.
	switch {
	case rc != nil:
		s := importer.RadarrSearch{Client: rc}
		a.UseSearch(s, app.SearchRadarr)
		jobSteps.Search = s
		if cfg.TMDbToken != "" {
			log.Info("DISCERN_TMDB_TOKEN isn't used: Radarr's lookup is the movie search while Radarr is set up")
		}
	case cfg.TMDbToken != "":
		tc, err := tmdb.New(tmdb.DefaultBase, cfg.TMDbToken)
		if err != nil {
			return err
		}
		a.UseSearch(tc, app.SearchTMDb)
		jobSteps.Search = tc
	default:
		log.Info("no Radarr or TMDb token: movies are found in TheDiscDB's film list alone, without posters; a film it doesn't know is typed in by title and year")
	}
	// Whether to eject is on the Settings page now (decision D25).
	a.Eject = drive.Eject
	// DISCERN_EJECT is gone, but its value is kept once: it becomes the
	// Settings page's starting value if eject was never saved there.
	if v := os.Getenv("DISCERN_EJECT"); v != "" {
		eject, perr := strconv.ParseBool(v)
		seeded := false
		if perr == nil {
			if seeded, err = st.SeedEject(ctx, eject); err != nil {
				return fmt.Errorf("saving DISCERN_EJECT as a setting: %w", err)
			}
		}
		log.Warn("DISCERN_EJECT is no longer used: set eject on the Settings page", "copied_to_settings", seeded)
	}
	// The language choice goes into MakeMKV's settings before each rip, when
	// Discern installed MakeMKV; not for a makemkvcon given by DISCERN_MAKEMKVCON.
	if cfg.MakeMKVCon == "" {
		a.MakeMKVSettings = makemkvSettings
	}
	jobSteps.BeforeRip = a.ApplyLanguages
	jobSteps.Trimmed = a.LanguagesChosen
	jobSteps.DiscRead = a.DiscRead
	// The select step: TheDiscDB's index (a.Catalog, set below) and the
	// auto-import mode.
	a.ConnectSelect(jobSteps)
	// Verify reads each rip's tracks with mkvmerge, which the image has.
	if bin, err := exec.LookPath("mkvmerge"); err == nil {
		// One read serves both: Verify checks the tracks, and the import
		// tells Radarr the file's audio languages.
		tracks := steps.Remembered(steps.Mkvmerge(bin))
		jobSteps.Tracks = tracks
		// The Backup + remux strategy builds its MKVs with it too (D64-D70).
		jobSteps.Mkvmerge = bin
		jobSteps.Languages = a.Languages
		if imp != nil {
			imp.Log = log
			imp.AudioLanguages = func(ctx context.Context, file string) ([]string, error) {
				t, err := tracks(ctx, file)
				return t.AudioLanguages, err
			}
		}
	} else {
		log.Warn("mkvmerge not found: rips are checked by size only, not for missing audio, Radarr isn't told their languages, and a stalled rip can't fall back to backup + remux")
	}
	// The redesigned pages (decisions D23, D29-D31): posters cached in the
	// config folder, the trays' states, and each rip's speeds.
	a.Posters = poster.New(filepath.Join(cfg.DataDir, "posters"), a.PosterURL, log)
	a.Trays = tracker
	a.TrayGeneration = tracker.Generation
	runner.OnLive = a.SetLive
	runner.OnScan = a.SetScan
	// A stalled rip's evidence, offered from the failure page (decision D37).
	jobSteps.Diagnostics = filepath.Join(cfg.DataDir, "diagnostics")
	jobSteps.Secrets = []string{cfg.MakeMKVKey}
	a.DiagnosticsDir = jobSteps.Diagnostics
	// TheDiscDB's disc data (decision D38): the last good copy at once, then
	// a refresh every day in the background. Discern works without it.
	catalog := discdb.NewCatalog(cfg.DiscDBURL, filepath.Join(cfg.DataDir, "discdb"), log)
	if err := catalog.LoadLocal(); err != nil {
		log.Warn("the saved disc index can't be used; a fresh one is downloaded", "err", err)
	}
	a.Catalog = catalog
	go catalog.Run(ctx)
	if err := a.Resume(ctx); err != nil {
		return fmt.Errorf("resuming jobs: %w", err)
	}

	watcher := &drive.Watcher{Drives: cfg.Drives, Every: cfg.DrivePoll, OnDisc: a.OnDisc, OnRemoved: a.OnDiscRemoved, Tracker: tracker, Log: log}
	go watcher.Run(ctx)

	handler, err := web.New(a, web.Options{
		Username: cfg.Username, Password: cfg.Password, NoAuth: cfg.NoAuth, Version: version, Log: log,
		Sessions: st, APIKey: cfg.APIKey, SecureCookie: cfg.SecureCookie,
		Metrics: metrics.Handler(st, a, version, engine.MakeMKVVersion, log),
	})
	if err != nil {
		return err
	}
	if cfg.NoAuth {
		log.Warn("the web UI has no login (DISCERN_INSECURE_NO_AUTH): use this for development only")
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Info("web UI listening", "addr", cfg.Listen)

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("web server: %w", err)
		}
	}

	// Stop the web UI first, so nobody starts new work, then wait for the
	// running jobs. They were told to stop when ctx ended: a rip stops and
	// resumes at the next start, and an import finishes.
	//
	// The whole shutdown fits in 8 s, inside the 10 s Docker allows after
	// SIGTERM before it kills the container. A job that isn't done by then is
	// safe to cut off: its state is saved, and it resumes at the next start.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Warn("web server shutdown", "err", err)
	}
	if !a.Wait(6 * time.Second) {
		log.Warn("some jobs were still running at exit; they resume at the next start")
	}
	log.Info("stopped")
	return nil
}
