// Package web serves Discern's UI: server-rendered pages (html/template),
// with htmx refreshing the parts that change, such as rip progress
// (decision D4). Everything, templates and htmx included, is built into the
// binary.
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/danvanton/discern/internal/app"
	"github.com/danvanton/discern/internal/discdb"
	"github.com/danvanton/discern/internal/drive"
	"github.com/danvanton/discern/internal/jobs"
	"github.com/danvanton/discern/internal/lang"
	"github.com/danvanton/discern/internal/makemkv"
	"github.com/danvanton/discern/internal/settings"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// The bundled title font (decision D92) is served as font/woff2 whatever the
// system's own type table says: the static files come with nosniff.
func init() {
	if err := mime.AddExtensionType(".woff2", "font/woff2"); err != nil {
		panic(err)
	}
}

// Backend is what the UI needs from the rest of Discern. *app.App provides
// it; tests use a fake.
type Backend interface {
	Job(ctx context.Context, id int64) (*jobs.Job, error)
	Events(ctx context.Context, id int64) ([]jobs.Event, error)
	ActiveJobs(ctx context.Context) ([]*jobs.Job, error)
	RecentJobs(ctx context.Context, n int) ([]*jobs.Job, error)
	DriveList() []string
	Pending(drive string) bool
	DiscInserted(ctx context.Context, drive string) (*jobs.Job, error)
	Approve(ctx context.Context, id int64, a jobs.Approval) error
	// RetryWithBackup rips a job that failed ripping again with Backup +
	// remux (D69).
	RetryWithBackup(ctx context.Context, id int64) error
	// ExtrasReady says why extras can't be kept beside a film imported into
	// t, or nil (D121); RetryExtras tries a finished job's failed ones
	// again (D125).
	ExtrasReady(t jobs.Target) error
	RetryExtras(ctx context.Context, id int64) error
	SearchMovies(ctx context.Context, term string) ([]jobs.Movie, error)
	Retry(ctx context.Context, id int64) error
	Cancel(ctx context.Context, id int64) error
	LookupMovie(ctx context.Context, tmdbID int) (*jobs.Movie, error)
	// MovieSearch names the movie search in use (decision D98): "Radarr",
	// "TMDb", or "TheDiscDB" when there is only TheDiscDB's film list.
	MovieSearch() string
	Health(ctx context.Context) []app.Check
	Settings(ctx context.Context) (settings.Settings, error)
	SaveSettings(ctx context.Context, st settings.Settings) error
	// The import targets (decisions D96, D104): each with whether it is
	// ready, the one the saved settings choose, and the one a job approved
	// now takes, or why it can't.
	TargetOptions() []app.TargetOption
	CurrentTarget(st settings.Settings) jobs.Target
	Target(ctx context.Context) (jobs.Target, error)
	// For the redesigned pages (decisions D23, D29-D31).
	Poster(tmdbID int) (path, contentType string, ok bool)
	Live(drive string) (makemkv.Live, bool)
	ScanProgress(drive string) (makemkv.ScanProgress, bool)
	DriveState(drive string) drive.State
	// Diagnostics returns the folder of a saved diagnostics bundle (D37).
	Diagnostics(name string) (dir string, ok bool)
	// DiscIndex is TheDiscDB's index in use, or nil (D38).
	DiscIndex() *discdb.Index
	// TrialTally is how auto-import's trial has gone (D62).
	TrialTally(ctx context.Context) (jobs.TrialTally, error)
	// SetJobs lists a multi-disc set's discs (D76).
	SetJobs(ctx context.Context, set int64) ([]*jobs.Job, error)
	// WaitingJobs lists set parts waiting for their set or joining it (D76).
	WaitingJobs(ctx context.Context) ([]*jobs.Job, error)
}

// Options configures the server.
type Options struct {
	Username, Password string
	NoAuth             bool         // development only
	Sessions           Sessions     // where sign-ins are kept; needed unless NoAuth
	APIKey             string       // for scripts reading /api/ and /metrics (D88); empty: none
	Metrics            http.Handler // serves /metrics; nil: no such page
	SecureCookie       bool         // mark the login cookie Secure (D89)
	Version            string
	Log                *slog.Logger
}

