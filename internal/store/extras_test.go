package store

import (
	"errors"
	"slices"
	"testing"

	"github.com/danvanton/discern/internal/jobs"
)

// A job's extras are saved by Move, and their results by SaveExtras while it
// rips them, and only then.
func TestSaveExtras(t *testing.T) {
	s, _ := openTest(t)
	j, _ := s.CreateJob(ctx, "/dev/sr0")
	if got, _ := s.Job(ctx, j.ID); got.Extras != nil {
		t.Errorf("a new job has extras: %v", got.Extras)
	}
	j.Extras = []jobs.Extra{{Title: 3, Name: "Trailer", Kind: jobs.Trailers}, {Title: 4, Name: "é: Making Of", Kind: jobs.OtherExtras}}
	if err := s.Move(ctx, j, jobs.Scanning, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Job(ctx, j.ID)
	if !slices.Equal(got.Extras, j.Extras) {
		t.Errorf("read back %+v", got.Extras)
	}

	settled := slices.Clone(j.Extras)
	settled[0].Result = jobs.ExtraKept
	settled[1].Result, settled[1].Why = jobs.ExtraFailed, "read error"
	j.Extras, j.Failure = settled, &jobs.Failure{Diagnostics: "bundle"}
	if err := s.SaveExtras(ctx, j); !errors.Is(err, jobs.ErrConflict) {
		t.Errorf("saved while scanning: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE jobs SET state = ? WHERE id = ?`, jobs.RippingExtras, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveExtras(ctx, j); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Job(ctx, j.ID); !slices.Equal(got.Extras, settled) || got.Failure == nil || got.Failure.Diagnostics != "bundle" {
		t.Errorf("read back %+v, failure %+v", got.Extras, got.Failure)
	}
}
