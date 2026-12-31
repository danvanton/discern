package web

import (
	"archive/zip"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/danvanton/discern/internal/app"
	"github.com/danvanton/discern/internal/discdb"
	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/settings"
)

// fakeBackend holds a few jobs and records what the UI asked it to do.
type fakeBackend struct {
	jobs          map[int64]*jobs.Job
	approved      []int
	movie         *jobs.Movie
	retried       int64
	scanned       string
	health        []app.Check
	failNext      error
	settings      *settings.Settings
	trial         jobs.TrialTally
	strategy      jobs.Strategy
	retriedBackup int64
	settingsErr   error
	posters       map[int]string // TMDb id → cached file
	recent        []int64        // RecentJobs' ids; nil means 3 and 4
	live          map[string]makemkv.Live
	scan          map[string]makemkv.ScanProgress
	trays         map[string]drive.State
	events        map[int64][]jobs.Event
	active        []int64 // the active jobs; 1 and 2 if nil
	discLangs     *settings.Languages
	searched      string
	bundles       map[string]string // diagnostics bundle name → folder
	discIndex     *discdb.Index
	edition       string
	part          *jobs.Part // the part the last approval gave
	targets       []app.TargetOption
	targetErr     error
	search        string       // MovieSearch's answer; app.SearchRadarr if empty
	extrasErr     error        // why extras can't be kept
	extras        []jobs.Extra // the extras the last approval gave
	retriedExtras int64
}

func (f *fakeBackend) ExtrasReady(jobs.Target) error { return f.extrasErr }
func (f *fakeBackend) RetryExtras(_ context.Context, id int64) error {
	f.retriedExtras = id
	return f.failNext
}

func (f *fakeBackend) MovieSearch() string { return cmp.Or(f.search, app.SearchRadarr) }

func newBackend() *fakeBackend {
	disc := &makemkv.Disc{Name: "Sample Movie", Volume: "SAMPLE", Titles: []makemkv.Title{
		{Index: 0, Duration: 118 * time.Minute, SizeBytes: 33 << 30, SourceFile: "00800.mpls", Chapters: 24,
			Streams: []makemkv.Stream{{Type: "Video", Codec: "HEVC", VideoSize: "3840x2160"}, {Type: "Audio", Lang: "eng"}}},
		{Index: 1, Duration: 22 * time.Minute, SizeBytes: 4 << 30, SourceFile: "00801.mpls", MakeMKVMainFeature: true},
	}}
	now := time.Now()
	return &fakeBackend{
		jobs: map[int64]*jobs.Job{
			1: {ID: 1, Drive: "/dev/sr0", State: jobs.NeedsYou, Disc: disc, Titles: []int{0},
				Movie: &jobs.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}, Note: "title 0 is the longest", UpdatedAt: now},
			2: {ID: 2, Drive: "/dev/sr1", State: jobs.Ripping, Disc: disc, Titles: []int{0}, Progress: 0.42, UpdatedAt: now},
			3: {ID: 3, Drive: "/dev/sr0", State: jobs.Failed, FailedIn: jobs.Verifying, Note: "verify failed: <b>boom</b>", UpdatedAt: now},
			4: {ID: 4, Drive: "/dev/sr0", State: jobs.Done, Disc: disc, UpdatedAt: now},
		},
		health: []app.Check{{Name: "database", OK: true, Detail: "open"}, {Name: "radarr", OK: true, Detail: "version 5"}},
	}
}

func (f *fakeBackend) Job(_ context.Context, id int64) (*jobs.Job, error) {
	if j, ok := f.jobs[id]; ok {
		return j, nil
	}
	return nil, jobs.ErrNotFound
}
func (f *fakeBackend) Events(_ context.Context, id int64) ([]jobs.Event, error) {
	if e, ok := f.events[id]; ok {
		return e, nil
	}
	return []jobs.Event{{To: jobs.Detected}, {From: jobs.Detected, To: jobs.Scanning}}, nil
}
func (f *fakeBackend) ActiveJobs(context.Context) ([]*jobs.Job, error) {
	ids := f.active
	if ids == nil {
		ids = []int64{1, 2}
	}
	var out []*jobs.Job
	for _, id := range ids {
		out = append(out, f.jobs[id])
	}
	return out, nil
}
func (f *fakeBackend) RecentJobs(context.Context, int) ([]*jobs.Job, error) {
	ids := f.recent
	if ids == nil {
		ids = []int64{3, 4}
	}
	var out []*jobs.Job
	for _, id := range ids {
		out = append(out, f.jobs[id])
	}
	return out, nil
}
func (f *fakeBackend) WaitingJobs(context.Context) ([]*jobs.Job, error) {
	var out []*jobs.Job
	for _, j := range f.jobs {
		if j.State == jobs.WaitingForSet || j.State == jobs.Joining {
			out = append(out, j)
		}
	}
	slices.SortFunc(out, func(a, b *jobs.Job) int { return int(a.ID - b.ID) })
	return out, nil
}
func (f *fakeBackend) DriveList() []string       { return []string{"/dev/sr0", "/dev/sr1"} }
func (f *fakeBackend) Pending(drive string) bool { return drive == "/dev/sr0" }
func (f *fakeBackend) DiscInserted(_ context.Context, d string) (*jobs.Job, error) {
	if f.failNext != nil {
		return nil, f.failNext
	}
	f.scanned = d
	return &jobs.Job{ID: 9}, nil
}
func (f *fakeBackend) Approve(_ context.Context, id int64, a jobs.Approval) error {
	if f.failNext != nil {
		return f.failNext
	}
	f.approved, f.movie, f.discLangs, f.strategy, f.part, f.edition = a.Titles, a.Movie, a.Languages, a.Strategy, a.Part, a.Edition
	f.extras = a.Extras
	return nil
}
func (f *fakeBackend) SetJobs(_ context.Context, set int64) ([]*jobs.Job, error) {
	var out []*jobs.Job
	for _, j := range f.jobs {
		if j.Part != nil && j.Part.Set == set {
			out = append(out, j)
		}
	}
	slices.SortFunc(out, func(a, b *jobs.Job) int { return a.Part.Number - b.Part.Number })
	return out, nil
}
func (f *fakeBackend) RetryWithBackup(_ context.Context, id int64) error {
	f.retriedBackup = id
	return f.failNext
}
func (f *fakeBackend) SearchMovies(_ context.Context, term string) ([]jobs.Movie, error) {
	f.searched = term
	if term == "broken" {
		return nil, errors.New("radarr is down")
	}
	if term == "spider" {
		return []jobs.Movie{{TMDbID: 559, Title: "Spider-Man 3", Year: 2007}, {TMDbID: 557, Title: "Spider-Man", Year: 2002}}, nil
	}
	return nil, nil
}
func (f *fakeBackend) Retry(_ context.Context, id int64) error { f.retried = id; return f.failNext }
func (f *fakeBackend) Cancel(context.Context, int64) error     { return f.failNext }
func (f *fakeBackend) LookupMovie(_ context.Context, id int) (*jobs.Movie, error) {
	if id == 559 {
		return &jobs.Movie{TMDbID: 559, Title: "Spider-Man 3", Year: 2007}, nil
	}
	if id == 12444 {
		return &jobs.Movie{TMDbID: 12444, Title: "Harry Potter and the Deathly Hallows: Part 1", Year: 2010, Runtime: 146}, nil
	}
	return nil, errors.New("TMDb has no such movie")
}
func (f *fakeBackend) Health(context.Context) []app.Check { return f.health }

func (f *fakeBackend) Settings(context.Context) (settings.Settings, error) {
	if f.settingsErr != nil {
		return settings.Defaults(), f.settingsErr
	}
	if f.settings == nil {
		return settings.Defaults(), nil
	}
	return *f.settings, nil
}

func (f *fakeBackend) SaveSettings(_ context.Context, st settings.Settings) error {
	if st.Languages != nil {
		if err := st.Languages.Validate(); err != nil {
			return err
		}
	}
	if st.AutoImport != "" {
		if err := st.AutoImport.Validate(); err != nil {
			return err
		}
	}
	f.settings = &st
	return nil
}

func (f *fakeBackend) Poster(tmdbID int) (string, string, bool) {
	p, ok := f.posters[tmdbID]
	return p, "image/png", ok
}

func (f *fakeBackend) Live(d string) (makemkv.Live, bool) {
	l, ok := f.live[d]
	return l, ok
}

func (f *fakeBackend) ScanProgress(d string) (makemkv.ScanProgress, bool) {
	p, ok := f.scan[d]
	return p, ok
}

func (f *fakeBackend) DriveState(d string) drive.State { return f.trays[d] }

func (f *fakeBackend) DiscIndex() *discdb.Index { return f.discIndex }

func (f *fakeBackend) TargetOptions() []app.TargetOption {
	if f.targets == nil {
		return []app.TargetOption{{Target: jobs.TargetRadarr, Ready: true}, {Target: jobs.TargetLibrary, Why: "there is no library folder: set DISCERN_LIBRARY_DIR"}}
	}
	return f.targets
}
func (f *fakeBackend) CurrentTarget(st settings.Settings) jobs.Target {
	if st.Target != "" {
		return st.Target
	}
	return jobs.TargetRadarr
}
func (f *fakeBackend) Target(context.Context) (jobs.Target, error) {
	if f.targetErr != nil {
		return "", f.targetErr
	}
	st, _ := f.Settings(context.Background())
	return f.CurrentTarget(st), nil
}

func (f *fakeBackend) TrialTally(context.Context) (jobs.TrialTally, error) { return f.trial, nil }

func (f *fakeBackend) Diagnostics(name string) (string, bool) {
	dir, ok := f.bundles[name]
	return dir, ok
}

const user, pass = "dan", "correct horse battery"

func newServer(t *testing.T, b *fakeBackend) *httptest.Server {
	srv, _ := newServerWith(t, b, Options{})
	return srv
}

