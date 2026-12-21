package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/settings"
)

// A disc goes into the library instead of Radarr once Library is chosen on
// the Settings page, and keeps that target (decisions D96, D104); a second
// copy of the same film is refused at approval (D105).
func TestADiscGoesIntoTheLibrary(t *testing.T) {
	w := newWorld(t, 0, "")
	ctx := context.Background()
	if got, _ := w.app.Target(ctx); got != jobs.TargetRadarr {
		t.Errorf("with both set up and nothing saved the target is %q, want radarr", got)
	}
	if err := w.app.SaveSettings(ctx, settings.Settings{Target: jobs.TargetLibrary, Naming: settings.NamingJellyfin}); err != nil {
		t.Fatal(err)
	}
	j, err := w.app.DiscInserted(ctx, "/dev/sr0")
	if err != nil {
		t.Fatal(err)
	}
	waiting := w.waitFor(t, j.ID, jobs.NeedsYou)
	if err := w.app.Approve(ctx, j.ID, jobs.Approval{Titles: waiting.Titles, Strategy: jobs.Direct}); err != nil {
		t.Fatal(err)
	}
	done := w.waitFor(t, j.ID, jobs.Done)
	if done.Target != jobs.TargetLibrary {
		t.Errorf("target %q", done.Target)
	}
	name := "The Matrix (1999) [tmdbid-603]"
	if fi, err := os.Stat(filepath.Join(w.library, name, name+".mkv")); err != nil || fi.Size() == 0 {
		t.Fatalf("the film isn't in the library: %v", err)
	}
	if len(w.radarr.Imports()) != 0 {
		t.Error("Radarr was asked to import")
	}

	// The same film again: refused before the rip.
	j2, err := w.app.DiscInserted(ctx, "/dev/sr0")
	if err != nil {
		t.Fatal(err)
	}
	waiting = w.waitFor(t, j2.ID, jobs.NeedsYou)
	if waiting.Selection == nil || !strings.Contains(waiting.Selection.Has, "the library already has The Matrix (1999)") {
		t.Errorf("selection = %+v", waiting.Selection)
	}
	if err := w.app.Approve(ctx, j2.ID, jobs.Approval{Titles: waiting.Titles, Strategy: jobs.Direct}); !errors.Is(err, jobs.ErrTargetHasMovie) {
		t.Errorf("approved a second copy: %v", err)
	}
}

// A target that isn't ready can't be chosen, and the one saved stops jobs
// when it stops being ready (decisions D96, D101).
func TestTargetReadiness(t *testing.T) {
	w := newWorld(t, 0, "")
	ctx := context.Background()
	w.app.SameFilesystem = func(a, b string) (bool, error) { return false, nil }
	err := w.app.SaveSettings(ctx, settings.Settings{Target: jobs.TargetLibrary})
	if err == nil || !strings.Contains(err.Error(), "different filesystems") {
		t.Errorf("saved a library on another filesystem: %v", err)
	}
	for _, o := range w.app.TargetOptions() {
		if o.Ready != (o.Target == jobs.TargetRadarr) {
			t.Errorf("option %+v", o)
		}
	}
	// Saved while ready, then the mount changes: the page can still be
	// saved, but new jobs can't take the target.
	w.app.SameFilesystem = func(a, b string) (bool, error) { return true, nil }
	if err := w.app.SaveSettings(ctx, settings.Settings{Target: jobs.TargetLibrary}); err != nil {
		t.Fatal(err)
	}
	w.app.SameFilesystem = func(a, b string) (bool, error) { return false, nil }
	w.app.libOK = time.Time{} // a pass is kept a minute
	if err := w.app.SaveSettings(ctx, settings.Settings{Target: jobs.TargetLibrary, Eject: true}); err != nil {
		t.Errorf("re-saving the page refused: %v", err)
	}
	if _, err := w.app.Target(ctx); err == nil {
		t.Error("a target that isn't ready was handed to a job")
	}
	// No library folder at all.
	w.app.LibraryDir, w.app.libOK = "", time.Time{}
	if err := w.app.TargetReady(jobs.TargetLibrary); err == nil || !strings.Contains(err.Error(), "DISCERN_LIBRARY_DIR") {
		t.Errorf("no folder: %v", err)
	}
	// Library only: it's the default without a saved choice.
	w.app.LibraryDir, w.app.radarr = w.library, nil
	if got := w.app.CurrentTarget(settings.Settings{}); got != jobs.TargetLibrary {
		t.Errorf("library only: default %q", got)
	}
	if err := w.app.TargetReady(jobs.TargetRadarr); err == nil {
		t.Error("Radarr ready without a client")
	}
	for _, c := range w.app.Health(ctx) {
		if c.Name == "radarr" {
			t.Error("health checks a Radarr that isn't set up")
		}
	}
}

// /readyz checks the library only while it is where rips go (review
// finding 1): a library folder set for the filesystem check alone doesn't
// make Discern unready.
func TestHealthChecksTheLibraryOnlyAsTheTarget(t *testing.T) {
	w := newWorld(t, 0, "")
	ctx := context.Background()
	w.app.SameFilesystem = func(a, b string) (bool, error) { return false, nil }
	for _, c := range w.app.Health(ctx) {
		if c.Name == "library" {
			t.Errorf("checked the library while Radarr is the target: %+v", c)
		}
	}
	w.app.SameFilesystem = func(a, b string) (bool, error) { return true, nil }
	if err := w.app.SaveSettings(ctx, settings.Settings{Target: jobs.TargetLibrary}); err != nil {
		t.Fatal(err)
	}
	w.app.SameFilesystem, w.app.libOK = func(a, b string) (bool, error) { return false, nil }, time.Time{}
	found := false
	for _, c := range w.app.Health(ctx) {
		if c.Name == "library" {
			found = true
			if c.OK {
				t.Errorf("a library on another filesystem passed: %+v", c)
			}
		}
	}
	if !found {
		t.Error("the library target isn't checked")
	}
}

// With nothing saved, the page posts the target it shows: that saves
// nothing (so Radarr set up later becomes the default), and isn't refused
// when that target isn't ready (review findings 2 and 4).
func TestSavingTheShownTargetKeepsItUnsaved(t *testing.T) {
	w := newWorld(t, 0, "")
	ctx := context.Background()
	w.app.radarr = nil // library only: the page shows Library chosen
	w.app.SameFilesystem = func(a, b string) (bool, error) { return false, nil }
	if err := w.app.SaveSettings(ctx, settings.Settings{Target: jobs.TargetLibrary, Eject: true}); err != nil {
		t.Fatalf("saving the page with the shown target refused: %v", err)
	}
	if st, _ := w.app.Settings(ctx); st.Target != "" || !st.Eject {
		t.Errorf("saved %+v; want eject saved and no target", st)
	}
}

// A library check that passed is kept a minute: each one writes a file in
// the library (review finding 3).
func TestLibraryCheckIsKept(t *testing.T) {
	w := newWorld(t, 0, "")
	calls := 0
	w.app.SameFilesystem = func(a, b string) (bool, error) { calls++; return true, nil }
	for range 3 {
		if err := w.app.TargetReady(jobs.TargetLibrary); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Errorf("checked %d times", calls)
	}
}
