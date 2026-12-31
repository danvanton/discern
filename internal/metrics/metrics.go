// Package metrics serves Discern's numbers in Prometheus's text format
// (DESIGN section 12, decisions D117-D119).
//
// Nothing is counted as it happens. At each scrape the collector reads the
// jobs' saved history and works the numbers out from it, so they are right
// after a restart and include every disc since the first. Only what no
// database holds comes from memory: the drives' states and a running rip's
// speeds.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// History is the saved past the totals are worked out from (store.Store).
type History interface {
	Transitions(ctx context.Context) ([]jobs.Transition, error)
	StateCounts(ctx context.Context) (map[jobs.State]int, error)
	AttemptCounts(ctx context.Context) (map[jobs.Attempt]int, error)
}

// Drives says what each drive is doing now (app.App).
type Drives interface {
	DriveList() []string
	DriveState(drive string) drive.State
	DriveLost(drive string) uint64
	Live(drive string) (makemkv.Live, bool)
}

// Handler serves the metrics. When the history can't be read it answers
// 500 with no numbers, rather than some of them: the scrape counts as down.
func Handler(h History, d Drives, version, makemkvVersion string, log *slog.Logger) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(&collector{h, d, version, makemkvVersion})
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)})
}

type collector struct {
	history          History
	drives           Drives
	version, makemkv string
}

// scrapeTimeout bounds reading the history: Prometheus gives a scrape 10 s
// unless told otherwise.
const scrapeTimeout = 8 * time.Second

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("discern_"+name, help, labels, nil)
}

var (
	buildInfo   = desc("build_info", "Discern's version and the MakeMKV version it installed; always 1.", "version", "makemkv")
	jobsCurrent = desc("jobs_current", "Jobs in each state now.", "state")
	jobsTotal   = desc("jobs_total", "How often a job ended done, failed or cancelled. A failed job that is retried ends again.", "result")
	failures    = desc("job_failures_total", "Failed jobs by kind of failure.", "kind")
	selections  = desc("selections_total", "Discs whose titles were chosen, by the selector's confidence and whether Discern went on by itself (auto) or asked.", "confidence", "action")
	attempts    = desc("rip_attempts_total", "Rip attempts by strategy (direct or backup) and result (ok, stalled or failed).", "strategy", "result")
	driveState  = desc("drive_state", "1 for the state each drive is in, 0 for the others; unknown means it can't be read.", "drive", "state")
	driveLost   = desc("drive_lost_total", "How often a drive stopped answering since Discern started, as when its USB connection drops.", "drive")
	readRate    = desc("rip_read_bytes_per_second", "What the running rip reads from the disc, averaged over the last minute.", "drive")
	writeRate   = desc("rip_write_bytes_per_second", "What the running rip writes, averaged over the last minute.", "drive")

	stepDuration = prometheus.HistogramOpts{
		Name: "discern_step_duration_seconds",
		Help: "How long each finished step took, a restart in the middle included.",
		// Seconds for a check or an import, hours for a UHD rip.
		Buckets: []float64{1, 10, 60, 300, 900, 1800, 3600, 7200, 14400},
	}
)

// Describe sends no descriptions, which makes this an "unchecked"
// collector: what it exports is checked at each scrape instead.
func (c *collector) Describe(chan<- *prometheus.Desc) {}

func (c *collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), scrapeTimeout)
	defer cancel()
	moves, err := c.history.Transitions(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(jobsTotal, err)
		return
	}
	states, err := c.history.StateCounts(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(jobsCurrent, err)
		return
	}
	tries, err := c.history.AttemptCounts(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(attempts, err)
		return
	}

	ch <- prometheus.MustNewConstMetric(buildInfo, prometheus.GaugeValue, 1, c.version, orUnknown(c.makemkv))
	for _, s := range jobs.AllStates() {
		ch <- prometheus.MustNewConstMetric(jobsCurrent, prometheus.GaugeValue, float64(states[s]), string(s))
	}
	c.collectHistory(ch, moves)
	c.collectAttempts(ch, tries)
	c.collectDrives(ch)
}

// counts are a counter's values by its labels. Label sets known beforehand
// start at 0: Prometheus can't see a counter's first step up if the series
// only appears with it.
type counts map[[2]string]int

func (n counts) send(ch chan<- prometheus.Metric, d *prometheus.Desc, labels int) {
	for k, v := range n {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, float64(v), k[:labels]...)
	}
}