// newServerWith starts a server with the test login and opt's other
// choices. Unless opt brings its own sessions, a session for testToken is
// already signed in.
func newServerWith(t *testing.T, b *fakeBackend, opt Options) (*httptest.Server, *fakeSessions) {
	t.Helper()
	ss, _ := opt.Sessions.(*fakeSessions)
	fresh := ss == nil
	if fresh {
		ss = newSessions()
		opt.Sessions = ss
	}
	opt.Username, opt.Password, opt.Version = user, pass, "v0.1-test"
	if opt.Log == nil {
		opt.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	h, err := New(b, opt)
	if err != nil {
		t.Fatal(err)
	}
	if fresh {
		// The first start saves the login's fingerprint, which ends every
		// session; sign the test in after it.
		ss.set(testToken, time.Now().Add(sessionLife))
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv, ss
}

// client never follows redirects, so tests can check where they point.
var client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func do(t *testing.T, srv *httptest.Server, method, path string, form url.Values, auth bool, headers map[string]string) (*http.Response, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if auth {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: testToken})
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, string) {
	return do(t, srv, "GET", path, nil, true, nil)
}

func TestLoginIsRequired(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, _ := do(t, srv, "GET", "/", nil, false, nil)
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/login" {
		t.Errorf("signed out: %d to %q; want the login page", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, _ = do(t, srv, "GET", "/jobs/1?q=spider", nil, false, nil)
	if want := "/login?next=%2Fjobs%2F1%3Fq%3Dspider"; resp.Header.Get("Location") != want {
		t.Errorf("signed out on a job page: to %q, want %q (back to the page afterwards)", resp.Header.Get("Location"), want)
	}
	resp, _ = do(t, srv, "POST", "/jobs/1/cancel", url.Values{}, false, map[string]string{"Origin": srv.URL})
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/login" {
		t.Errorf("signed-out change: %d to %q; want the login page", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, _ := get(t, srv, "/"); resp.StatusCode != 200 {
		t.Errorf("signed in: %d", resp.StatusCode)
	}
	// Health endpoints work without a login, for container health checks,
	// and the login page and its stylesheet must too.
	for _, path := range []string{"/healthz", "/login", "/static/style.css"} {
		if resp, _ := do(t, srv, "GET", path, nil, false, nil); resp.StatusCode != 200 {
			t.Errorf("%s signed out: %d", path, resp.StatusCode)
		}
	}
}

func TestNoAuthNeedsToBeExplicit(t *testing.T) {
	if _, err := New(newBackend(), Options{}); err == nil {
		t.Error("built a UI with no login and no NoAuth")
	}
	if _, err := New(newBackend(), Options{Username: user, Password: pass}); err == nil {
		t.Error("built a UI with a login but nowhere to keep sessions")
	}
	if _, err := New(newBackend(), Options{NoAuth: true}); err != nil {
		t.Error(err)
	}
}

func TestDashboardShowsTheJobs(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, body := get(t, srv, "/")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{
		// The waiting job, named by its movie, with its year and quality.
		"Needs you: check and approve", "The Matrix", "1999 · 4K", `href="/jobs/1"`,
		// The ripping job, named by its disc until the movie is known.
		"Ripping 42%", "Sample Movie", `<progress class="bar" max="100" value="42">`,
		"Drive sr0", "Drive sr1", "new disc waiting", "v0.1-test",
		// Recent jobs say how they ended, and a failure why, escaped.
		"In Radarr", "Failed: verify failed: &lt;b&gt;boom&lt;/b&gt;",
		`src="/static/htmx.min.js"`, `hx-get="/fragments/jobs"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard is missing %q", want)
		}
	}
	if strings.Contains(body, "<b>boom</b>") {
		t.Error("a job note was not escaped")
	}
}

// A drive without a job shows what its tray is doing, and the Scan button.
func TestDashboardShowsAnIdleDrivesTray(t *testing.T) {
	for state, want := range map[drive.State]string{
		drive.TrayOpen: "Tray open", drive.NoDisc: "Empty", drive.NotReady: "Disc loading",
		drive.DiscOK: "Disc in, not started", drive.Unknown: "Waiting for a disc",
	} {
		b := newBackend()
		b.active = []int64{2} // only sr1 is busy
		b.trays = map[string]drive.State{"/dev/sr0": state}
		_, body := get(t, newServer(t, b), "/")
		if !strings.Contains(body, want) || !strings.Contains(body, "Scan disc") || !strings.Contains(body, `value="/dev/sr0"`) {
			t.Errorf("tray %v: the idle drive doesn't say %q with a Scan button", state, want)
		}
	}
}

// Jobs are named, never numbered (decision D22). The number stays in the
// address only.
func TestNoJobNumbersShown(t *testing.T) {
	srv := newServer(t, newBackend())
	for _, page := range []string{"/", "/jobs/1", "/jobs/2", "/jobs/3"} {
		_, body := get(t, srv, page)
		text := html.UnescapeString(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(body, " "))
		if regexp.MustCompile(`#\s*\d`).MatchString(text) || strings.Contains(text, "Job ") {
			t.Errorf("%s shows a job number", page)
		}
	}
}

// A scan shows MakeMKV's own progress, the step it is on, the time to the
// second, and a pulse while it runs (decision D85); before MakeMKV reports,
// only the time.
func TestScanningShowsMakeMKVsProgress(t *testing.T) {
	b := newBackend()
	now := time.Now()
	b.jobs[5] = &jobs.Job{ID: 5, Drive: "/dev/sr2", State: jobs.Scanning, UpdatedAt: now}
	b.active = []int64{1, 5}
	b.events = map[int64][]jobs.Event{5: {
		{At: now.Add(-4*time.Minute - 37*time.Second), To: jobs.Detected},
		{At: now.Add(-4*time.Minute - 37*time.Second), From: jobs.Detected, To: jobs.Scanning},
	}}
	b.scan = map[string]makemkv.ScanProgress{"/dev/sr2": {Step: "Scanning contents", Done: 0.62}}
	for _, page := range []string{"/jobs/5", "/fragments/jobs"} {
		_, body := get(t, newServer(t, b), page)
		for _, want := range []string{`value="62"`, "MakeMKV: Scanning contents", "4:3"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s is missing %q", page, want)
			}
		}
	}
	if _, body := get(t, newServer(t, b), "/fragments/jobs"); !strings.Contains(body, `class="card busy working"`) {
		t.Error("a running scan's card should pulse (class working)")
	}
	if _, body := get(t, newServer(t, b), "/jobs/5"); !strings.Contains(body, `class="steps working"`) {
		t.Error("a running scan's steps should pulse (class working)")
	}

	// Only a scanning job shows a scan: the next step doesn't inherit it.
	b.jobs[5].State = jobs.Identifying
	for _, page := range []string{"/jobs/5", "/fragments/jobs"} {
		if _, body := get(t, newServer(t, b), page); strings.Contains(body, "Scanning contents") {
			t.Errorf("%s shows the scan after it ended", page)
		}
	}
	b.jobs[5].State = jobs.Scanning

	b.scan = nil
	_, body := get(t, newServer(t, b), "/jobs/5")
	if strings.Contains(body, "MakeMKV:") || strings.Contains(body, "<progress") || !strings.Contains(body, "so far") {
		t.Error("before MakeMKV reports, the page should show the time only")
	}
	// A job waiting for approval doesn't pulse.
	if _, body := get(t, newServer(t, b), "/fragments/jobs"); strings.Contains(body, `class="card ask working"`) {
		t.Error("a job waiting for approval shouldn't pulse")
	}
}

// The ripping page shows the steps, the time so far and left, and the speeds
// the watchdog measured (decisions D29, D30).
func TestRippingPageShowsTimeAndSpeeds(t *testing.T) {
	b := newBackend()
	now := time.Now()
	b.events = map[int64][]jobs.Event{2: {
		{At: now.Add(-25 * time.Minute), To: jobs.Detected},
		{At: now.Add(-25 * time.Minute), From: jobs.Detected, To: jobs.Scanning},
		{At: now.Add(-22 * time.Minute), From: jobs.Scanning, To: jobs.Identifying},
		{At: now.Add(-22 * time.Minute), From: jobs.Identifying, To: jobs.Selecting},
		{At: now.Add(-22 * time.Minute), From: jobs.Selecting, To: jobs.NeedsYou},
		{At: now.Add(-18 * time.Minute), From: jobs.NeedsYou, To: jobs.Ripping},
	}}
	b.live = map[string]makemkv.Live{"/dev/sr1": {ReadRate: 27e6, WriteRate: 26.4e6, ReadKnown: true, Verdict: makemkv.Healthy}}
	_, body := get(t, newServer(t, b), "/jobs/2")
	for _, want := range []string{
		`<li class="done"><span>Read the disc</span> <span class="muted small">3 min</span>`, // the scan, not the wait
		`<li class="now"><span>Rip</span>`, `<li class="next"><span>Check the rip</span>`,
		"<span>18:0",                     // to the second (D85): 18:00 or 18:01
		"<span>about 25 min left</span>", // 18 min for 42%: 25 more for 58%
		"<dt>Reading</dt><dd>27 MB/s</dd>", "<dt>Writing</dt><dd>26 MB/s</dd>",
		`<dd class="verdict healthy">healthy</dd>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ripping page is missing %q", want)
		}
	}

	// Before the watchdog's first report: no made-up speeds.
	b.live = nil
	if _, body := get(t, newServer(t, b), "/jobs/2"); !strings.Contains(body, "measuring") || strings.Contains(body, "MB/s") {
		t.Error("without a report, the page should say the speed is being measured")
	}
}

// A failed job shows where it failed and its note, escaped.
func TestFailedJobPage(t *testing.T) {
	_, body := get(t, newServer(t, newBackend()), "/jobs/3")
	if !strings.Contains(body, `<li class="failed"><span>Check the rip</span>`) || !strings.Contains(body, "Retry") {
		t.Error("the failed job doesn't show the failed step and Retry")
	}
	if strings.Contains(body, "<b>boom</b>") || !strings.Contains(body, "&lt;b&gt;boom&lt;/b&gt;") {
		t.Error("a job note was not escaped")
	}
}

// A failure is said in plain words with what to do, and the details are
// folded under it: the note, MakeMKV's messages with known errors marked,
// and the diagnostics download (decisions D35-D37).
func TestFailurePage(t *testing.T) {
	b := newBackend()
	b.jobs[3].Failure = &jobs.Failure{Kind: jobs.KindRipStalled, Diagnostics: "job-3-20261116-010203",
		Messages: []makemkv.Message{
			{Code: 1005, Text: "MakeMKV v2.0.0 started"},
			{Code: 2003, Text: "Error 'Scsi error - <NOT READY>' occurred"},
		}}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/3")
	// A job retried after a stall still links the stall's diagnostics.
	b.jobs[2].Failure = &jobs.Failure{Diagnostics: "job-2-20261116-010203"}
	if _, body := get(t, srv, "/jobs/2"); !strings.Contains(body, `The watchdog stopped an earlier attempt: <a href="/jobs/2/diagnostics.zip" download>`) {
		t.Error("a retried job doesn't link its earlier stall's diagnostics")
	}
	for _, want := range []string{
		`<p class="failure-what">The rip stalled: MakeMKV kept reading the disc but stopped writing.</p>`,
		"the diagnostics under Details are what a MakeMKV bug report needs",
		`<details class="group details">`, "&lt;b&gt;boom&lt;/b&gt;", // the note, escaped
		`<li><code>1005</code> MakeMKV v2.0.0 started</li>`,
		`<li class="problem"><code>2003</code> Error &#39;Scsi error - &lt;NOT READY&gt;&#39; occurred</li>`,
		`<a href="/jobs/3/diagnostics.zip" download>Download the diagnostics (.zip)</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("failure page is missing %q", want)
		}
	}
	if _, body := get(t, srv, "/"); !strings.Contains(body, "Failed: The rip stalled") {
		t.Error("the dashboard doesn't say the failure in plain words")
	}

	// A kind named by its step, and an old failure with no kind recorded.
	b.jobs[3].Failure = &jobs.Failure{Kind: "import"}
	if _, body := get(t, srv, "/jobs/3"); !strings.Contains(body, "The import failed.") || strings.Contains(body, "diagnostics.zip") {
		t.Error("an import failure isn't explained, or offers diagnostics it doesn't have")
	}
	b.jobs[3].Failure = nil
	if _, body := get(t, srv, "/jobs/3"); !strings.Contains(body, `<p class="failure-what">verify failed: &lt;b&gt;boom&lt;/b&gt;</p>`) {
		t.Error("a failure without a kind should show its note's first line")
	}
}

// The diagnostics bundle comes as one .zip of the bundle's files, behind
// the login, and only for a job that has one.
func TestDiagnosticsDownload(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "summary.txt"), []byte("verdict: stalled"), 0o644)
	os.WriteFile(filepath.Join(dir, "debug-fd5.log"), []byte("MakeMKV debug"), 0o644)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755) // not a file: left out
	b := newBackend()
	b.jobs[3].Failure = &jobs.Failure{Kind: jobs.KindRipStalled, Diagnostics: "job-3-20261116-010203"}
	b.bundles = map[string]string{"job-3-20261116-010203": dir}
	srv := newServer(t, b)

	resp, body := get(t, srv, "/jobs/3/diagnostics.zip")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/zip" ||
		resp.Header.Get("Content-Disposition") != `attachment; filename="discern-job-3-20261116-010203.zip"` {
		t.Fatalf("download: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"))
	}
	zr, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		got[f.Name] = string(b)
	}
	if len(got) != 2 || got["summary.txt"] != "verdict: stalled" || got["debug-fd5.log"] != "MakeMKV debug" {
		t.Errorf("zip holds %v", got)
	}

	// A failure without a bundle is refused before the backend is asked,
	// even if it had something under an empty name.
	b.bundles[""] = dir
	b.jobs[4].Failure = &jobs.Failure{Kind: "import"}
	for path, want := range map[string]int{"/jobs/1/diagnostics.zip": 404, "/jobs/4/diagnostics.zip": 404, "/jobs/99/diagnostics.zip": 404} {
		if resp, _ := get(t, srv, path); resp.StatusCode != want {
			t.Errorf("%s: %d; want %d", path, resp.StatusCode, want)
		}
	}
	b.bundles = nil // the folder is gone
	if resp, _ := get(t, srv, "/jobs/3/diagnostics.zip"); resp.StatusCode != 404 {
		t.Errorf("a missing bundle: %d; want 404", resp.StatusCode)
	}
	if resp, _ := do(t, srv, "GET", "/jobs/3/diagnostics.zip", nil, false, nil); resp.StatusCode != 303 {
		t.Errorf("without the login: %d; want 303 to the login page", resp.StatusCode)
	}
}

// Settings and the way back to all jobs are buttons, not bare links.
func TestNavigationLooksLikeButtons(t *testing.T) {
	srv := newServer(t, newBackend())
	for _, page := range []string{"/", "/jobs/1", "/settings"} {
		_, body := get(t, srv, page)
		if !strings.Contains(body, `<a href="/settings" class="nav button">Settings</a>`) {
			t.Errorf("%s: the Settings link isn't a button", page)
		}
		if page != "/" && !strings.Contains(body, `<a href="/" class="button">← All jobs</a>`) {
			t.Errorf("%s: the way back isn't a button", page)
		}
	}
}

// Posters come from Discern's cache, behind the login (decision D23).
func TestPosters(t *testing.T) {
	file := filepath.Join(t.TempDir(), "603.png")
	if err := os.WriteFile(file, []byte("\x89PNG\r\n\x1a\nfake"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := newBackend()
	// 0 and -1 are there to show the handler refuses such ids before asking.
	b.posters = map[int]string{603: file, 0: file, -1: file}
	srv := newServer(t, b)

	if _, body := get(t, srv, "/"); !strings.Contains(body, `<img class="hero-art" id="art-1-603" hx-preserve="true" src="/posters/603"`) {
		t.Error("the dashboard doesn't show The Matrix's poster across the page")
	}
	if _, body := get(t, srv, "/jobs/2"); !strings.Contains(body, `<div class="hero-disc"><svg class="disc"`) || !strings.Contains(body, `<p class="disc-label">SAMPLE</p>`) {
		t.Error("a job without a poster should show the drawn disc with its label (D93)")
	}
	if _, body := get(t, srv, "/jobs/2"); strings.Contains(body, "hero-art") {
		t.Error("a job without a poster shows one")
	}
	resp, body := get(t, srv, "/posters/603")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" ||
		resp.Header.Get("Cache-Control") != "private, max-age=86400" || !strings.HasSuffix(body, "fake") {
		t.Errorf("poster: %d %q %q", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"))
	}
	for _, bad := range []string{"/posters/604", "/posters/abc", "/posters/-1", "/posters/0"} {
		if resp, _ := get(t, srv, bad); resp.StatusCode != 404 {
			t.Errorf("%s: %d; want 404", bad, resp.StatusCode)
		}
	}
	if resp, _ := do(t, srv, "GET", "/posters/603", nil, false, nil); resp.StatusCode != 303 {
		t.Errorf("a poster without the login: %d; want 303 to the login page", resp.StatusCode)
	}
}

func TestJobPageForApproval(t *testing.T) {
	srv := newServer(t, newBackend())
	_, body := get(t, srv, "/jobs/1")
	for _, want := range []string{
		`action="/jobs/1/approve"`, `<input type="hidden" name="tmdb_id" value="603">`,
		"The Matrix (1999)", "Wrong movie? Search",
		`<input type="radio" name="title" value="0" checked>`, // the suggestion is pre-ticked
		`<input type="radio" name="title" value="1">`,         // the other one isn't
		"1:58:00", "33.0 GiB", "00800.mpls", "4K", ">main<",
		"Suggested because title 0 is the longest.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("job page is missing %q", want)
		}
	}
	if resp, _ := get(t, srv, "/jobs/99"); resp.StatusCode != 404 {
		t.Errorf("missing job: %d", resp.StatusCode)
	}
	if resp, _ := get(t, srv, "/jobs/abc"); resp.StatusCode != 404 {
		t.Errorf("bad id: %d", resp.StatusCode)
	}
}

// The selector's decision is shown: how sure it is, what holds it, its
// reasons, TheDiscDB's names for titles, and TheDiscDB's movie when it
// isn't the job's (decisions D43, D47, D49). Two cuts start unticked.
func TestJobPageShowsTheDecision(t *testing.T) {
	b := newBackend()
	j := b.jobs[1]
	j.Titles = nil
	j.Selection = &jobs.Selection{Titles: []int{}, Choices: []int{0, 1}, Confidence: jobs.Low,
		Reason: "two cuts", Holds: []string{"TheDiscDB lists 2 main titles: choose the one to keep"},
		Reasons: []string{"TheDiscDB knows this disc: Alien (1979)"},
		Labels:  map[int]jobs.TitleLabel{0: {Type: "MainMovie", Name: "Alien <Director's Cut>"}, 1: {Type: "DeletedScene"}},
		Movie:   &jobs.Movie{TMDbID: 348, Title: "Alien", Year: 1979}}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1")
	for _, want := range []string{
		`<span class="badge ask">Check</span>`,
		"<li>TheDiscDB lists 2 main titles: choose the one to keep.</li>",
		"How Discern chose", "<li>TheDiscDB knows this disc: Alien (1979).</li>",
		`>Main movie</span> Alien &lt;Director&#39;s Cut&gt;</span>`, // escaped: names come from TheDiscDB
		">Deleted scene</span>",
		`<input type="radio" name="title" value="0">`, `<input type="radio" name="title" value="1">`,
		`TheDiscDB says this disc is <strong>Alien (1979)</strong>. <a href="/jobs/1?tmdb=348">Use it</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("job page is missing %q", want)
		}
	}
	if strings.Contains(body, "Suggested because") || strings.Contains(body, `name="title" value="0" checked`) {
		t.Error("the old note, or a pre-ticked cut")
	}
	b.failNext = jobs.ErrNoTitles
	if _, body := do(t, srv, "POST", "/jobs/1/approve", url.Values{}, true, nil); !strings.Contains(body, "Choose a cut: pick one of the titles at the top.") {
		t.Error("approving no cut didn't say to choose one")
	}

	// TheDiscDB agreeing with the job's movie is said, without the offer.
	j.Selection.Movie = &jobs.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}
	if _, body := get(t, srv, "/jobs/1"); !strings.Contains(body, "TheDiscDB knows this disc as this movie.") || strings.Contains(body, "Use it") {
		t.Error("TheDiscDB's agreement isn't shown, or the offer still is")
	}
}

func TestSentenceAndClassName(t *testing.T) {
	for in, want := range map[string]string{"title 3 is it": "Title 3 is it.", "Done.": "Done.", "": "", "é": "É."} {
		if got := sentence(in); got != want {
			t.Errorf("sentence(%q) = %q; want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"MainMovie": "Main movie", "DeletedScene": "Deleted scene", "Extra": "Extra", "": ""} {
		if got := className(in); got != want {
			t.Errorf("className(%q) = %q; want %q", in, got, want)
		}
	}
}

func TestApprove(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	resp, _ := do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0", "1"}, "tmdb_id": {"603"}}, true, nil)
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/jobs/1" {
		t.Fatalf("approve: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if !slices.Equal(b.approved, []int{0, 1}) || b.movie != nil {
		t.Errorf("approved %v with movie %+v; want [0 1] and the movie unchanged", b.approved, b.movie)
	}

	// A different TMDb id looks the movie up and passes it on.
	do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "tmdb_id": {"559"}}, true, nil)
	if b.movie == nil || b.movie.Title != "Spider-Man 3" {
		t.Errorf("corrected movie = %+v", b.movie)
	}

	// Problems come back on the page, not as a crash.
	for _, form := range []url.Values{
		{"title": {"x"}},
		{"title": {"0"}, "tmdb_id": {"abc"}},
		{"title": {"0"}, "tmdb_id": {"12345"}}, // unknown to TMDb
	} {
		resp, body := do(t, srv, "POST", "/jobs/1/approve", form, true, nil)
		if resp.StatusCode < 400 || !strings.Contains(body, `class="alert"`) {
			t.Errorf("%v: status %d, no error shown", form, resp.StatusCode)
		}
	}
	b.failNext = errors.New("choose at least one title")
	if _, body := do(t, srv, "POST", "/jobs/1/approve", url.Values{}, true, nil); !strings.Contains(body, "choose at least one title") {
		t.Error("the engine's refusal wasn't shown")
	}
}

// A wrong movie is found by name (decision D33): the results link back to
// the page with the pick, which the approve form then sends. Nothing is
// saved by searching or picking.
func TestReviewMovieSearch(t *testing.T) {
	b := newBackend()
	b.posters = map[int]string{603: "/nowhere/603.w780.jpg"} // the job's own movie
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1?q=+spider+")
	if b.searched != "spider" {
		t.Errorf("searched %q; want the trimmed name", b.searched)
	}
	for _, want := range []string{
		`<details class="search" open>`, `value="spider"`,
		`<a href="/jobs/1?tmdb=559">`, "<strong>Spider-Man 3</strong>", "2007",
		`<a href="/jobs/1?tmdb=557">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("search results are missing %q", want)
		}
	}
	if b.movie != nil || b.approved != nil {
		t.Error("searching changed the job")
	}

	_, body = get(t, srv, "/jobs/1?tmdb=559")
	for _, want := range []string{
		"Spider-Man 3", "Chosen here: it is saved when you rip.", "Keep The Matrix (1999)",
		`<input type="hidden" name="tmdb_id" value="559">`,
		`<h1 class="hero-title">Spider-Man 3</h1>`, // the header shows the pick (D94)
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the picked movie: page is missing %q", want)
		}
	}
	if strings.Contains(body, `class="review-blur" src="/posters/603"`) {
		t.Error("the old movie's poster stays behind the picked one")
	}

	if _, body := get(t, srv, "/jobs/1?q=broken"); !strings.Contains(body, "The search failed: radarr is down") {
		t.Error("a failed search isn't explained")
	}
	if _, body := get(t, srv, "/jobs/1?q=nothing"); !strings.Contains(body, "No movie matches “nothing”.") {
		t.Error("an empty search isn't explained")
	}
	if _, body := get(t, srv, "/jobs/1?tmdb=12345"); !strings.Contains(body, "TMDb 12345 couldn&#39;t be looked up") ||
		!strings.Contains(body, `name="tmdb_id" value="603"`) {
		t.Error("an unknown id must be explained, keeping the movie Discern found")
	}
	// A rejected approval shows the page again with the pick still there.
	b.failNext = errors.New("choose at least one title")
	_, body = do(t, srv, "POST", "/jobs/1/approve", url.Values{"tmdb_id": {"559"}}, true, nil)
	if !strings.Contains(body, `name="tmdb_id" value="559"`) {
		t.Error("a rejected approval lost the movie picked on the page")
	}
}