type server struct {
	b      Backend
	opt    Options
	pages  map[string]*template.Template
	log    *slog.Logger
	guards *loginGuard
	now    func() time.Time

	trialWarned  atomic.Bool // the trial tally's read failure was logged as a warning
	secureWarned atomic.Bool // a sign-in over plain HTTP with a Secure cookie was logged
}

// New returns the UI's handler.
func New(b Backend, opt Options) (http.Handler, error) {
	if !opt.NoAuth && (opt.Username == "" || opt.Password == "") {
		return nil, errors.New("web UI needs a username and password, or NoAuth for development")
	}
	if !opt.NoAuth && opt.Sessions == nil {
		return nil, errors.New("web UI needs somewhere to keep sign-in sessions")
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	s := &server{b: b, opt: opt, pages: map[string]*template.Template{}, log: opt.Log, guards: newLoginGuard(), now: time.Now}
	for _, page := range []string{"dashboard.html", "job.html", "settings.html"} {
		t, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/fragments.html", "templates/"+page)
		if err != nil {
			return nil, err
		}
		s.pages[page] = t
	}
	// The login page draws the disc from the fragments; it has no layout.
	login, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/fragments.html", "templates/login.html")
	if err != nil {
		return nil, err
	}
	s.pages["login.html"] = login
	if !opt.NoAuth {
		if err := s.checkLogin(context.Background()); err != nil {
			return nil, err
		}
	}
	static, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.dashboard)
	mux.HandleFunc("GET /jobs/{id}", s.jobPage)
	mux.HandleFunc("GET /fragments/jobs", s.jobsFragment)
	mux.HandleFunc("GET /fragments/jobs/{id}", s.jobFragment)
	mux.HandleFunc("GET /fragments/health", s.healthFragment)
	mux.HandleFunc("POST /jobs/{id}/approve", s.approve)
	mux.HandleFunc("POST /jobs/{id}/retry", s.action(b.Retry))
	mux.HandleFunc("POST /jobs/{id}/retry-backup", s.action(b.RetryWithBackup))
	mux.HandleFunc("POST /jobs/{id}/retry-extras", s.action(b.RetryExtras))
	mux.HandleFunc("POST /jobs/{id}/cancel", s.action(b.Cancel))
	mux.HandleFunc("POST /drives/scan", s.scanDrive)
	mux.HandleFunc("GET /settings", s.settingsPage)
	mux.HandleFunc("POST /settings", s.saveSettings)
	mux.HandleFunc("GET /api/v1/jobs", s.apiJobs)
	mux.HandleFunc("GET /posters/{tmdb}", s.poster)
	mux.HandleFunc("GET /jobs/{id}/diagnostics.zip", s.diagnostics)
	if opt.Metrics != nil {
		mux.Handle("GET /metrics", opt.Metrics)
	}

	// Health endpoints sit outside the login, for container health checks.
	// They say whether Discern works, never anything secret. So do the
	// login page and the static files it needs (the stylesheet; htmx and
	// toggle.js hold nothing secret either).
	root := http.NewServeMux()
	root.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	root.HandleFunc("GET /login", s.loginPage)
	root.Handle("POST /login", sameOrigin(http.HandlerFunc(s.login)))
	root.Handle("POST /logout", sameOrigin(http.HandlerFunc(s.logout)))
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	root.HandleFunc("GET /readyz", s.readyz)
	root.Handle("/", s.auth(sameOrigin(mux)))
	return securityHeaders(limitBody(root)), nil
}

// securityHeaders keeps the UI from being framed or loading anything from
// elsewhere. Nothing in it is inline, so the policy can be strict.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
			"form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// limitBody caps request bodies: the UI's forms are tiny.
func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		next.ServeHTTP(w, r)
	})
}

// loginGuard counts failed logins per client address and blocks an address
// after maxFailures in a row, for lockout. It makes guessing the password
// slow: 10 tries every 15 minutes instead of thousands a second. Wrong API
// keys are counted the same way, apart from the logins.
//
// Behind a reverse proxy every request comes from the proxy's address, so a
// lockout then blocks everyone using that proxy for a while; that is the
// price of not trusting forwarded headers, which a client could fake.
type loginGuard struct {
	mu      sync.Mutex
	entries map[string]*failures
	now     func() time.Time
}