func (c *collector) collectHistory(ch chan<- prometheus.Metric, moves []jobs.Transition) {
	ended := counts{{string(jobs.Done)}: 0, {string(jobs.Failed)}: 0, {string(jobs.Cancelled)}: 0}
	kinds := counts{}
	chosen := counts{}
	for _, conf := range []jobs.Confidence{jobs.High, jobs.Medium, jobs.Low} {
		chosen[[2]string{string(conf), "auto"}] = 0
		chosen[[2]string{string(conf), "asked"}] = 0
	}
	steps := prometheus.NewHistogramVec(stepDuration, []string{"step"})
	for _, m := range moves {
		// A job's film is in once its import ends, with extras to come or
		// not. Counting that, not the end of its extras, counts a job once
		// however often its extras are tried again.
		switch {
		case m.From == jobs.Importing && m.To == jobs.RippingExtras:
			ended[[2]string{string(jobs.Done)}]++
		case m.From == jobs.RippingExtras:
		case m.To.Terminal() || m.To == jobs.Failed:
			ended[[2]string{string(m.To)}]++
		}
		if m.To == jobs.Failed {
			kinds[[2]string{orUnknown(m.Detail)}]++
		}
		if m.From == jobs.Selecting {
			switch m.To {
			case jobs.Ripping:
				chosen[[2]string{orUnknown(m.Detail), "auto"}]++
			case jobs.NeedsYou:
				chosen[[2]string{orUnknown(m.Detail), "asked"}]++
			}
		}
		if finished(m.From, m.To) {
			steps.WithLabelValues(string(m.From)).Observe(max(0, m.After.Seconds()))
		}
	}
	ended.send(ch, jobsTotal, 1)
	kinds.send(ch, failures, 1)
	chosen.send(ch, selections, 2)
	steps.Collect(ch)
}

// finished reports whether a move ends a step that did its work. A step that
// failed, stalled, was cancelled or was skipped (a rip sent straight to the
// backup by the strategy history) says nothing about how long it takes, and
// waiting for the user or for a set's other discs isn't a step.
func finished(from, to jobs.State) bool {
	switch from {
	case jobs.Ripping:
		return to == jobs.Verifying
	case jobs.BackingUp:
		return to == jobs.Remuxing
	case jobs.Scanning, jobs.Identifying, jobs.Selecting, jobs.Remuxing, jobs.Verifying, jobs.Joining, jobs.Importing, jobs.RippingExtras:
		return to != jobs.Failed && to != jobs.Cancelled
	}
	return false
}

func (c *collector) collectAttempts(ch chan<- prometheus.Metric, tries map[jobs.Attempt]int) {
	n := counts{}
	for _, s := range []jobs.Strategy{jobs.Direct, jobs.Backup} {
		for _, r := range []string{jobs.AttemptOK, jobs.AttemptStalled, jobs.AttemptFailed} {
			n[[2]string{string(s), r}] = 0
		}
	}
	for a, times := range tries {
		if a.Strategy == jobs.Unset {
			a.Strategy = jobs.Direct // how migration 006 first stored it
		}
		n[[2]string{string(a.Strategy), a.Result}] += times
	}
	n.send(ch, attempts, 2)
}

func (c *collector) collectDrives(ch chan<- prometheus.Metric) {
	drives := slices.Clone(c.drives.DriveList())
	slices.Sort(drives)
	for _, d := range slices.Compact(drives) { // one listed twice would be a duplicate series
		now := c.drives.DriveState(d)
		for _, s := range []drive.State{drive.Unknown, drive.NoDisc, drive.TrayOpen, drive.NotReady, drive.DiscOK} {
			v := 0.0
			if s == now {
				v = 1
			}
			ch <- prometheus.MustNewConstMetric(driveState, prometheus.GaugeValue, v, d, strings.ReplaceAll(s.String(), " ", "_"))
		}
		ch <- prometheus.MustNewConstMetric(driveLost, prometheus.CounterValue, float64(c.drives.DriveLost(d)), d)
		// Only while a rip runs: no rip isn't a rip at 0 bytes a second.
		if l, ok := c.drives.Live(d); ok {
			ch <- prometheus.MustNewConstMetric(writeRate, prometheus.GaugeValue, l.WriteRate, d)
			if l.ReadKnown {
				ch <- prometheus.MustNewConstMetric(readRate, prometheus.GaugeValue, l.ReadRate, d)
			}
		}
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