// A search or pick sent from another website (an image tag, say) isn't
// run: it would make Discern ask Radarr and save posters.
func TestReviewSearchFromAnotherSiteIsIgnored(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	cross := map[string]string{"Sec-Fetch-Site": "cross-site"}
	_, body := do(t, srv, "GET", "/jobs/1?q=spider&tmdb=559", nil, true, cross)
	if b.searched != "" || strings.Contains(body, "Spider-Man") {
		t.Errorf("a cross-site search ran (searched %q)", b.searched)
	}
	if !strings.Contains(body, "The Matrix (1999)") {
		t.Error("the page itself should still show")
	}
	if do(t, srv, "GET", "/jobs/1?q=spider", nil, true, map[string]string{"Sec-Fetch-Site": "same-origin"}); b.searched != "spider" {
		t.Error("a search from Discern's own page didn't run")
	}
}

// A refused approval comes back as the user left it: their titles, this
// disc's languages and the switch, not the saved job's.
func TestARefusedApprovalKeepsTheForm(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	b.failNext = errors.New("choose at least one audio language")
	_, body := do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"1"}, "disc_langs": {"on"}, "disc_commentary": {"on"}}, true, nil)
	for _, want := range []string{
		"choose at least one audio language",
		`<input type="radio" name="title" value="1" checked>`, `<input type="radio" name="title" value="0">`,
		`id="disc-langs" checked`, `name="disc_commentary" value="on" checked`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page shown again is missing %q", want)
		}
	}
}