type failures struct {
	count int
	until time.Time // blocked until then
}

const (
	maxFailures = 10
	lockout     = 15 * time.Minute
)

func newLoginGuard() *loginGuard {
	return &loginGuard{entries: map[string]*failures{}, now: time.Now}
}

// blocked returns how long ip must still wait, or 0.
func (g *loginGuard) blocked(ip string) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if f := g.entries[ip]; f != nil {
		if wait := f.until.Sub(g.now()); wait > 0 {
			return wait
		}
	}
	return 0
}

// fail records a failed login and returns the count so far.
func (g *loginGuard) fail(ip string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.entries[ip]
	if f == nil || (!f.until.IsZero() && g.now().After(f.until)) {
		f = &failures{}
		g.entries[ip] = f
	}
	f.count++
	if f.count >= maxFailures {
		f.until = g.now().Add(lockout)
	}
	return f.count
}

func (g *loginGuard) reset(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.entries, ip)
}

// clientIP is the address the connection came from, without the port.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// sameOrigin blocks cross-site request forgery: a browser sends its cookie
// with some requests another website causes (SameSite=Lax still allows a
// link), and signing in from another site's form must fail too.
// Changes are only accepted from Discern's own pages, which a browser marks
// with an Origin header of this host (or Sec-Fetch-Site: same-origin).
// Requests with neither header come from scripts like curl, which don't send
// stored credentials by themselves.
func sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !fromThisSite(r) {
			http.Error(w, "this request came from another website and was refused", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func fromThisSite(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		return err == nil && u.Host == r.Host
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin" || site == "none"
	}
	return true
}

// Pages.

// chrome is what every page's header needs.
type chrome struct {
	Version string
	SignOut bool // show the Sign out button: there is a login
}

func (s *server) chrome() chrome { return chrome{Version: s.opt.Version, SignOut: !s.opt.NoAuth} }

type dashboardData struct {
	chrome
	Drives []driveCard
	// Hero is the drive shown with its film's poster across the page, and
	// Others the rest, as cards (decision D90). Hero is nil with no drives.
	Hero   *driveCard
	Others []driveCard
	Recent []card
	Error  string
}

// heroRank orders drives for the dashboard's poster (decision D90): a job
// waiting for the user first, then one copying the film (a set being joined
// too), then a scan, then any other job, and an idle drive last.
func heroRank(d driveCard) int {
	if d.Job == nil {
		return 4
	}
	switch s := d.Job.Job.State; {
	case s == jobs.NeedsYou:
		return 0
	case copying(s):
		return 1
	case s == jobs.Detected || s == jobs.Scanning:
		return 2
	}
	return 3
}

// pickHero splits the drives into the one shown with the poster and the
// rest, keeping their order. Ties go to the drive listed first.
func pickHero(drives []driveCard) (*driveCard, []driveCard) {
	if len(drives) == 0 {
		return nil, nil
	}
	best := 0
	for i, d := range drives {
		if heroRank(d) < heroRank(drives[best]) {
			best = i
		}
	}
	hero := drives[best]
	others := slices.Concat(drives[:best], drives[best+1:])
	return &hero, others
}

// dashboardData lists each drive with its job, or its tray's state, and the
// recent jobs. A job on a drive Discern no longer manages still gets a card.
func (s *server) dashboardData(ctx context.Context) (dashboardData, error) {
	active, err := s.b.ActiveJobs(ctx)
	if err != nil {
		return dashboardData{}, err
	}
	recent, err := s.b.RecentJobs(ctx, app.RecentShown)
	if err != nil {
		return dashboardData{}, err
	}
	now := time.Now()
	d := dashboardData{chrome: s.chrome()}
	byDrive := map[string]*jobs.Job{}
	for _, j := range active {
		byDrive[j.Drive] = j // one active job per drive (the store's unique index)
	}
	paths := s.b.DriveList()
	for _, j := range active {
		if !slices.Contains(paths, j.Drive) {
			paths = append(paths, j.Drive)
		}
	}
	for _, p := range paths {
		dc := driveCard{Path: p, Name: driveName(p), Tray: s.b.DriveState(p), Pending: s.b.Pending(p)}
		if j := byDrive[p]; j != nil {
			c, err := s.cardFor(ctx, j, nil, now)
			if err != nil {
				return dashboardData{}, err
			}
			dc.Job = &c
		}
		d.Drives = append(d.Drives, dc)
	}
	// A set being joined no longer holds a drive, but it is still copying
	// the film: it is shown like a drive, and so not among the recent jobs.
	waiting, err := s.b.WaitingJobs(ctx)
	if err != nil {
		return dashboardData{}, err
	}
	for _, j := range waiting {
		if j.State != jobs.Joining {
			continue
		}
		c, err := s.cardFor(ctx, j, nil, now)
		if err != nil {
			return dashboardData{}, err
		}
		d.Drives = append(d.Drives, driveCard{Set: true, Job: &c})
	}
	d.Hero, d.Others = pickHero(d.Drives)
	for _, j := range recent {
		if j.State == jobs.Joining {
			continue
		}
		c, err := s.cardFor(ctx, j, nil, now)
		if err != nil {
			return dashboardData{}, err
		}
		d.Recent = append(d.Recent, c)
	}
	return d, nil
}

func (s *server) dashboard(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	d.Error = r.URL.Query().Get("error")
	s.render(w, http.StatusOK, "dashboard.html", "layout", d)
}

func (s *server) jobsFragment(w http.ResponseWriter, r *http.Request) {
	d, err := s.dashboardData(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, http.StatusOK, "dashboard.html", "jobs", d)
}

type jobData struct {
	chrome
	Job    *jobs.Job
	Card   card
	Steps  []step
	Events []jobs.Event
	Review review // the review page's parts, while the job needs the user
	Error  string
	// Set lists the discs of the job's set, part 1 first, when it is a
	// part of a split movie (D76); Job is nil for a part not ripped yet.
	Set []setRow
	// Extras lists what is kept beside the film, and RetryExtras offers to
	// try the failed ones again.
	Extras      []extraLine
	RetryExtras bool
}

type setRow struct {
	Number int
	Job    *jobs.Job
}

// jobView builds what the job page and its live fragment show.
func (s *server) jobView(ctx context.Context, j *jobs.Job) (jobData, error) {
	events, err := s.b.Events(ctx, j.ID)
	if err != nil {
		return jobData{}, err
	}
	now := time.Now()
	c, err := s.cardFor(ctx, j, events, now)
	if err != nil {
		return jobData{}, err
	}
	d := jobData{chrome: s.chrome(), Job: j, Card: c, Steps: stepsFor(j, events, now), Events: events,
		Extras: extraLines(j), RetryExtras: canRetryExtras(j, s.b.DriveState(j.Drive))}
	if j.Part != nil {
		parts, err := s.b.SetJobs(ctx, j.Part.Set)
		if err != nil {
			return jobData{}, err
		}
		for n := 1; n <= j.Part.Of; n++ {
			row := setRow{Number: n}
			for _, p := range parts {
				if p.Part != nil && p.Part.Number == n {
					row.Job = p
				}
			}
			d.Set = append(d.Set, row)
		}
	}
	return d, nil
}

func (s *server) loadJob(w http.ResponseWriter, r *http.Request) (*jobs.Job, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return nil, false
	}
	j, err := s.b.Job(r.Context(), id)
	if errors.Is(err, jobs.ErrNotFound) {
		http.NotFound(w, r)
		return nil, false
	}
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	return j, true
}

