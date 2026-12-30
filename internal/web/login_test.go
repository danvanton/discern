package web

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func init() {
	fingerprintIterations = 1 // the real 600,000 would slow every test
}

// testToken is a session every test server starts signed in with.
const testToken = "test-session-token"

// fakeSessions keeps sessions in memory, by token hash, like the store.
type fakeSessions struct {
	mu       sync.Mutex
	expires  map[string]time.Time
	salt, fp []byte
	resets   int
}

func newSessions() *fakeSessions {
	return &fakeSessions{expires: map[string]time.Time{}}
}

func (f *fakeSessions) CreateSession(_ context.Context, h []byte, exp time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expires[string(h)] = exp
	return nil
}

func (f *fakeSessions) Session(_ context.Context, h []byte) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	exp, ok := f.expires[string(h)]
	if !ok || !exp.After(time.Now()) {
		return time.Time{}, false, nil
	}
	return exp, true, nil
}

func (f *fakeSessions) ExtendSession(_ context.Context, h []byte, exp time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.expires[string(h)]; ok {
		f.expires[string(h)] = exp
	}
	return nil
}

func (f *fakeSessions) DeleteSession(_ context.Context, h []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.expires, string(h))
	return nil
}

func (f *fakeSessions) LoginFingerprint(context.Context) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.salt, f.fp, nil
}

func (f *fakeSessions) ResetSessions(_ context.Context, salt, fp []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expires = map[string]time.Time{}
	f.salt, f.fp = salt, fp
	f.resets++
	return nil
}

func (f *fakeSessions) expiry(token string) (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	exp, ok := f.expires[string(hashToken(token))]
	return exp, ok
}

func (f *fakeSessions) set(token string, exp time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expires[string(hashToken(token))] = exp
}