// A disc's own saved choice (before a Retry) is shown, switch on, so
// approving as shown keeps it.
func TestReviewShowsTheDiscsSavedLanguages(t *testing.T) {
	b := newBackend()
	b.jobs[1].Languages = &lang.Choice{Audio: []string{"eng"}, Commentary: true}
	_, body := get(t, newServer(t, b), "/jobs/1")
	if !strings.Contains(body, `<details class="group row disc-langs" open>`) || !strings.Contains(body, `id="disc-langs" checked`) ||
		!strings.Contains(body, `name="disc_commentary" value="on" checked`) {
		t.Error("the disc's saved languages aren't shown")
	}
}

// Unreadable Settings are said on the review page, not shown as "All
// tracks": the rip would fail on them.
func TestReviewWithUnreadableSettings(t *testing.T) {
	b := newBackend()
	b.settingsErr = errors.New("settings row doesn't parse")
	_, body := get(t, newServer(t, b), "/jobs/1")
	if !strings.Contains(body, `<p class="alert">The Settings page&#39;s languages can&#39;t be read`) || strings.Contains(body, "All tracks") {
		t.Error("unreadable Settings aren't reported on the review page")
	}
}

// With no movie found, the search is offered as finding it, open.
func TestReviewWithoutAMovie(t *testing.T) {
	b := newBackend()
	b.jobs[1].Movie = nil
	_, body := get(t, newServer(t, b), "/jobs/1")
	if !strings.Contains(body, `<details class="search" open>`) || !strings.Contains(body, "<summary>Find the movie</summary>") ||
		strings.Contains(body, "Wrong movie?") || !strings.Contains(body, `name="tmdb_id" value=""`) {
		t.Error("without a movie, the page should offer to find it")
	}
}

// This disc's languages (decision D34): only with "Choose languages for this
// disc" ticked are they sent with the approval; otherwise Settings apply.
func TestReviewDiscLanguages(t *testing.T) {
	b := newBackend()
	b.settings = &settings.Settings{Languages: &settings.Languages{Audio: []string{"eng"}, Subtitles: []string{"eng"}, ForcedOnly: true}}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1")
	for _, want := range []string{
		`<span class="row-value">Audio English · Subtitles English, forced only</span>`, "Choose languages for this disc",
		`<fieldset class="disc-only" data-enabled-by="disc-langs">`, `<script src="/static/toggle.js" defer></script>`,
		`name="disc_audio" value="eng" checked`, // the title's own English, ticked as Settings have it
	} {
		if !strings.Contains(body, want) {
			t.Errorf("review page is missing %q", want)
		}
	}

	do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "disc_audio": {"eng"}}, true, nil)
	if b.discLangs != nil {
		t.Errorf("languages sent without the switch: %+v", b.discLangs)
	}
	do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "disc_langs": {"on"},
		"disc_audio": {"jpn", "eng"}, "disc_subtitles": {"eng"}, "disc_forced": {"on"}}, true, nil)
	want := &settings.Languages{Audio: []string{"jpn", "eng"}, Subtitles: []string{"eng"}, ForcedOnly: true}
	if !reflect.DeepEqual(b.discLangs, want) {
		t.Errorf("disc languages = %+v; want %+v", b.discLangs, want)
	}
}

// Another website can't make the user's browser press Discern's buttons.
func TestCrossSiteFormsAreRefused(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	evil := map[string]string{"Origin": "https://evil.example"}
	if resp, _ := do(t, srv, "POST", "/jobs/3/retry", url.Values{}, true, evil); resp.StatusCode != 403 {
		t.Errorf("cross-site POST: %d, want 403", resp.StatusCode)
	}
	if b.retried != 0 {
		t.Error("the cross-site retry went through")
	}
	if resp, _ := do(t, srv, "POST", "/jobs/3/retry", url.Values{}, true, map[string]string{"Sec-Fetch-Site": "cross-site"}); resp.StatusCode != 403 {
		t.Errorf("cross-site by Sec-Fetch-Site: %d", resp.StatusCode)
	}
	same := map[string]string{"Origin": srv.URL}
	if resp, _ := do(t, srv, "POST", "/jobs/3/retry", url.Values{}, true, same); resp.StatusCode != 303 || b.retried != 3 {
		t.Errorf("same-site POST: %d, retried %d", resp.StatusCode, b.retried)
	}
}

func TestActionsRedirectWithErrors(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	b.failNext = errors.New("the drive already has an active job")
	resp, _ := do(t, srv, "POST", "/jobs/3/retry", url.Values{}, true, nil)
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/jobs/3?error=") {
		t.Errorf("redirect = %q", loc)
	}
	resp, _ = do(t, srv, "POST", "/drives/scan", url.Values{"drive": {"/dev/sr0"}}, true, nil)
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/?error=") {
		t.Errorf("scan error redirect = %q", loc)
	}
	b.failNext = nil
	resp, _ = do(t, srv, "POST", "/drives/scan", url.Values{"drive": {"/dev/sr1"}}, true, nil)
	if resp.Header.Get("Location") != "/jobs/9" || b.scanned != "/dev/sr1" {
		t.Errorf("scan: %q, scanned %q", resp.Header.Get("Location"), b.scanned)
	}
}

func TestStatusFragmentReloadsOnceTheJobStops(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, body := get(t, srv, "/fragments/jobs/2") // ripping
	if resp.Header.Get("HX-Refresh") != "" || !strings.Contains(body, `hx-trigger="every 2s"`) {
		t.Error("a running job's status should keep polling")
	}
	resp, _ = get(t, srv, "/fragments/jobs/1") // waiting for the user
	if resp.Header.Get("HX-Refresh") != "true" {
		t.Error("a job waiting for the user should reload the page to show the form")
	}
}

func TestReadyz(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	resp, body := do(t, srv, "GET", "/readyz", nil, false, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `"ok":true`) {
		t.Errorf("healthy: %d %s", resp.StatusCode, body)
	}
	b.health = append(b.health, app.Check{Name: "makemkvcon", OK: false, Detail: "not found"})
	if resp, _ := do(t, srv, "GET", "/readyz", nil, false, nil); resp.StatusCode != 503 {
		t.Errorf("unhealthy: %d, want 503", resp.StatusCode)
	}
}

