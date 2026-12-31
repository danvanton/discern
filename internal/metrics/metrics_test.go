package metrics

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type fakeHistory struct {
	moves  []jobs.Transition
	states map[jobs.State]int
	tries  map[jobs.Attempt]int
	fail   string // the read that fails
}

func (f *fakeHistory) err(what string) error {
	if f.fail == what {
		return errors.New("the disk is gone")
	}
	return nil
}
func (f *fakeHistory) Transitions(context.Context) ([]jobs.Transition, error) {
	return f.moves, f.err("moves")
}
func (f *fakeHistory) StateCounts(context.Context) (map[jobs.State]int, error) {
	return f.states, f.err("states")
}
func (f *fakeHistory) AttemptCounts(context.Context) (map[jobs.Attempt]int, error) {
	return f.tries, f.err("tries")
}

type fakeDrives struct {
	list  []string
	state drive.State
	live  *makemkv.Live
}

func (f fakeDrives) DriveList() []string           { return f.list }
func (f fakeDrives) DriveState(string) drive.State { return f.state }
func (f fakeDrives) DriveLost(string) uint64       { return 3 }
func (f fakeDrives) Live(string) (makemkv.Live, bool) {
	if f.live == nil {
		return makemkv.Live{}, false
	}
	return *f.live, true
}

// sample is a history with one of everything the collector tells apart.
func sample() *fakeHistory {
	return &fakeHistory{
		moves: []jobs.Transition{
			{To: jobs.Detected},
			{From: jobs.Detected, To: jobs.Scanning, After: time.Hour}, // no step
			{From: jobs.Scanning, To: jobs.Identifying, After: 250 * time.Second},
			{From: jobs.Selecting, To: jobs.NeedsYou, Detail: "medium"},
			{From: jobs.NeedsYou, To: jobs.Ripping, After: 9 * time.Hour}, // waiting is no step
			{From: jobs.Ripping, To: jobs.Stalled, After: 4 * time.Minute},
			{From: jobs.Stalled, To: jobs.BackingUp},
			{From: jobs.BackingUp, To: jobs.NeedsYou, After: time.Second}, // no room
			{From: jobs.BackingUp, To: jobs.Remuxing, After: 90 * time.Minute},
			{From: jobs.Verifying, To: jobs.WaitingForSet, After: 3 * time.Second},
			{From: jobs.WaitingForSet, To: jobs.Joining, After: 5 * time.Hour},
			{From: jobs.Importing, To: jobs.Done, After: -time.Second}, // the clock was set back
			{From: jobs.Scanning, To: jobs.Failed, Detail: jobs.KindScanIncomplete, After: time.Hour},
			{From: jobs.Verifying, To: jobs.Failed, After: time.Hour}, // from before the detail was kept
			{From: jobs.Failed, To: jobs.Cancelled},
			{From: jobs.Selecting, To: jobs.Ripping, Detail: "high"},
			{From: jobs.Selecting, To: jobs.Cancelled, Detail: "", After: time.Hour},
			{From: jobs.Ripping, To: jobs.BackingUp, After: time.Millisecond}, // skipped
			{From: jobs.Ripping, To: jobs.Verifying, After: 58 * time.Minute},
		},
		states: map[jobs.State]int{jobs.NeedsYou: 2, jobs.Done: 9},
		tries: map[jobs.Attempt]int{
			{Result: jobs.AttemptOK}:                             4,
			{Strategy: jobs.Direct, Result: jobs.AttemptOK}:      5,
			{Strategy: jobs.Backup, Result: jobs.AttemptStalled}: 1,
		},
	}
}

func newCollector(h History, d Drives) *collector { return &collector{h, d, "v1.2.3", ""} }