func (s *server) jobPage(w http.ResponseWriter, r *http.Request) {
	s.showJob(w, r, http.StatusOK, r.URL.Query().Get("error"))
}

func (s *server) showJob(w http.ResponseWriter, r *http.Request, status int, msg string) {
	j, ok := s.loadJob(w, r)
	if !ok {
		return
	}
	d, err := s.jobView(r.Context(), j)
	if err != nil {
		s.fail(w, err)
		return
	}
	d.Error = msg
	if j.State == jobs.NeedsYou {
		// A movie picked on the page comes from the address (a search result
		// or a typed id). A search and a pick ask Radarr and save posters, so
		// one sent from another website is ignored, like any change it tries.
		q, pick := r.URL.Query().Get("q"), r.URL.Query().Get("tmdb")
		name, year := r.URL.Query().Get("name"), r.URL.Query().Get("year")
		if !fromThisSite(r) {
			q, pick, name, year = "", "", "", ""
		}
		shown := j
		if r.Method == http.MethodPost {
			// A refused approval is shown as the user left it: their titles,
			// languages and movie, not the saved job's.
			form := *j
			form.Titles, form.Languages = postedTitles(r.PostForm), discLanguages(r.PostForm)
			form.Extras, _ = postedExtras(r.PostForm, form.Titles) // a bad number was refused already
			shown, pick = &form, r.PostForm.Get("tmdb_id")
			name, year = r.PostForm.Get("movie_name"), r.PostForm.Get("movie_year")
		}
		// A search or a pick carries the title, editions and extras chosen so
		// far (cuts.js), so changing the movie doesn't change them. The
		// extras can be ticked before a title is picked.
		sent := r.URL.Query()
		carried := r.Method == http.MethodGet && (sent.Has("title") || sent.Has("extra")) && fromThisSite(r)
		if carried {
			form := *j
			if sent.Has("title") {
				form.Titles = postedTitles(sent)
			}
			form.Extras, _ = postedExtras(sent, form.Titles)
			shown = &form
		}
		id, _ := strconv.Atoi(strings.TrimSpace(pick))
		var problem string
		typed, typedErr := typedMovie(name, year)
		d.Review, problem = s.reviewFor(r.Context(), shown, id, q, typed)
		d.Review.TypedForm = typedForm{Name: strings.TrimSpace(name), Year: strings.TrimSpace(year)}
		if typedErr != nil {
			// Both are said: a refused title doesn't hide another problem.
			msg := typedErr.Error()
			if problem != "" {
				msg += ". " + problem
			}
			problem = msg
		}
		if r.Method == http.MethodPost {
			d.Review.Part = postedPartForm(r.PostForm)
			d.Review.Groups.setEditions(r.PostForm)
			d.Review.Groups.setExtras(r.PostForm)
		}
		if carried {
			d.Review.Groups.setEditions(sent)
			d.Review.Groups.setExtras(sent)
		}
		if d.Error == "" {
			d.Error = problem
		}
	}
	s.render(w, status, "job.html", "layout", d)
}