func TestAPIJobs(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, body := get(t, srv, "/api/v1/jobs")
	var got struct {
		Active []apiJob `json:"active"`
		Recent []apiJob `json:"recent"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%v: %s", err, body)
	}
	if len(got.Active) != 2 || got.Active[1].Progress != 0.42 || len(got.Recent) != 2 {
		t.Errorf("api = %+v", got)
	}
}

func TestSecurityHeadersAndStaticFiles(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, _ := get(t, srv, "/")
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: CSP %q, nosniff %q", csp, resp.Header.Get("X-Content-Type-Options"))
	}
	for _, f := range []string{"/static/htmx.min.js", "/static/style.css"} {
		if resp, body := get(t, srv, f); resp.StatusCode != 200 || len(body) < 100 {
			t.Errorf("%s: %d, %d bytes", f, resp.StatusCode, len(body))
		}
	}
}

// Nothing in the pages may be inline (a script or a style attribute): the
// Content-Security-Policy would block it.
func TestPagesHaveNoInlineScriptOrStyle(t *testing.T) {
	srv := newServer(t, newBackend())
	for _, p := range []string{"/", "/jobs/1", "/jobs/2", "/jobs/3"} {
		_, body := get(t, srv, p)
		if strings.Contains(body, "style=") || strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") {
			t.Errorf("%s has inline style or script", p)
		}
	}
}

// /readyz is outside the login, so it must not show error details.
func TestReadyzHidesDetails(t *testing.T) {
	b := newBackend()
	b.health = []app.Check{{Name: "radarr", OK: false, Detail: "dial tcp 192.0.2.10:7878: connection refused"}}
	srv := newServer(t, b)
	resp, body := do(t, srv, "GET", "/readyz", nil, false, nil)
	if resp.StatusCode != 503 || !strings.Contains(body, `"name":"radarr"`) {
		t.Errorf("readyz: %d %s", resp.StatusCode, body)
	}
	if strings.Contains(body, "192.0.2.10") || strings.Contains(body, "detail") {
		t.Errorf("readyz leaks details: %s", body)
	}
	// The logged-in dashboard still shows them.
	if _, body := get(t, srv, "/fragments/health"); !strings.Contains(body, "connection refused") {
		t.Error("the dashboard's health fragment lost the details")
	}
}

// The System list says whether TheDiscDB's index is there; it isn't a
// readiness check, since Discern works without it.
func TestHealthShowsTheDiscIndex(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	if _, body := get(t, srv, "/fragments/health"); !strings.Contains(body, "TheDiscDB: not downloaded yet") {
		t.Error("a missing index isn't said")
	}
	if resp, _ := do(t, srv, "GET", "/readyz", nil, false, nil); resp.StatusCode != 200 {
		t.Errorf("readyz without an index: %d; want 200", resp.StatusCode)
	}
	// Built at midday UTC: the same date in nearly every time zone.
	b.discIndex = &discdb.Index{Built: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC), Discs: make([]discdb.Disc, 3112)}
	if _, body := get(t, srv, "/fragments/health"); !strings.Contains(body, "TheDiscDB: 3112 discs known, from 16 Nov 2026.") {
		t.Errorf("the index isn't shown")
	}
}

// The System list says the auto-import mode and how its trial went, with
// links to the jobs where the user chose differently (decision D62).
func TestHealthShowsAutoImport(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	if _, body := get(t, srv, "/fragments/health"); !strings.Contains(body, "Auto-import: off.") {
		t.Error("auto-import off isn't said")
	}
	b.settings = &settings.Settings{AutoImport: settings.AutoTrial}
	b.trial = jobs.TrialTally{Agreed: 6, Differed: []int64{12, 9}}
	_, body := get(t, srv, "/fragments/health")
	for _, want := range []string{"Auto-import: on trial.", "on 6 of 8 discs",
		`you chose differently on <a href="/jobs/12">job 12</a>, <a href="/jobs/9">job 9</a>.`} {
		if !strings.Contains(body, want) {
			t.Errorf("trial: missing %q in %s", want, body)
		}
	}
	// Only the newest five are linked.
	b.trial = jobs.TrialTally{Differed: []int64{20, 19, 18, 17, 16, 15, 14}}
	_, body = get(t, srv, "/fragments/health")
	if !strings.Contains(body, `<a href="/jobs/16">job 16</a> and 2 older.`) || strings.Contains(body, "/jobs/15") {
		t.Errorf("the differing jobs aren't capped: %s", body)
	}
	b.settings = &settings.Settings{AutoImport: settings.AutoOn}
	b.trial = jobs.TrialTally{Agreed: 1}
	if _, body := get(t, srv, "/fragments/health"); !strings.Contains(body, "Auto-import: on.") || !strings.Contains(body, "on 1 of 1 disc.") {
		t.Errorf("on: %s", body)
	}
}

func TestRepeatedFailedLoginsAreLockedOut(t *testing.T) {
	srv := newServer(t, newBackend())
	try := func(password string) int {
		resp, _ := do(t, srv, "POST", "/login", url.Values{"username": {user}, "password": {password}}, false,
			map[string]string{"Origin": srv.URL})
		return resp.StatusCode
	}
	// Opening the login page doesn't count.
	do(t, srv, "GET", "/login", nil, false, nil)
	for i := 1; i < maxFailures; i++ {
		if got := try("guess"); got != 401 {
			t.Fatalf("attempt %d: %d, want 401", i, got)
		}
	}
	try("guess") // the 10th failure starts the lockout
	if got := try(pass); got != 429 {
		t.Errorf("right password during lockout: %d, want 429", got)
	}
}

func TestLoginGuardLockoutEnds(t *testing.T) {
	g := newLoginGuard()
	now := time.Now()
	g.now = func() time.Time { return now }
	for range maxFailures {
		g.fail("1.2.3.4")
	}
	if g.blocked("1.2.3.4") == 0 || g.blocked("5.6.7.8") != 0 {
		t.Fatal("lockout should apply to the failing address only")
	}
	now = now.Add(lockout + time.Second)
	if g.blocked("1.2.3.4") != 0 {
		t.Error("lockout didn't end")
	}
	if n := g.fail("1.2.3.4"); n != 1 {
		t.Errorf("count after the lockout = %d, want a fresh start", n)
	}
}

func TestSettingsPage(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	same := map[string]string{"Origin": srv.URL}

	resp, body := do(t, srv, "GET", "/settings", nil, true, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `value="default" checked`) || !strings.Contains(body, `name="eject" value="on" checked`) {
		t.Fatalf("settings page: %d; want MakeMKV's default and eject on", resp.StatusCode)
	}
	// TMDB's terms ask for its logo and this sentence, word for word
	// (decision D103).
	if !strings.Contains(body, "This product uses TMDB and the TMDB APIs but is not endorsed, certified, or otherwise approved by TMDB.") {
		t.Error("the settings page lacks TMDB's notice")
	}
	if !strings.Contains(body, `src="/static/tmdb-logo.svg"`) {
		t.Error("the settings page lacks TMDB's logo")
	}
	if resp, logo := do(t, srv, "GET", "/static/tmdb-logo.svg", nil, false, nil); resp.StatusCode != 200 ||
		resp.Header.Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(logo, "<svg") {
		t.Errorf("the logo: %d %q; want TMDB's SVG", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	form := url.Values{"eject": nil, "languages": {"chosen"}, "audio": {"fre", "eng"}, "subtitles": {"eng"}, "forced_only": {"on"}}
	if resp, _ := do(t, srv, "POST", "/settings", form, true, same); resp.StatusCode != 303 {
		t.Fatalf("save: %d", resp.StatusCode)
	}
	got := b.settings
	if got == nil || got.Eject || got.Languages == nil || strings.Join(got.Languages.Audio, ",") != "eng,fre" || !got.Languages.ForcedOnly {
		t.Fatalf("saved %+v; want eject off, audio in the page's order (eng, fre), forced only", got)
	}

	// No audio chosen: refused, with the boxes kept as submitted.
	form = url.Values{"languages": {"chosen"}, "subtitles": {"eng"}}
	resp, body = do(t, srv, "POST", "/settings", form, true, same)
	if resp.StatusCode != 422 || !strings.Contains(body, "at least one audio language") ||
		!strings.Contains(body, `name="subtitles" value="eng" checked`) {
		t.Errorf("bad languages: %d; want 422 with the error and the form kept", resp.StatusCode)
	}

	// Auto-import: off is checked at first; trial saves and shows; an
	// unknown mode is refused.
	if _, body := do(t, srv, "GET", "/settings", nil, true, nil); !strings.Contains(body, `name="auto_import" value="off" checked`) {
		t.Error("auto-import isn't off at first")
	}
	if resp, _ := do(t, srv, "POST", "/settings", url.Values{"languages": {"default"}, "auto_import": {"trial"}}, true, same); resp.StatusCode != 303 || b.settings.AutoImport != settings.AutoTrial {
		t.Errorf("save trial: %d, saved %q", resp.StatusCode, b.settings.AutoImport)
	}
	if _, body := do(t, srv, "GET", "/settings", nil, true, nil); !strings.Contains(body, `name="auto_import" value="trial" checked`) {
		t.Error("the page doesn't show trial as saved")
	}
	if resp, _ := do(t, srv, "POST", "/settings", url.Values{"languages": {"default"}, "auto_import": {"always"}}, true, same); resp.StatusCode != 422 || b.settings.AutoImport != settings.AutoTrial {
		t.Errorf("an unknown mode: %d, saved %q", resp.StatusCode, b.settings.AutoImport)
	}

	// Back to MakeMKV's default.
	if resp, _ := do(t, srv, "POST", "/settings", url.Values{"languages": {"default"}, "eject": {"on"}}, true, same); resp.StatusCode != 303 {
		t.Fatalf("save default: %d", resp.StatusCode)
	}
	if b.settings.Languages != nil || !b.settings.Eject {
		t.Errorf("saved %+v; want no languages and eject on", b.settings)
	}

	// The preferred language goes first, whatever the page's order, and
	// counts as ticked.
	form = url.Values{"languages": {"chosen"}, "audio": {"eng", "fre"}, "first_audio": {"ger"}}
	do(t, srv, "POST", "/settings", form, true, same)
	if got := strings.Join(b.settings.Languages.Audio, ","); got != "ger,eng,fre" {
		t.Errorf("audio = %s; want the preferred language first: ger,eng,fre", got)
	}
	if _, body := do(t, srv, "GET", "/settings", nil, true, nil); !strings.Contains(body, `<option value="ger" selected>`) {
		t.Error("the page doesn't show the saved preferred language")
	}

	// With MakeMKV's default on, the page disables the language choices, so
	// they aren't sent. A browser that sends them anyway (the script didn't
	// run) gets the default saved, and the page says the ticks weren't.
	form = url.Values{"languages": {"default"}, "audio": {"eng"}}
	resp, _ = do(t, srv, "POST", "/settings", form, true, same)
	if loc := resp.Header.Get("Location"); resp.StatusCode != 303 || loc != "/settings?saved=ignored" || b.settings.Languages != nil {
		t.Errorf("default with ticked languages: %d to %q, saved %+v", resp.StatusCode, loc, b.settings.Languages)
	}
	if _, body := do(t, srv, "GET", "/settings?saved=ignored", nil, true, nil); !strings.Contains(body, "the chosen languages were not saved") {
		t.Error("the page doesn't say the chosen languages were ignored")
	}
	form = url.Values{"languages": {"default"}}
	if resp, _ = do(t, srv, "POST", "/settings", form, true, same); resp.Header.Get("Location") != "/settings?saved=1" {
		t.Errorf("default with nothing ticked: to %q; want the ordinary notice", resp.Header.Get("Location"))
	}

	// The script that disables the group is a file of Discern's own: the
	// Content-Security-Policy allows no inline script.
	_, page := do(t, srv, "GET", "/settings", nil, true, nil)
	if !strings.Contains(page, `<script src="/static/toggle.js" defer></script>`) ||
		!strings.Contains(page, `<fieldset class="chosen-only" data-enabled-by="languages-chosen">`) ||
		!strings.Contains(page, `id="languages-chosen"`) {
		t.Error("the page doesn't load toggle.js or has no group for it to disable")
	}
	if resp, js := do(t, srv, "GET", "/static/toggle.js", nil, true, nil); resp.StatusCode != 200 || !strings.Contains(js, "data-enabled-by") {
		t.Errorf("/static/toggle.js: %d", resp.StatusCode)
	}

	// Like every change, a cross-site POST is refused.
	if resp, _ := do(t, srv, "POST", "/settings", url.Values{"languages": {"default"}}, true, map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Errorf("cross-site save: %d, want 403", resp.StatusCode)
	}
}

// Settings that can't be read don't lock the page: it opens with the
// defaults and the reason, and saving it replaces them.
func TestSettingsPageOpensWhenTheSettingsCantBeRead(t *testing.T) {
	b := newBackend()
	b.settingsErr = errors.New("setting eject: invalid character 'y'")
	srv := newServer(t, b)
	resp, body := do(t, srv, "GET", "/settings", nil, true, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, "can&#39;t be read") || !strings.Contains(body, `name="eject" value="on" checked`) {
		t.Fatalf("settings page: %d; want the page with the defaults and the reason", resp.StatusCode)
	}
	b.settingsErr = nil
	if resp, _ := do(t, srv, "POST", "/settings", url.Values{"languages": {"default"}}, true, map[string]string{"Origin": srv.URL}); resp.StatusCode != 303 || b.settings == nil {
		t.Errorf("saving over them: %d", resp.StatusCode)
	}
}

// The title list names the audio languages, each once, whichever code form
// the scan used; a code Discern can't name is shown as it is.
func TestAudioNamesTheLanguages(t *testing.T) {
	audio := funcs["audio"].(func(makemkv.Title) string)
	var streams []makemkv.Stream
	for _, l := range []string{"eng", "deu", "ger", "fra", "und", "", "qaa"} {
		streams = append(streams, makemkv.Stream{Type: "Audio", Lang: l})
	}
	streams = append(streams, makemkv.Stream{Type: "Subtitles", Lang: "spa"})
	if got, want := audio(makemkv.Title{Streams: streams}), "English, German, French, qaa"; got != want {
		t.Errorf("audio = %q; want %q", got, want)
	}
}

// The engine says only that the job has no movie; the page, where the form
// is, says how to choose one.
func TestApproveWithoutAMovieSaysHowToChooseOne(t *testing.T) {
	b := newBackend()
	b.failNext = fmt.Errorf("approving: %w", jobs.ErrNoMovie)
	srv := newServer(t, b)
	resp, body := do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}}, true, map[string]string{"Origin": srv.URL})
	if resp.StatusCode != 422 || !strings.Contains(body, "search for it by name above the titles") {
		t.Errorf("approve without a movie: %d; want 422 and how to choose the movie", resp.StatusCode)
	}
}

// The Backup + remux choice (decision D69): offered on the review page and
// on a rip's failure page for a Blu-ray disc, never for a DVD; it reaches
// the backend as the strategy.
func TestBackupAndRemuxChoice(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	same := map[string]string{"Origin": srv.URL}
	button := `name="strategy" value="backup"`
	if _, body := get(t, srv, "/jobs/1"); !strings.Contains(body, button) {
		t.Error("the review page doesn't offer backup + remux for a Blu-ray")
	}
	if resp, _ := do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "strategy": {"backup"}}, true, same); resp.StatusCode != 303 || b.strategy != jobs.Backup {
		t.Errorf("approve with backup: %d, strategy %q", resp.StatusCode, b.strategy)
	}
	if do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}}, true, same); b.strategy != jobs.Unset {
		t.Errorf("a plain approval: strategy %q; want unset, for the history to decide", b.strategy)
	}

	// Sent back by backup + remux (no room): the page says why, and its
	// main button rips Direct.
	b.jobs[1].Strategy, b.jobs[1].Note = jobs.Backup, "not enough free space for backup + remux: it needs about 165 GB"
	_, body := get(t, srv, "/jobs/1")
	if !strings.Contains(body, "Backup + remux couldn't start: not enough free space") || !strings.Contains(body, `name="strategy" value="direct"`) ||
		strings.Contains(body, "Suggested because") {
		t.Error("the page doesn't say why backup + remux sent the job back, or offer a direct rip")
	}
	if do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "strategy": {"direct"}}, true, same); b.strategy != jobs.Direct {
		t.Errorf("rip directly: strategy %q", b.strategy)
	}
	b.jobs[1].Strategy = jobs.Unset

	dvd := &makemkv.Disc{Titles: []makemkv.Title{{Index: 0, SourceFile: "VTS_01_1.VOB", Duration: time.Hour}}}
	b.jobs[1].Disc = dvd
	if _, body := get(t, srv, "/jobs/1"); strings.Contains(body, button) {
		t.Error("backup + remux offered for a DVD")
	}

	b.jobs[5] = &jobs.Job{ID: 5, Drive: "/dev/sr0", State: jobs.Failed, FailedIn: jobs.Ripping, Disc: newBackend().jobs[1].Disc,
		Note: "rip failed: hung", UpdatedAt: time.Now()}
	if _, body := get(t, srv, "/jobs/5"); !strings.Contains(body, `action="/jobs/5/retry-backup"`) {
		t.Error("the failure page doesn't offer backup + remux")
	}
	if _, body := get(t, srv, "/jobs/3"); strings.Contains(body, "retry-backup") {
		t.Error("backup + remux offered for a job that failed verifying")
	}
	if resp, _ := do(t, srv, "POST", "/jobs/5/retry-backup", url.Values{}, true, same); resp.StatusCode != 303 || b.retriedBackup != 5 {
		t.Errorf("retry with backup: %d, %d", resp.StatusCode, b.retriedBackup)
	}
}

// A backup and its remux show like a rip: the progress bar and the step's
// own words.
func TestBackingUpShowsProgress(t *testing.T) {
	b := newBackend()
	b.jobs[2].State = jobs.BackingUp
	srv := newServer(t, b)
	if _, body := get(t, srv, "/jobs/2"); !strings.Contains(body, "Backing up the disc 42%") || !strings.Contains(body, `<progress`) {
		t.Error("a backup's page has no progress")
	}
	b.jobs[2].State = jobs.Remuxing
	if _, body := get(t, srv, "/jobs/2"); !strings.Contains(body, "Remuxing 42%") || strings.Contains(body, "measuring") {
		t.Error("a remux's page: wrong words, or a speed it can't have")
	}
}

// The review page's "Part _ of _" (decision D75): ticked and filled in when
// the disc's name and its main title's length say it is a part, unticked
// otherwise; the approval passes the part on, or a zero Part when unticked.
func TestReviewSuggestsAPart(t *testing.T) {
	b := newBackend()
	half := &makemkv.Disc{Name: "Kill Bill: The Whole Bloody Affair Disc 1", Volume: "THE_WHOLE_BLOODY_AFFAIR_UHD_D1",
		Titles: []makemkv.Title{{Index: 4, Duration: 112*time.Minute + 43*time.Second, SizeBytes: 78 << 30, SourceFile: "00001.mpls"}}}
	b.jobs[5] = &jobs.Job{ID: 5, Drive: "/dev/sr0", State: jobs.NeedsYou, Disc: half, Titles: []int{4},
		Movie: &jobs.Movie{TMDbID: 414419, Title: "Kill Bill: The Whole Bloody Affair", Year: 2011, Runtime: 247}}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/5")
	for _, want := range []string{`name="is_part" value="on" id="is-part" checked`, `name="part" min="1" max="9" value="1"`, `name="parts" min="2" max="9" value="2"`, `<span class="row-value">part 1 of 2</span>`, "Discern thinks so", "1:52:43 of the film"} {
		if !strings.Contains(body, want) {
			t.Errorf("the review page lacks %q", want)
		}
	}
	// Nothing in the part control is required: without toggle.js the
	// fieldset isn't disabled, and a required empty number would block
	// every approval. The server checks the numbers.
	if strings.Contains(body, "required") {
		t.Error("the review page has a required field")
	}
	// The review page can cancel too, the set for a part.
	if _, body := get(t, srv, "/jobs/1"); !strings.Contains(body, `action="/jobs/1/cancel"`) || !strings.Contains(body, "Cancel job") {
		t.Error("the review page has no Cancel")
	}
	b.jobs[5].Part = &jobs.Part{Set: 7, Number: 1, Of: 2}
	if _, body := get(t, srv, "/jobs/5"); !strings.Contains(body, "Cancel the set") {
		t.Error("a part's review page doesn't say Cancel the set")
	}
	b.jobs[5].Part = nil

	// The suggestion judges the movie picked on the page: "D1" with no
	// movie suggests a part, but the picked film's runtime says the disc
	// holds all of it.
	b.jobs[6] = &jobs.Job{ID: 6, Drive: "/dev/sr0", State: jobs.NeedsYou, Titles: []int{0},
		Disc: &makemkv.Disc{Volume: "HP7_D1", Titles: []makemkv.Title{{Index: 0, Duration: 146 * time.Minute, SourceFile: "00800.mpls"}}}}
	if _, body := get(t, srv, "/jobs/6"); !strings.Contains(body, `id="is-part" checked`) {
		t.Error("D1 with no movie isn't suggested as a part")
	}
	if _, body := get(t, srv, "/jobs/6?tmdb=12444"); strings.Contains(body, `id="is-part" checked`) {
		t.Error("the picked film's runtime didn't count")
	}
	if _, body := get(t, srv, "/jobs/1"); strings.Contains(body, `id="is-part" checked`) || !strings.Contains(body, `<span class="row-value">no</span>`) {
		t.Error("a whole movie's disc is suggested as a part")
	}

	do(t, srv, "POST", "/jobs/5/approve", url.Values{"title": {"4"}, "is_part": {"on"}, "part": {"1"}, "parts": {"2"}}, true, nil)
	if b.part == nil || *b.part != (jobs.Part{Number: 1, Of: 2}) {
		t.Errorf("approved as part %+v, want 1 of 2", b.part)
	}
	do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}}, true, nil)
	if b.part == nil || *b.part != (jobs.Part{}) {
		t.Errorf("unticked: part %+v, want the zero Part (the whole movie)", b.part)
	}
	resp, body := do(t, srv, "POST", "/jobs/5/approve", url.Values{"title": {"4"}, "is_part": {"on"}, "part": {""}, "parts": {"2"}}, true, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "part number") {
		t.Errorf("no part number: %d", resp.StatusCode)
	}
}

// A part's page lists the set's discs, those not ripped yet too, and its
// cancel button says it cancels the set (decision D80).
func TestAPartsPageShowsTheSet(t *testing.T) {
	b := newBackend()
	b.jobs[5] = &jobs.Job{ID: 5, Drive: "/dev/sr0", State: jobs.WaitingForSet, Titles: []int{0},
		Movie: &jobs.Movie{TMDbID: 414419, Title: "Kill Bill: The Whole Bloody Affair", Year: 2011},
		Part:  &jobs.Part{Set: 7, Number: 1, Of: 2}}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/5")
	for _, want := range []string{"The movie's discs", `<a href="/jobs/5">job 5</a>`, "Part 1 of 2: waiting for the other discs", "Part 2: <span class=\"muted\">not ripped yet", "Cancel the set"} {
		if !strings.Contains(body, want) {
			t.Errorf("the part's page lacks %q", want)
		}
	}
}

// Every failure kind the engine records is explained in plain words on the
// failure page (decision D36).
func TestEveryFailureKindHasPlainWords(t *testing.T) {
	for _, k := range []string{
		jobs.KindDiscChanged, jobs.KindScanIncomplete, jobs.KindMakeMKVExit, jobs.KindMakeMKVExpired,
		jobs.KindRipStalled, jobs.KindRipHung, jobs.KindVerifySize, jobs.KindVerifyNoVideo,
		jobs.KindVerifyNoAudio, jobs.KindVerifyLossless,
	} {
		if p := explain(&jobs.Job{Failure: &jobs.Failure{Kind: k}, Note: "note"}); p.What == "note" || p.Todo == "" {
			t.Errorf("kind %q has no plain words", k)
		}
	}
}

// The poster across the dashboard goes to the drive that most needs the
// user: waiting for approval, then copying, then scanning, then any other
// job, then an idle drive; ties to the drive listed first (decision D90).
func TestPickHero(t *testing.T) {
	drive := func(name string, s jobs.State) driveCard {
		if s == "" {
			return driveCard{Name: name}
		}
		return driveCard{Name: name, Job: &card{Job: &jobs.Job{State: s}}}
	}
	for _, c := range []struct {
		drives []driveCard
		hero   string
		others string
	}{
		{[]driveCard{drive("a", ""), drive("b", jobs.Scanning)}, "b", "a"},
		{[]driveCard{drive("a", jobs.Scanning), drive("b", jobs.Ripping)}, "b", "a"},
		{[]driveCard{drive("a", jobs.Remuxing), drive("b", jobs.NeedsYou), drive("c", jobs.Detected)}, "b", "a c"},
		{[]driveCard{drive("a", jobs.Verifying), drive("b", jobs.Detected)}, "b", "a"},
		{[]driveCard{drive("a", jobs.Scanning), drive("b", jobs.BackingUp)}, "b", "a"},
		{[]driveCard{drive("a", ""), drive("b", jobs.Importing)}, "b", "a"},
		{[]driveCard{drive("a", jobs.Ripping), drive("b", jobs.Joining)}, "a", "b"},
		{[]driveCard{drive("a", "")}, "a", ""},
	} {
		hero, others := pickHero(c.drives)
		var names []string
		for _, d := range others {
			names = append(names, d.Name)
		}
		if hero == nil || hero.Name != c.hero || strings.Join(names, " ") != c.others {
			t.Errorf("%v: hero %v, others %v; want %s, %q", c.drives, hero, names, c.hero, c.others)
		}
	}
	if hero, others := pickHero(nil); hero != nil || others != nil {
		t.Error("no drives should give no hero")
	}
}

// The drawn disc's arc covers the scan's share of the ring, and stays
// within it for out-of-range values.
func TestDiscArc(t *testing.T) {
	for done, want := range map[float64]string{0: "0.0 590.6", 0.5: "295.3 590.6", 1: "590.6 590.6", -1: "0.0 590.6", 2: "590.6 590.6"} {
		if got := discArc(done); got != want {
			t.Errorf("discArc(%v) = %q; want %q", done, got, want)
		}
	}
}

// Until a film has a poster, the dashboard's drive shows a drawn disc with
// the disc's label, and a scan's progress as an arc along its ring; the
// poster's element is kept across refreshes by an id naming job and film
// (decision D90).
func TestHeroDrawsTheDiscUntilThereIsAPoster(t *testing.T) {
	b := newBackend()
	b.jobs[5] = &jobs.Job{ID: 5, Drive: "/dev/sr0", State: jobs.Scanning, Disc: &makemkv.Disc{Volume: "STAR_TREK_III"}, UpdatedAt: time.Now()}
	b.active = []int64{5}
	b.scan = map[string]makemkv.ScanProgress{"/dev/sr0": {Step: "Scanning contents", Done: 0.5}}
	_, body := get(t, newServer(t, b), "/fragments/jobs")
	for _, want := range []string{
		`<section class="hero busy working">`, `<svg class="disc"`, `stroke-dasharray="295.3 590.6"`,
		`<p class="disc-label">STAR_TREK_III</p>`, "MakeMKV: Scanning contents",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("a scanning disc without a poster is missing %q", want)
		}
	}
	if strings.Contains(body, "hero-art") {
		t.Error("a job without a poster shows one")
	}

	// Once the film is known and has a poster, the poster replaces the disc.
	b.jobs[5].State = jobs.NeedsYou
	b.jobs[5].Movie = &jobs.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}
	b.posters = map[int]string{603: "/nowhere/603.w780.png"}
	_, body = get(t, newServer(t, b), "/fragments/jobs")
	if !strings.Contains(body, `id="art-5-603" hx-preserve="true"`) || strings.Contains(body, `<svg class="disc"`) {
		t.Error("the poster should replace the drawn disc, kept by an id naming job and film")
	}
}

// A set being joined no longer holds a drive, but it is still copying the
// film: the dashboard shows it like a drive, with the poster when nothing
// needs the user more, and not among the recent jobs (decision D90).
func TestDashboardShowsAJoiningSet(t *testing.T) {
	b := newBackend()
	now := time.Now()
	b.jobs[6] = &jobs.Job{ID: 6, Drive: "/dev/sr0", State: jobs.Joining, Progress: 0.5, UpdatedAt: now,
		Movie: &jobs.Movie{TMDbID: 414419, Title: "Kill Bill: The Whole Bloody Affair", Year: 2011},
		Part:  &jobs.Part{Set: 1, Number: 2, Of: 2}}
	b.jobs[7] = &jobs.Job{ID: 7, Drive: "/dev/sr0", State: jobs.WaitingForSet, UpdatedAt: now, Part: &jobs.Part{Set: 2, Number: 1, Of: 2}}
	b.events = map[int64][]jobs.Event{6: {{At: now.Add(-3 * time.Minute), From: jobs.WaitingForSet, To: jobs.Joining}}}
	b.posters = map[int]string{414419: "/nowhere/414419.w780.jpg"}
	b.recent = []int64{6, 4}

	// Another drive copying the film keeps the poster: listed first.
	b.active = []int64{2}
	_, body := get(t, newServer(t, b), "/fragments/jobs")
	if !strings.Contains(body, "Disc set") || !strings.Contains(body, "Joining the discs 50%") || strings.Contains(body, "art-6-414419") {
		t.Error("with sr1 ripping, the join should be a card named Disc set")
	}

	// With no drive busy, the join takes the poster, timed, and leaves Recent.
	b.active = []int64{}
	_, body = get(t, newServer(t, b), "/fragments/jobs")
	for _, want := range []string{
		`id="art-6-414419"`, "Kill Bill: The Whole Bloody Affair", "Set of 2 discs", "Joining the discs 50%",
		`<progress class="bar" max="100" value="50">`, "3:0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("a joining set without a busy drive is missing %q", want)
		}
	}
	if strings.Count(body, `href="/jobs/6"`) != 1 {
		t.Error("the joining set should be shown once, not again among the recent jobs")
	}
	if strings.Contains(body, `href="/jobs/7"`) {
		t.Error("a part waiting for its set is not copying: it shouldn't be shown like a drive")
	}
}

// A job's page takes the dashboard's poster, shorter, with what it is doing
// over it (decision D93); the review page keeps its own layout for now.
func TestJobPageHasThePoster(t *testing.T) {
	b := newBackend()
	b.jobs[4].Movie = &jobs.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}
	b.jobs[4].Target = jobs.TargetRadarr
	b.posters = map[int]string{603: "/nowhere/603.w780.jpg"}
	srv := newServer(t, b)

	_, body := get(t, srv, "/jobs/4")
	for _, want := range []string{
		`<body class="job">`, `<section class="hero job-hero">`, `<img class="hero-art" src="/posters/603" alt="">`,
		`<div id="status" class="status ok">`, `<h1 class="hero-title">The Matrix</h1>`, `1999 · Drive <span title="/dev/sr0">sr0</span>`,
		`<li class="done"><span>Import to Radarr</span>`, `<a href="/" class="button">← All jobs</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("a done job's page is missing %q", want)
		}
	}
	if _, body := get(t, srv, "/jobs/3"); !strings.Contains(body, `class="status bad"`) || !strings.Contains(body, `<li class="failed">`) {
		t.Error("a failed job's page should be marked bad, with its failed step")
	}
	_, body = get(t, srv, "/jobs/1")
	if !strings.Contains(body, `<body class="job">`) || strings.Contains(body, "job-hero") || !strings.Contains(body, `<section class="review-page">`) ||
		!strings.Contains(body, `<div class="sheet">`) {
		t.Error("the review page should be a sheet over the poster (D94)")
	}
}