func TestCollect(t *testing.T) {
	c := newCollector(sample(), fakeDrives{list: []string{"/dev/sr0", "/dev/sr0"}, state: drive.TrayOpen,
		live: &makemkv.Live{ReadRate: 18e6, WriteRate: 13e6, ReadKnown: true}})
	want := `
# HELP discern_build_info Discern's version and the MakeMKV version it installed; always 1.
# TYPE discern_build_info gauge
discern_build_info{makemkv="unknown",version="v1.2.3"} 1
# HELP discern_drive_lost_total How often a drive stopped answering since Discern started, as when its USB connection drops.
# TYPE discern_drive_lost_total counter
discern_drive_lost_total{drive="/dev/sr0"} 3
# HELP discern_drive_state 1 for the state each drive is in, 0 for the others; unknown means it can't be read.
# TYPE discern_drive_state gauge
discern_drive_state{drive="/dev/sr0",state="disc_ready"} 0
discern_drive_state{drive="/dev/sr0",state="no_disc"} 0
discern_drive_state{drive="/dev/sr0",state="not_ready"} 0
discern_drive_state{drive="/dev/sr0",state="tray_open"} 1
discern_drive_state{drive="/dev/sr0",state="unknown"} 0
# HELP discern_job_failures_total Failed jobs by kind of failure.
# TYPE discern_job_failures_total counter
discern_job_failures_total{kind="scan-incomplete"} 1
discern_job_failures_total{kind="unknown"} 1
# HELP discern_jobs_total How often a job ended done, failed or cancelled. A failed job that is retried ends again.
# TYPE discern_jobs_total counter
discern_jobs_total{result="cancelled"} 2
discern_jobs_total{result="done"} 1
discern_jobs_total{result="failed"} 2
# HELP discern_rip_attempts_total Rip attempts by strategy (direct or backup) and result (ok, stalled or failed).
# TYPE discern_rip_attempts_total counter
discern_rip_attempts_total{result="failed",strategy="backup"} 0
discern_rip_attempts_total{result="failed",strategy="direct"} 0
discern_rip_attempts_total{result="ok",strategy="backup"} 0
discern_rip_attempts_total{result="ok",strategy="direct"} 9
discern_rip_attempts_total{result="stalled",strategy="backup"} 1
discern_rip_attempts_total{result="stalled",strategy="direct"} 0
# HELP discern_rip_read_bytes_per_second What the running rip reads from the disc, averaged over the last minute.
# TYPE discern_rip_read_bytes_per_second gauge
discern_rip_read_bytes_per_second{drive="/dev/sr0"} 1.8e+07
# HELP discern_rip_write_bytes_per_second What the running rip writes, averaged over the last minute.
# TYPE discern_rip_write_bytes_per_second gauge
discern_rip_write_bytes_per_second{drive="/dev/sr0"} 1.3e+07
# HELP discern_selections_total Discs whose titles were chosen, by the selector's confidence and whether Discern went on by itself (auto) or asked.
# TYPE discern_selections_total counter
discern_selections_total{action="asked",confidence="high"} 0
discern_selections_total{action="asked",confidence="low"} 0
discern_selections_total{action="asked",confidence="medium"} 1
discern_selections_total{action="auto",confidence="high"} 1
discern_selections_total{action="auto",confidence="low"} 0
discern_selections_total{action="auto",confidence="medium"} 0
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), "discern_build_info", "discern_drive_lost_total",
		"discern_drive_state", "discern_job_failures_total", "discern_jobs_total", "discern_rip_attempts_total",
		"discern_rip_read_bytes_per_second", "discern_rip_write_bytes_per_second", "discern_selections_total"); err != nil {
		t.Error(err)
	}
	if n := testutil.CollectAndCount(c, "discern_jobs_current"); n != len(jobs.AllStates()) {
		t.Errorf("%d states exported, want all %d", n, len(jobs.AllStates()))
	}
	if problems, err := testutil.CollectAndLint(c); err != nil || len(problems) > 0 {
		t.Errorf("lint: %v, err %v", problems, err)
	}
}

// Only steps that did their work are timed: seconds by step.
func TestStepDurations(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(newCollector(sample(), fakeDrives{}))
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]float64{} // count and sum
	for _, f := range families {
		if f.GetName() == "discern_step_duration_seconds" {
			for _, m := range f.GetMetric() {
				h := m.GetHistogram()
				got[m.GetLabel()[0].GetValue()] = [2]float64{float64(h.GetSampleCount()), h.GetSampleSum()}
			}
		}
	}
	want := map[string][2]float64{"scanning": {1, 250}, "selecting": {2, 0}, "ripping": {1, 58 * 60},
		"backing_up": {1, 90 * 60}, "verifying": {1, 3}, "importing": {1, 0}}
	if len(got) != len(want) {
		t.Errorf("steps %v, want %v", got, want)
	}
	for step, w := range want {
		if got[step] != w {
			t.Errorf("%s: count and sum %v, want %v", step, got[step], w)
		}
	}
}

// Without a rip there are no speeds, and a read speed that can't be
// measured isn't shown as 0.
func TestSpeedsOnlyWhenKnown(t *testing.T) {
	names := []string{"discern_rip_read_bytes_per_second", "discern_rip_write_bytes_per_second"}
	if n := testutil.CollectAndCount(newCollector(sample(), fakeDrives{list: []string{"/dev/sr0"}}), names...); n != 0 {
		t.Errorf("no rip: %d speeds", n)
	}
	live := fakeDrives{list: []string{"/dev/sr0"}, live: &makemkv.Live{WriteRate: 1}}
	if n := testutil.CollectAndCount(newCollector(sample(), live), names[0]); n != 0 {
		t.Error("an unknown read speed was exported")
	}
}

// A history that can't be read fails the whole scrape: half the numbers
// would look like a fall in the counters.
func TestAFailedReadFailsTheScrape(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for fail, code := range map[string]int{"": 200, "moves": 500, "states": 500, "tries": 500} {
		h := sample()
		h.fail = fail
		rec := httptest.NewRecorder()
		Handler(h, fakeDrives{}, "v1", "2.1.0", log).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		if rec.Code != code || (code != 200) == strings.Contains(rec.Body.String(), "discern_jobs_total{") {
			t.Errorf("failing %q: %d\n%s", fail, rec.Code, rec.Body)
		}
	}
}

// Every metric the dashboard and the alerts in deploy/ ask for exists.
func TestDeployFilesUseRealMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(newCollector(sample(), fakeDrives{list: []string{"/dev/sr0"}, live: &makemkv.Live{ReadKnown: true}}))
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, f := range families {
		known[f.GetName()] = true
	}
	files, _ := filepath.Glob("../../deploy/grafana/*")
	if len(files) == 0 {
		t.Fatal("no files in deploy/grafana")
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		used := regexp.MustCompile(`discern_[a-z_]+`).FindAllString(string(b), -1)
		if len(used) == 0 {
			t.Errorf("%s uses no metrics", file)
		}
		for _, name := range used {
			base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(name, "_sum"), "_count"), "_bucket")
			if !known[base] {
				t.Errorf("%s uses %s, which Discern doesn't export", file, name)
			}
		}
	}
}

// A job with extras counts as done once, when its film is in: neither the end
// of the extras nor trying them again counts it again. Their time is a step.
func TestExtrasDontCountAJobTwice(t *testing.T) {
	h := &fakeHistory{moves: []jobs.Transition{
		{From: jobs.Importing, To: jobs.RippingExtras},
		{From: jobs.RippingExtras, To: jobs.Done, After: 20 * time.Minute},
		{From: jobs.Done, To: jobs.RippingExtras, After: time.Hour},
		{From: jobs.RippingExtras, To: jobs.Done, After: 5 * time.Minute},
		{From: jobs.Importing, To: jobs.Done},
	}}
	want := `
# HELP discern_jobs_total How often a job ended done, failed or cancelled. A failed job that is retried ends again.
# TYPE discern_jobs_total counter
discern_jobs_total{result="cancelled"} 0
discern_jobs_total{result="done"} 2
discern_jobs_total{result="failed"} 0
`
	c := newCollector(h, fakeDrives{})
	if err := testutil.CollectAndCompare(c, strings.NewReader(want), "discern_jobs_total"); err != nil {
		t.Error(err)
	}
	for from, want := range map[jobs.State]bool{jobs.RippingExtras: true, jobs.Done: false} {
		if finished(from, jobs.Done) != want {
			t.Errorf("finished(%s) = %v", from, !want)
		}
	}
}