func (s *server) jobFragment(w http.ResponseWriter, r *http.Request) {
	j, ok := s.loadJob(w, r)
	if !ok {
		return
	}
	// Once the job stops moving (it waits for the user, or ended), reload the
	// whole page: it then shows the approve form or the result, and stops
	// polling.
	refresh := !j.State.Active() || j.State == jobs.NeedsYou
	d, err := s.jobView(r.Context(), j)
	if err != nil {
		s.fail(w, err)
		return
	}
	// The poster sits outside this fragment: a page drawn before it was
	// fetched reloads once, to show it.
	if r.URL.Query().Get("poster") == "none" && d.Card.Poster {
		refresh = true
	}
	if refresh {
		w.Header().Set("HX-Refresh", "true")
	}
	s.render(w, http.StatusOK, "job.html", "status", d)
}

// poster serves a cached poster. It is behind the login like every page:
// which movies are in the drive is the owner's business.
func (s *server) poster(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("tmdb"))
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	p, ct, ok := s.b.Poster(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", ct)
	// A movie's poster doesn't change; a day saves the phone fetching it at
	// every refresh.
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// healthData is the dashboard's System list: the checks /readyz reports,
// and TheDiscDB's index, which Discern works without, so it isn't one; then
// the auto-import mode and its trial's tally (D62), when they can be read.
type healthData struct {
	Checks []app.Check
	Index  *discdb.Index
	Auto   settings.AutoImport
	Trial  jobs.TrialTally
	// Differed are the newest jobs where the user chose differently, at
	// most maxDiffered; More counts the rest.
	Differed []int64
	More     int
}

// maxDiffered is how many differing trial jobs the System list links.
const maxDiffered = 5

func (s *server) healthFragment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	d := healthData{Checks: s.b.Health(ctx), Index: s.b.DiscIndex()}
	if st, err := s.b.Settings(ctx); err == nil {
		d.Auto = st.AutoImport
	}
	if t, err := s.b.TrialTally(ctx); err == nil {
		d.Trial, d.Differed = t, t.Differed
		if len(d.Differed) > maxDiffered {
			d.Differed, d.More = d.Differed[:maxDiffered], len(d.Differed)-maxDiffered
		}
		s.trialWarned.Store(false)
	} else if s.trialWarned.CompareAndSwap(false, true) {
		// The fragment reloads every minute: a lasting failure is a
		// warning once, then debug.
		s.log.Warn("reading the auto-import trial", "err", err)
	} else {
		s.log.Debug("reading the auto-import trial", "err", err)
	}
	s.render(w, http.StatusOK, "dashboard.html", "health", d)
}