// While a job moves, only #status refreshes: the title stays put, and a page
// drawn before the poster was fetched reloads once it is there.
func TestJobPageReloadsForItsPoster(t *testing.T) {
	b := newBackend()
	b.jobs[2].Movie = &jobs.Movie{TMDbID: 603, Title: "The Matrix", Year: 1999}
	srv := newServer(t, b)

	_, body := get(t, srv, "/jobs/2")
	if !strings.Contains(body, `hx-get="/fragments/jobs/2?poster=none"`) {
		t.Error("a page drawn without a poster doesn't ask for it")
	}
	resp, body := get(t, srv, "/fragments/jobs/2?poster=none")
	if strings.Contains(body, "hero-title") {
		t.Error("the title is inside the 2-second refresh")
	}
	if resp.Header.Get("HX-Refresh") != "" {
		t.Error("the page reloads with no poster to show")
	}

	b.posters = map[int]string{603: "/nowhere/603.w780.jpg"}
	if resp, _ := get(t, srv, "/fragments/jobs/2?poster=none"); resp.Header.Get("HX-Refresh") != "true" {
		t.Error("the page doesn't reload when the poster arrives")
	}
	if resp, _ := get(t, srv, "/fragments/jobs/2"); resp.Header.Get("HX-Refresh") != "" {
		t.Error("a page that has its poster reloads anyway")
	}
	if _, body := get(t, srv, "/jobs/2"); strings.Contains(body, "poster=none") {
		t.Error("a page with its poster still asks for it")
	}
}