func cookieNamed(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func newTestServer(t *testing.T, h http.Handler) *httptest.Server {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func withCookie(token string) map[string]string {
	return map[string]string{"Cookie": sessionCookie + "=" + token}
}

// Signing in makes a session the browser keeps in an HttpOnly cookie, and
// signing out ends it in the database, so a copy of the cookie stops
// working too (D86).
func TestSignInAndOut(t *testing.T) {
	var logs bytes.Buffer
	srv, ss := newServerWith(t, newBackend(), Options{Log: slog.New(slog.NewTextHandler(&logs, nil))})
	same := map[string]string{"Origin": srv.URL}

	resp, body := do(t, srv, "GET", "/login?next=/jobs/1", nil, false, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `action="/login"`) || !strings.Contains(body, `name="next" value="/jobs/1"`) {
		t.Fatalf("login page: %d\n%s", resp.StatusCode, body)
	}

	resp, body = do(t, srv, "POST", "/login", url.Values{"username": {"typed-in-the-wrong-box"}, "password": {"guess"}, "next": {"/jobs/1"}}, false, same)
	if resp.StatusCode != 401 || !strings.Contains(body, "Wrong username or password.") || strings.Contains(body, "typed-in-the-wrong-box") || cookieNamed(resp, sessionCookie) != nil {
		t.Errorf("wrong password: %d, cookie %v", resp.StatusCode, cookieNamed(resp, sessionCookie))
	}
	if !strings.Contains(logs.String(), "failed web login") || strings.Contains(logs.String(), "typed-in-the-wrong-box") || strings.Contains(logs.String(), user) {
		t.Errorf("the failed login's log line should name neither box's text:\n%s", logs.String())
	}

	resp, _ = do(t, srv, "POST", "/login", url.Values{"username": {user}, "password": {pass}, "next": {"/jobs/1"}}, false, same)
	c := cookieNamed(resp, sessionCookie)
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/jobs/1" || c == nil {
		t.Fatalf("right password: %d to %q, cookie %v", resp.StatusCode, resp.Header.Get("Location"), c)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure || c.Path != "/" {
		t.Errorf("cookie flags: %+v; want HttpOnly, SameSite=Lax, not Secure, path /", c)
	}
	if c.MaxAge < int((sessionLife - time.Minute).Seconds()) {
		t.Errorf("cookie lasts %d s; want 30 days", c.MaxAge)
	}
	if exp, ok := ss.expiry(c.Value); !ok || time.Until(exp) < sessionLife-time.Minute {
		t.Errorf("saved session: %v, %v; want one for 30 days", exp, ok)
	}
	ss.mu.Lock()
	_, raw := ss.expires[c.Value]
	ss.mu.Unlock()
	if raw {
		t.Error("the token itself was saved; only its hash should be")
	}
	if resp, _ := do(t, srv, "GET", "/", nil, false, withCookie(c.Value)); resp.StatusCode != 200 {
		t.Errorf("the new session: %d", resp.StatusCode)
	}

	// Signing out from another site is refused; from Discern it ends the
	// session for every copy of the cookie.
	if resp, _ := do(t, srv, "POST", "/logout", url.Values{}, false, map[string]string{"Cookie": sessionCookie + "=" + c.Value, "Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Errorf("sign-out from another site: %d; want 403", resp.StatusCode)
	}
	resp, _ = do(t, srv, "POST", "/logout", url.Values{}, false, map[string]string{"Cookie": sessionCookie + "=" + c.Value, "Origin": srv.URL})
	if gone := cookieNamed(resp, sessionCookie); resp.StatusCode != 303 || resp.Header.Get("Location") != "/login" || gone == nil || gone.MaxAge >= 0 {
		t.Errorf("sign-out: %d to %q, cookie %v; want the cookie cleared", resp.StatusCode, resp.Header.Get("Location"), gone)
	}
	if resp, _ := do(t, srv, "GET", "/", nil, false, withCookie(c.Value)); resp.StatusCode != 303 {
		t.Errorf("a copy of the signed-out cookie: %d; want 303 to the login page", resp.StatusCode)
	}
}

// Another site's form can't sign a browser in (login CSRF).
func TestSignInFromAnotherSiteIsRefused(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, _ := do(t, srv, "POST", "/login", url.Values{"username": {user}, "password": {pass}}, false,
		map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != 403 || cookieNamed(resp, sessionCookie) != nil {
		t.Errorf("cross-site sign-in: %d; want 403 and no cookie", resp.StatusCode)
	}
}

// After signing in, the browser goes back only to a page on Discern.
func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/jobs/1?q=a":                "/jobs/1?q=a",
		"/settings":                  "/settings",
		"":                           "/",
		"//evil.example":             "/",
		"///evil.example":            "/",
		"/\x00/evil.example":         "/",
		"/\\evil.example":            "/",
		"/\t/evil.example":           "/",
		"/\n/evil.example":           "/",
		"https://evil.example/":      "/",
		"evil.example":               "/",
		"javascript:alert(1)":        "/",
		"/login":                     "/",
		"/login?next=%2Flogin":       "/",
		"/login#top":                 "/",
		"/loginx":                    "/loginx",
		"/%2F%2Fevil.example/a?b=c#": "/%2F%2Fevil.example/a?b=c#",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
	srv := newServer(t, newBackend())
	resp, _ := do(t, srv, "POST", "/login", url.Values{"username": {user}, "password": {pass}, "next": {"//evil.example"}}, false,
		map[string]string{"Origin": srv.URL})
	if resp.Header.Get("Location") != "/" {
		t.Errorf("sign-in with next=//evil.example went to %q; want /", resp.Header.Get("Location"))
	}
	// Signed in, the login page sends the browser on, never to itself.
	if resp, _ := do(t, srv, "GET", "/login?next=%2Flogin", nil, true, nil); resp.Header.Get("Location") != "/" {
		t.Errorf("signed in, /login?next=/login went to %q; want /", resp.Header.Get("Location"))
	}
}

// The Secure flag is set only when asked (D89). Over plain HTTP the
// browser would drop it, so the login page says so and the log warns once.
func TestSecureCookieWhenAsked(t *testing.T) {
	var logs bytes.Buffer
	srv, _ := newServerWith(t, newBackend(), Options{SecureCookie: true, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	resp, _ := do(t, srv, "POST", "/login", url.Values{"username": {user}, "password": {pass}}, false,
		map[string]string{"Origin": srv.URL})
	if c := cookieNamed(resp, sessionCookie); c == nil || !c.Secure {
		t.Errorf("cookie %+v; want Secure", c)
	}
	if _, body := do(t, srv, "GET", "/login", nil, false, nil); !strings.Contains(body, "DISCERN_SECURE_COOKIE is on") {
		t.Error("the login page over plain HTTP doesn't say the Secure cookie can't work")
	}
	if _, body := do(t, srv, "GET", "/login", nil, false, map[string]string{"X-Forwarded-Proto": "https"}); strings.Contains(body, "DISCERN_SECURE_COOKIE") {
		t.Error("behind an HTTPS proxy the login page warns anyway")
	}
	if n := strings.Count(logs.String(), "DISCERN_SECURE_COOKIE is on"); n != 1 {
		t.Errorf("%d warnings logged; want one", n)
	}

	srv = newServer(t, newBackend())
	if _, body := do(t, srv, "GET", "/login", nil, false, nil); strings.Contains(body, "DISCERN_SECURE_COOKIE") {
		t.Error("warned without the Secure cookie")
	}
}

// Signed-in pages aren't kept in the browser's cache, so Back after signing
// out doesn't show them; posters still are.
func TestSignedInPagesAreNotCached(t *testing.T) {
	srv := newServer(t, newBackend())
	for _, path := range []string{"/", "/jobs/1", "/settings", "/fragments/jobs"} {
		if resp, _ := get(t, srv, path); resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control %q; want no-store", path, resp.Header.Get("Cache-Control"))
		}
	}
}

// A session moves forward with use, at most once an hour (D87), and an
// expired one signs the browser out.
func TestSessionIsExtendedWithUse(t *testing.T) {
	srv, ss := newServerWith(t, newBackend(), Options{})

	resp, _ := get(t, srv, "/")
	if cookieNamed(resp, sessionCookie) != nil {
		t.Error("a session just made was extended: it should wait an hour")
	}

	ss.set(testToken, time.Now().Add(sessionLife-2*time.Hour))
	resp, _ = get(t, srv, "/")
	c := cookieNamed(resp, sessionCookie)
	if exp, _ := ss.expiry(testToken); time.Until(exp) < sessionLife-time.Minute || c == nil || c.Value != testToken {
		t.Errorf("after use: expires in %v, cookie %+v; want 30 days again, the same token", time.Until(exp), c)
	}

	ss.set(testToken, time.Now().Add(-time.Second))
	if resp, _ := get(t, srv, "/"); resp.StatusCode != 303 {
		t.Errorf("an expired session: %d; want 303 to the login page", resp.StatusCode)
	}
}

// A signed-out htmx refresh sends the whole page to the login page, and
// back to where it was afterwards.
func TestHTMXRefreshSignedOut(t *testing.T) {
	srv := newServer(t, newBackend())
	resp, _ := do(t, srv, "GET", "/fragments/jobs", nil, false, map[string]string{
		"HX-Request": "true", "HX-Current-URL": srv.URL + "/jobs/2",
	})
	if resp.StatusCode != 401 || resp.Header.Get("HX-Redirect") != "/login?next=%2Fjobs%2F2" {
		t.Errorf("htmx signed out: %d, HX-Redirect %q", resp.StatusCode, resp.Header.Get("HX-Redirect"))
	}
}

// Scripts read /api/ with the API key; it opens nothing else (D88).
func TestAPIKey(t *testing.T) {
	const key = "0123456789abcdef01234567"
	srv, _ := newServerWith(t, newBackend(), Options{APIKey: key})
	bearer := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

	resp, _ := do(t, srv, "GET", "/api/v1/jobs", nil, false, nil)
	if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
		t.Errorf("no key: %d %q; want 401 asking for a Bearer key", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if resp, _ := do(t, srv, "GET", "/api/v1/jobs", nil, false, bearer("wrong-key-wrong-key-wrong")); resp.StatusCode != 401 {
		t.Errorf("wrong key: %d", resp.StatusCode)
	}
	if resp, _ := do(t, srv, "GET", "/api/v1/jobs", nil, false, bearer(key)); resp.StatusCode != 200 {
		t.Errorf("right key: %d", resp.StatusCode)
	}
	if resp, _ := do(t, srv, "GET", "/api/v1/jobs", nil, true, nil); resp.StatusCode != 200 {
		t.Errorf("signed-in browser: %d", resp.StatusCode)
	}
	if resp, _ := do(t, srv, "GET", "/", nil, false, bearer(key)); resp.StatusCode != 303 {
		t.Errorf("the key on a page: %d; want 303 to the login page", resp.StatusCode)
	}

	// Without a key set, no key opens the API, an empty one included. An
	// HTTP client trims "Bearer " to "Bearer", so the request is made here.
	ss := newSessions()
	h, err := New(newBackend(), Options{Username: user, Password: pass, Sessions: ss})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/jobs", nil)
	req.Header["Authorization"] = []string{"Bearer "}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("no key set, empty Bearer: %d; want 401", rec.Code)
	}
}

// Wrong API keys are limited like failed logins.
func TestWrongAPIKeysAreLockedOut(t *testing.T) {
	const key = "0123456789abcdef01234567"
	srv, _ := newServerWith(t, newBackend(), Options{APIKey: key})
	for range maxFailures {
		do(t, srv, "GET", "/api/v1/jobs", nil, false, map[string]string{"Authorization": "Bearer guess"})
	}
	if resp, _ := do(t, srv, "GET", "/api/v1/jobs", nil, false, map[string]string{"Authorization": "Bearer " + key}); resp.StatusCode != 429 {
		t.Errorf("right key during lockout: %d; want 429", resp.StatusCode)
	}
}

// Behind a reverse proxy a scraper and the browsers share an address. Its
// good key doesn't clear the count of failed sign-ins, and its wrong key
// doesn't lock anyone out of signing in.
func TestKeysAndSignInsAreCountedApart(t *testing.T) {
	const key = "0123456789abcdef01234567"
	scrape := func(srv *httptest.Server, k string) {
		do(t, srv, "GET", "/api/v1/jobs", nil, false, map[string]string{"Authorization": "Bearer " + k})
	}
	signIn := func(srv *httptest.Server, p string) int {
		resp, _ := do(t, srv, "POST", "/login", url.Values{"username": {user}, "password": {p}}, false, nil)
		return resp.StatusCode
	}
	srv, _ := newServerWith(t, newBackend(), Options{APIKey: key})
	for range maxFailures {
		signIn(srv, "guess")
		scrape(srv, key)
	}
	if got := signIn(srv, pass); got != 429 {
		t.Errorf("sign-in after %d guesses with scrapes between: %d; want 429", maxFailures, got)
	}

	srv, _ = newServerWith(t, newBackend(), Options{APIKey: key})
	for range maxFailures {
		scrape(srv, "guess")
	}
	if got := signIn(srv, pass); got != 303 {
		t.Errorf("sign-in while a scraper is locked out: %d; want 303", got)
	}
}

// A changed username or password ends every session; the same one doesn't.
func TestChangedLoginEndsSessions(t *testing.T) {
	ss := newSessions()
	ss.set(testToken, time.Now().Add(time.Hour)) // from before fingerprints were saved
	newServerWith(t, newBackend(), Options{Sessions: ss})
	if ss.resets != 1 || len(ss.expires) != 0 || ss.fp == nil {
		t.Fatalf("first start: %d resets, %d sessions; want the fingerprint saved", ss.resets, len(ss.expires))
	}
	ss.set(testToken, time.Now().Add(time.Hour))
	newServerWith(t, newBackend(), Options{Sessions: ss})
	if _, ok := ss.expiry(testToken); ss.resets != 1 || !ok {
		t.Errorf("same login: %d resets, session kept %v; want no reset", ss.resets, ok)
	}

	h, err := New(newBackend(), Options{Username: user, Password: "a different password", Sessions: ss})
	if err != nil || h == nil {
		t.Fatal(err)
	}
	if _, ok := ss.expiry(testToken); ss.resets != 2 || ok {
		t.Errorf("new password: %d resets, session kept %v; want every session ended", ss.resets, ok)
	}
}

// The header has a Sign out button only when there is a login.
func TestSignOutButton(t *testing.T) {
	if _, body := get(t, newServer(t, newBackend()), "/"); !strings.Contains(body, `action="/logout"`) {
		t.Error("no Sign out button")
	}
	h, err := New(newBackend(), Options{NoAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t, h)
	if _, body := do(t, srv, "GET", "/", nil, false, nil); strings.Contains(body, `action="/logout"`) {
		t.Error("a Sign out button with no login")
	}
}

// /metrics opens with the API key or a signed-in browser, like the API; a
// scraper without either gets a 401, not the login page.
func TestMetricsNeedTheKey(t *testing.T) {
	const key = "0123456789abcdef01234567"
	m := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("discern_up 1")) })
	srv, _ := newServerWith(t, newBackend(), Options{APIKey: key, Metrics: m})
	for _, c := range []struct {
		signedIn bool
		header   map[string]string
		want     int
	}{
		{false, nil, 401},
		{false, map[string]string{"Authorization": "Bearer wrong-key-wrong-key-wrong"}, 401},
		{false, map[string]string{"Authorization": "Bearer " + key}, 200},
		{true, nil, 200},
	} {
		resp, body := do(t, srv, "GET", "/metrics", nil, c.signedIn, c.header)
		if resp.StatusCode != c.want || (c.want == 200) != strings.Contains(body, "discern_up") {
			t.Errorf("signed in %v, %v: %d %q; want %d", c.signedIn, c.header, resp.StatusCode, body, c.want)
		}
	}
	if resp, _ := do(t, srv, "GET", "/metrics/x", nil, false, map[string]string{"Authorization": "Bearer " + key}); resp.StatusCode != 303 {
		t.Errorf("the key on another page: %d; want 303", resp.StatusCode)
	}
}