// Actions. Each one answers with a redirect (post, redirect, get), so the
// browser's back and reload buttons never repeat it.

func (s *server) approve(w http.ResponseWriter, r *http.Request) {
	j, ok := s.loadJob(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.showJob(w, r, http.StatusBadRequest, err.Error())
		return
	}
	var titles []int
	for _, v := range r.PostForm["title"] {
		n, err := strconv.Atoi(v)
		if err != nil {
			s.showJob(w, r, http.StatusBadRequest, fmt.Sprintf("%q is not a title number", v))
			return
		}
		titles = append(titles, n)
	}
	movie, err := typedMovie(r.PostForm.Get("movie_name"), r.PostForm.Get("movie_year"))
	if err != nil {
		s.showJob(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if v := strings.TrimSpace(r.PostForm.Get("tmdb_id")); movie == nil && v != "" && (j.Movie == nil || v != strconv.Itoa(j.Movie.TMDbID)) {
		id, err := strconv.Atoi(v)
		if err != nil || id <= 0 {
			s.showJob(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("%q is not a TMDb id", v))
			return
		}
		if movie, err = s.b.LookupMovie(r.Context(), id); err != nil {
			s.showJob(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("looking up TMDb %d: %v", id, err))
			return
		}
	}
	strategy := jobs.Unset // the strategy history decides (D66)
	switch r.PostForm.Get("strategy") {
	case "backup":
		strategy = jobs.Backup // "Rip with backup + remux" (D69)
	case "direct":
		strategy = jobs.Direct // "Rip directly", after backup + remux couldn't start
	}
	part, err := postedPart(r.PostForm)
	if err != nil {
		s.showJob(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	extras, err := postedExtras(r.PostForm, titles)
	if err != nil {
		s.showJob(w, r, http.StatusBadRequest, err.Error())
		return
	}
	a := jobs.Approval{Titles: titles, Movie: movie, Languages: discLanguages(r.PostForm), Strategy: strategy, Part: part, Extras: extras}
	if len(titles) == 1 {
		a.Edition = r.PostForm.Get(editionField(titles[0]))
		if other, ok := strayEdition(j, titles[0], r.PostForm); ok {
			s.showJob(w, r, http.StatusUnprocessableEntity, fmt.Sprintf(
				"You named an edition for title %d, but title %d is picked. Pick title %d, or empty its edition box.", other, titles[0], other))
			return
		}
	}
	if err := s.b.Approve(r.Context(), j.ID, a); err != nil {
		msg := err.Error()
		if errors.Is(err, jobs.ErrNoMovie) {
			// Worded here, where the form is: the engine doesn't know the page.
			msg = "Choose the movie first: search for it by name above the titles."
		}
		if errors.Is(err, jobs.ErrNoTitles) && j.Selection != nil && len(j.Selection.Choices) > 0 {
			msg = "Choose a cut: pick one of the titles at the top."
		}
		s.showJob(w, r, http.StatusUnprocessableEntity, msg)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", j.ID), http.StatusSeeOther)
}

// typedMovie reads a movie typed in by title and year (decision D106): nil
// when no title was typed. The engine checks the title's length and the
// year's range.
func typedMovie(title, year string) (*jobs.Movie, error) {
	title, year = strings.TrimSpace(title), strings.TrimSpace(year)
	if title == "" {
		return nil, nil
	}
	m := &jobs.Movie{Title: title}
	if year != "" {
		y, err := strconv.Atoi(year)
		if err != nil {
			return nil, fmt.Errorf("%q isn't a year", year)
		}
		m.Year = y
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

// postedPart reads the review page's "Part _ of _" (decision D75): the part
// when "This disc is one part" is ticked, else a zero Part, which says the
// disc is the whole movie. The engine checks the numbers.
func postedPart(f url.Values) (*jobs.Part, error) {
	if f.Get("is_part") != "on" {
		return &jobs.Part{}, nil
	}
	n, err1 := strconv.Atoi(strings.TrimSpace(f.Get("part")))
	of, err2 := strconv.Atoi(strings.TrimSpace(f.Get("parts")))
	if err1 != nil || err2 != nil {
		return nil, errors.New("give this disc's part number and how many parts the movie has")
	}
	return &jobs.Part{Number: n, Of: of}, nil
}

// postedPartForm shows a refused approval's "Part _ of _" as the user left
// it.
func postedPartForm(f url.Values) partForm {
	n, _ := strconv.Atoi(strings.TrimSpace(f.Get("part")))
	of, _ := strconv.Atoi(strings.TrimSpace(f.Get("parts")))
	if of == 0 {
		of = 2
	}
	return partForm{On: f.Get("is_part") == "on", Number: n, Of: of}
}

func (s *server) action(do func(context.Context, int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		j, ok := s.loadJob(w, r)
		if !ok {
			return
		}
		target := fmt.Sprintf("/jobs/%d", j.ID)
		if err := do(r.Context(), j.ID); err != nil {
			target += "?error=" + url.QueryEscape(err.Error())
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	}
}

func (s *server) scanDrive(w http.ResponseWriter, r *http.Request) {
	drive := r.PostFormValue("drive")
	j, err := s.b.DiscInserted(r.Context(), drive)
	if err != nil {
		http.Redirect(w, r, "/?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/jobs/%d", j.ID), http.StatusSeeOther)
}

// API and health.

type apiJob struct {
	ID       int64       `json:"id"`
	Drive    string      `json:"drive"`
	State    jobs.State  `json:"state"`
	Movie    *jobs.Movie `json:"movie"`
	Titles   []int       `json:"titles"`
	Note     string      `json:"note"`
	Progress float64     `json:"progress"`
	Updated  time.Time   `json:"updated"`
}

func toAPI(js []*jobs.Job) []apiJob {
	out := make([]apiJob, 0, len(js))
	for _, j := range js {
		out = append(out, apiJob{j.ID, j.Drive, j.State, j.Movie, j.Titles, j.Note, j.Progress, j.UpdatedAt})
	}
	return out
}

func (s *server) apiJobs(w http.ResponseWriter, r *http.Request) {
	active, err := s.b.ActiveJobs(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	recent, err := s.b.RecentJobs(r.Context(), 50)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": toAPI(active), "recent": toAPI(recent)})
}

// readyz answers 200 when everything Discern needs works, 503 otherwise. It
// is outside the login (for container health checks), so it says only which
// check failed: the details (error text with internal addresses and paths)
// are on the logged-in dashboard.
func (s *server) readyz(w http.ResponseWriter, r *http.Request) {
	type check struct {
		Name string `json:"name"`
		OK   bool   `json:"ok"`
	}
	var out []check
	status := http.StatusOK
	for _, c := range s.b.Health(r.Context()) {
		out = append(out, check{c.Name, c.OK})
		if !c.OK {
			status = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, status, map[string]any{"ok": status == http.StatusOK, "checks": out})
}

// Rendering.

func (s *server) render(w http.ResponseWriter, status int, page, name string, data any) {
	var buf strings.Builder
	if err := s.pages[page].ExecuteTemplate(&buf, name, data); err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write([]byte(buf.String()))
}

// fail logs the real error and shows the user a short one.
func (s *server) fail(w http.ResponseWriter, err error) {
	s.log.Error("web request failed", "err", err)
	http.Error(w, "something went wrong; see Discern's log", http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// The Settings page (decisions D21, D24, D25).

type settingsData struct {
	chrome
	Settings   settings.Settings
	Targets    []app.TargetOption
	Target     jobs.Target // the one the settings choose
	Naming     settings.Naming
	Search     string // the movie search in use (decision D98)
	Offline    bool   // that search is TheDiscDB's film list alone
	Choices    []lang.Language
	Audio      []string // ticked boxes, most preferred first
	FirstAudio string   // the preferred audio language
	Subtitles  []string
	ForcedOnly bool
	Commentary bool
	Saved      bool
	Ignored    bool // saved, but ticked languages weren't: MakeMKV's default is on
	Error      string
}

func (s *server) settingsPage(w http.ResponseWriter, r *http.Request) {
	st, err := s.b.Settings(r.Context())
	if err != nil {
		// Still show the page, with the defaults: saving it replaces the
		// values that can't be read, so the user can repair them here.
		s.log.Error("reading the settings", "err", err)
		s.showSettings(w, http.StatusOK, settingsData{Settings: settings.Defaults(),
			Error: fmt.Sprintf("The saved settings can't be read (%v). Saving this page replaces them.", err)}, nil)
		return
	}
	saved := r.URL.Query().Get("saved")
	s.showSettings(w, http.StatusOK, settingsData{Settings: st, Saved: saved != "", Ignored: saved == "ignored"}, nil)
}

func (s *server) saveSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.showSettings(w, http.StatusBadRequest, settingsData{Settings: settings.Defaults(), Error: err.Error()}, nil)
		return
	}
	f := r.PostForm
	// The preferred language goes first, and counts as ticked; the others
	// follow in the page's order. The order is the tracks' order in the file.
	audio := inChoiceOrder(f["audio"])
	if first := f.Get("first_audio"); first != "" {
		audio = append([]string{first}, slices.DeleteFunc(audio, func(c string) bool { return c == first })...)
	}
	langs := &settings.Languages{
		Audio:      audio,
		Subtitles:  inChoiceOrder(f["subtitles"]),
		ForcedOnly: f.Get("forced_only") == "on",
		Commentary: f.Get("commentary") == "on",
	}
	st := settings.Settings{Eject: f.Get("eject") == "on", AutoImport: settings.AutoImport(f.Get("auto_import")),
		Target: jobs.Target(f.Get("target")), Naming: settings.Naming(f.Get("naming"))}
	if f.Get("languages") == "chosen" {
		st.Languages = langs
	}
	if err := s.b.SaveSettings(r.Context(), st); err != nil {
		s.showSettings(w, http.StatusUnprocessableEntity, settingsData{Settings: st, Error: err.Error()}, langs)
		return
	}
	// With MakeMKV's default on, settings.js disables the language choices,
	// so they aren't sent. If they arrive anyway (the script didn't run),
	// they aren't saved, and the page says so rather than drop them silently.
	saved := "1"
	if st.Languages == nil && len(audio)+len(langs.Subtitles) > 0 {
		saved = "ignored"
	}
	http.Redirect(w, r, "/settings?saved="+saved, http.StatusSeeOther)
}

// showSettings renders the page. form, if set, is what was submitted, so a
// rejected form keeps its boxes; otherwise the saved languages are shown.
func (s *server) showSettings(w http.ResponseWriter, status int, d settingsData, form *settings.Languages) {
	d.chrome, d.Choices = s.chrome(), lang.All
	if d.Settings.AutoImport.Validate() != nil {
		d.Settings.AutoImport = settings.AutoOff // unset, or unknown: off
	}
	d.Targets, d.Target, d.Naming = s.b.TargetOptions(), s.b.CurrentTarget(d.Settings), d.Settings.Naming.Or()
	d.Search = s.b.MovieSearch()
	d.Offline = d.Search == app.SearchDiscDB
	l := form
	if l == nil {
		l = d.Settings.Languages
	}
	if l != nil {
		d.Audio, d.Subtitles, d.ForcedOnly, d.Commentary = l.Audio, l.Subtitles, l.ForcedOnly, l.Commentary
		if len(l.Audio) > 0 {
			d.FirstAudio = l.Audio[0]
		}
	}
	s.render(w, status, "settings.html", "layout", d)
}

// inChoiceOrder sorts submitted codes into the page's order. Codes the page
// doesn't offer go last, for Validate to reject.
func inChoiceOrder(codes []string) []string {
	var out []string
	for _, c := range lang.All {
		if slices.Contains(codes, c.Code) {
			out = append(out, c.Code)
		}
	}
	for _, c := range codes {
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}