// The review sheet puts the decision first (decision D94): what Discern
// suggests, the chosen title and Rip, then the rows; the movie comes after
// them, or first while it is unknown.
func TestReviewSheetPutsTheDecisionFirst(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1")
	order := []string{`<div class="sheet">`, "Suggested because", `name="title" value="0"`, "Rip and import",
		`<span class="row-value">`, "Wrong movie? Search", "Cancel job"}
	at := 0
	for _, want := range order {
		i := strings.Index(body[at:], want)
		if i < 0 {
			t.Fatalf("the sheet lacks %q after %q", want, body[:at][max(0, at-60):])
		}
		at += i
	}
	if strings.Contains(body, "review-blur") {
		t.Error("a blurred poster without a poster")
	}
	b.posters = map[int]string{603: "/nowhere/603.w780.jpg"}
	if _, body := get(t, srv, "/jobs/1"); !strings.Contains(body, `<img class="review-blur" src="/posters/603" alt="">`) {
		t.Error("the review page doesn't blur the poster behind the sheet")
	}

	b.jobs[1].Movie = nil
	_, body = get(t, srv, "/jobs/1")
	if find, rip := strings.Index(body, "Find the movie"), strings.Index(body, "Rip and import"); find < 0 || find > rip {
		t.Error("an unknown movie should be asked for before the Rip button")
	}
}

// Settings and the login page take the poster pages' look (decision D95):
// Settings as rows with language toggles, the login page with the drawn
// disc and the name, and nothing of the library.
func TestSettingsAndLoginLook(t *testing.T) {
	srv := newServer(t, newBackend())
	_, body := get(t, srv, "/settings")
	for _, want := range []string{
		`<body class="settings-page">`, `<h1 class="page-title">Settings</h1>`, `<form method="post" action="/settings" class="settings">`,
		`<p class="choice"><label><input type="checkbox" name="eject" value="on"`, `<p class="choice select">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page is missing %q", want)
		}
	}
	resp, body := do(t, srv, "GET", "/login", nil, false, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `<div class="login-disc"><svg class="disc"`) || !strings.Contains(body, `<h1 class="page-title">Discern</h1>`) {
		t.Errorf("login page: %d; want the drawn disc and the name", resp.StatusCode)
	}
	if strings.Contains(body, "/posters/") || strings.Contains(body, `class="arc"`) {
		t.Error("the login page shows a poster or a scan's progress")
	}
}

// The Settings page offers both import targets, greys out one that isn't
// ready with the reason, and saves the choice and the naming preset
// (decisions D96, D99).
func TestSettingsImportTarget(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	_, body := get(t, srv, "/settings")
	for _, want := range []string{
		`name="target" value="radarr" id="target-radarr" checked`,
		`name="target" value="library" id="target-library"  disabled>`,
		`Not ready: there is no library folder: set DISCERN_LIBRARY_DIR.`,
		`name="naming" value="plex" checked`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("settings page is missing %q", want)
		}
	}
	b.targets = []app.TargetOption{{Target: jobs.TargetRadarr, Ready: true}, {Target: jobs.TargetLibrary, Ready: true}}
	resp, _ := do(t, srv, "POST", "/settings", url.Values{"target": {"library"}, "naming": {"jellyfin"}, "auto_import": {"off"}, "languages": {"default"}},
		true, map[string]string{"Origin": srv.URL})
	if resp.StatusCode != http.StatusSeeOther || b.settings == nil || b.settings.Target != jobs.TargetLibrary || b.settings.Naming != settings.NamingJellyfin {
		t.Fatalf("status %d, saved %+v", resp.StatusCode, b.settings)
	}
	if _, body := get(t, srv, "/settings"); !strings.Contains(body, `value="library" id="target-library" checked`) ||
		!strings.Contains(body, `name="naming" value="jellyfin" checked`) {
		t.Error("the saved choice isn't shown")
	}
}

// The review page says where the rip will go, warns when the target already
// has the film (decision D105), and says why nothing can be approved when no
// target is ready.
func TestReviewShowsTheTarget(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	id := "1"
	if _, body := get(t, srv, "/jobs/"+id); !strings.Contains(body, "Goes into Radarr") {
		t.Error("the review page doesn't say where the rip goes")
	}
	b.settings = &settings.Settings{Target: jobs.TargetLibrary}
	j := b.jobs[1]
	j.Selection = &jobs.Selection{Confidence: jobs.High, Reason: "known disc", Has: "the library already has The Matrix (1999)"}
	_, body := get(t, srv, "/jobs/"+id)
	for _, want := range []string{"Goes into your library folder", "The library already has The Matrix (1999). Discern never replaces a film"} {
		if !strings.Contains(body, want) {
			t.Errorf("review page is missing %q", want)
		}
	}
	b.targetErr = errors.New("staging and the library are on different filesystems")
	if _, body := get(t, srv, "/jobs/"+id); !strings.Contains(body, "Nothing can be approved now: Staging and the library are on different filesystems.") {
		t.Error("a target that isn't ready isn't explained")
	}
}

// A library job's labels and import step name the library.
func TestLibraryJobLabels(t *testing.T) {
	j := &jobs.Job{State: jobs.Done, Target: jobs.TargetLibrary}
	if got := doing(j); got != "In the library" {
		t.Errorf("done: %q", got)
	}
	j.State = jobs.Importing
	if got := doing(j); got != "Moving into the library" {
		t.Errorf("importing: %q", got)
	}
	steps := stepsFor(j, nil, time.Now())
	if last := steps[len(steps)-1]; last.Name != "Move into the library" || last.State != "now" {
		t.Errorf("last step %+v", last)
	}
	if steps := stepsFor(&jobs.Job{State: jobs.NeedsYou}, nil, time.Now()); steps[len(steps)-1].Name != "Import" {
		t.Errorf("before approval the step is %q", steps[len(steps)-1].Name)
	}
}

// Without Radarr or a TMDb token, a film TheDiscDB doesn't list is typed in
// by title and year (decisions D98, D106), and approved without an id.
func TestReviewTakesATypedMovie(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	if _, body := get(t, srv, "/jobs/1"); strings.Contains(body, "Type its title and year") {
		t.Error("the typed-title form shows though Radarr searches")
	}
	b.search = app.SearchDiscDB
	_, body := get(t, srv, "/jobs/1?name=Obscure+Film&year=1971")
	for _, want := range []string{
		"Type its title and year", "typed in, no TMDb id",
		`<input type="hidden" name="movie_name" value="Obscure Film">`,
		`<input type="hidden" name="movie_year" value="1971">`,
		`<input type="hidden" name="tmdb_id" value="">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("review page is missing %q", want)
		}
	}
	// A refused year is reported, and what was typed stays in the form,
	// but nothing reaches the approve form.
	_, body = get(t, srv, "/jobs/1?name=Obscure&year=19x1")
	for _, want := range []string{"isn&#39;t a year", `name="name" aria-label="Title" placeholder="Title" maxlength="200" value="Obscure"`, `value="19x1"`, "<details class=\"by-id\" open>"} {
		if !strings.Contains(body, want) {
			t.Errorf("refused year: page is missing %q", want)
		}
	}
	if strings.Contains(body, `name="movie_name"`) {
		t.Error("a refused title reached the approve form")
	}
	resp, _ := do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "tmdb_id": {"604"}, "movie_name": {" Obscure Film "}, "movie_year": {"1971"}}, true, nil)
	if resp.StatusCode != http.StatusSeeOther || b.movie == nil || *b.movie != (jobs.Movie{Title: "Obscure Film", Year: 1971}) {
		t.Fatalf("approve: %d, movie %+v", resp.StatusCode, b.movie)
	}
	resp, _ = do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {"0"}, "movie_name": {"x"}, "movie_year": {"1800"}}, true, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("a year of 1800 was approved: %d", resp.StatusCode)
	}
}

// Settings says which movie search is in use, and what is missing without
// Radarr or TMDb (decision D98).
func TestSettingsNamesTheMovieSearch(t *testing.T) {
	b := newBackend()
	srv := newServer(t, b)
	if _, body := get(t, srv, "/settings"); !strings.Contains(body, "<span>Movie search</span><span>Radarr</span>") || strings.Contains(body, "no posters") {
		t.Error("Radarr's search isn't named")
	}
	b.search = app.SearchDiscDB
	if _, body := get(t, srv, "/settings"); !strings.Contains(body, "film list only") || !strings.Contains(body, "There are no posters") {
		t.Error("the gaps without a search aren't explained")
	}
}

// Two cuts are shown side by side, each with its own edition box; only the
// chosen title's edition is approved, and a refused approval keeps what was
// typed (decision D110).
func TestPickingACut(t *testing.T) {
	b := newBackend()
	j := b.jobs[1]
	j.Titles = []int{0}
	j.Selection = &jobs.Selection{Titles: []int{0}, Choices: []int{0, 1}, Confidence: jobs.Low, Reason: "two",
		Holds: []string{"title 1 could be another cut"}, Editions: map[int]string{0: "Director's Cut"}}
	srv := newServer(t, b)
	_, body := get(t, srv, "/jobs/1")
	for _, want := range []string{
		"<legend>Which cut?</legend>",
		`<input type="radio" name="title" value="0" checked>`, `<input type="radio" name="title" value="1">`,
		`<input name="edition_0" list="editions" maxlength="60" value="Director&#39;s Cut"`,
		`<input name="edition_1" list="editions" maxlength="60" value=""`,
		`<option value="Theatrical Cut">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("job page is missing %q", want)
		}
	}
	form := url.Values{"title": {"1"}, "tmdb_id": {"603"}, "edition_0": {"Director's Cut"}, "edition_1": {"My <Cut>"}}
	if resp, _ := do(t, srv, "POST", "/jobs/1/approve", form, true, nil); resp.StatusCode != 303 {
		t.Fatalf("approve: %d", resp.StatusCode)
	}
	if !slices.Equal(b.approved, []int{1}) || b.edition != "My <Cut>" {
		t.Errorf("approved %v as %q", b.approved, b.edition)
	}
	b.failNext = errors.New("refused")
	_, body = do(t, srv, "POST", "/jobs/1/approve", form, true, nil)
	for _, want := range []string{`name="title" value="1" checked>`, `value="My &lt;Cut&gt;"`, `value="Director&#39;s Cut"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the refused approval lost %q", want)
		}
	}
}

// An edition typed for a cut that isn't the picked one is refused, not
// dropped: the user may have meant that cut.
func TestAnEditionOnTheOtherCutIsRefused(t *testing.T) {
	b := newBackend()
	b.jobs[1].Titles = []int{0}
	b.jobs[1].Selection = &jobs.Selection{Titles: []int{0}, Choices: []int{0, 1}, Confidence: jobs.Low, Editions: map[int]string{0: "Director's Cut"}}
	srv := newServer(t, b)
	for _, c := range []struct {
		picked, other string // the title picked, and the other one's box
		ok            bool
	}{
		{"0", "Theatrical Cut", false},
		{"0", " ", true},
		{"1", "Final Cut", false},
		{"1", "Director's Cut", true}, // the suggestion, left alone
		{"1", "", true},
	} {
		b.approved = nil
		box := map[string]string{"0": "edition_1", "1": "edition_0"}[c.picked]
		resp, body := do(t, srv, "POST", "/jobs/1/approve", url.Values{"title": {c.picked}, "tmdb_id": {"603"}, box: {c.other}}, true, nil)
		if (resp.StatusCode == 303) != c.ok || (b.approved != nil) != c.ok {
			t.Errorf("title %s with %q on the other: %d, approved %v", c.picked, c.other, resp.StatusCode, b.approved)
		}
		if !c.ok && (!strings.Contains(body, "but title "+c.picked+" is picked") || !strings.Contains(body, `value="`+c.other+`"`)) {
			t.Errorf("title %s with %q on the other: the page doesn't say so, or lost it", c.picked, c.other)
		}
	}
}

// Changing the movie keeps the picked cut and its edition, which cuts.js
// adds to the search's address. Another website can't pick a title.
func TestAMovieSearchKeepsTheCut(t *testing.T) {
	b := newBackend()
	b.jobs[1].Titles = []int{0}
	b.jobs[1].Selection = &jobs.Selection{Titles: []int{0}, Choices: []int{0, 1}, Confidence: jobs.Low}
	srv := newServer(t, b)
	picked, typed := `name="title" value="1" checked>`, `name="edition_1" list="editions" maxlength="60" value="Theatrical Cut"`
	for _, q := range []string{"q=matrix", "tmdb=603"} {
		_, body := get(t, srv, "/jobs/1?"+q+"&title=1&edition_1=Theatrical+Cut")
		if !strings.Contains(body, picked) || !strings.Contains(body, typed) {
			t.Errorf("%s lost the picked cut or its edition", q)
		}
	}
	_, body := do(t, srv, "GET", "/jobs/1?title=1&edition_1=Theatrical+Cut", nil, true, map[string]string{"Sec-Fetch-Site": "cross-site"})
	if strings.Contains(body, picked) || strings.Contains(body, typed) {
		t.Error("a link on another website picked a title")
	}
	if resp, js := get(t, srv, "/static/cuts.js"); resp.StatusCode != 200 || !strings.Contains(body, `<script src="/static/cuts.js" defer></script>`) || !strings.Contains(js, "edition_") {
		t.Errorf("/static/cuts.js: %d, or the page doesn't load it", resp.StatusCode)
	}
}
