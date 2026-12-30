package web

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Signing in (DESIGN section 15, decisions D86-D89). The browser keeps a
// random token in a cookie; the database keeps only the token's SHA-256, so
// signing out ends the session wherever the cookie was copied to.

// Sessions is where sign-in sessions are kept: *store.Store.
type Sessions interface {
	CreateSession(ctx context.Context, tokenHash []byte, expires time.Time) error
	// Session returns when a session expires, if it exists and hasn't.
	Session(ctx context.Context, tokenHash []byte) (time.Time, bool, error)
	ExtendSession(ctx context.Context, tokenHash []byte, expires time.Time) error
	DeleteSession(ctx context.Context, tokenHash []byte) error
	LoginFingerprint(ctx context.Context) (salt, fingerprint []byte, err error)
	// ResetSessions ends every session and saves a new login fingerprint.
	ResetSessions(ctx context.Context, salt, fingerprint []byte) error
}

const (
	sessionCookie = "discern_session"
	sessionLife   = 30 * 24 * time.Hour // D87
	extendEvery   = time.Hour           // the expiry moves at most this often
)

// fingerprintIterations is PBKDF2's work factor, OWASP's figure for
// PBKDF2-HMAC-SHA256: about a quarter of a second, once at start. Tests
// lower it.
var fingerprintIterations = 600_000

// checkLogin ends every session if the username or password changed since
// the sessions were made: what a user expects of a password change. Only a
// slow, salted fingerprint of the two is saved, never the password.
func (s *server) checkLogin(ctx context.Context) error {
	salt, saved, err := s.opt.Sessions.LoginFingerprint(ctx)
	if err != nil {
		return fmt.Errorf("reading the login fingerprint: %w", err)
	}
	if salt != nil {
		fp, err := loginFingerprint(s.opt.Username, s.opt.Password, salt)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(fp, saved) == 1 {
			return nil
		}
	}
	salt = make([]byte, 16)
	rand.Read(salt) // never fails: crypto/rand crashes the program instead
	fp, err := loginFingerprint(s.opt.Username, s.opt.Password, salt)
	if err != nil {
		return err
	}
	if err := s.opt.Sessions.ResetSessions(ctx, salt, fp); err != nil {
		return fmt.Errorf("saving the login fingerprint: %w", err)
	}
	if saved != nil {
		s.log.Info("the username or password changed, so every session was ended")
	}
	return nil
}

func loginFingerprint(user, pass string, salt []byte) ([]byte, error) {
	// A NUL can't be in an environment variable, so "a"+"bc" and "ab"+"c"
	// stay apart.
	return pbkdf2.Key(sha256.New, user+"\x00"+pass, salt, fingerprintIterations, 32)
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// credentialsOK compares the username and password in constant time. Both
// are hashed first, so the time taken doesn't depend on their length either.
func (s *server) credentialsOK(user, pass string) bool {
	wantUser, wantPass := sha256.Sum256([]byte(s.opt.Username)), sha256.Sum256([]byte(s.opt.Password))
	gotUser, gotPass := sha256.Sum256([]byte(user)), sha256.Sum256([]byte(pass))
	userOK := subtle.ConstantTimeCompare(gotUser[:], wantUser[:]) == 1
	passOK := subtle.ConstantTimeCompare(gotPass[:], wantPass[:]) == 1
	return userOK && passOK
}

// auth lets a request through with a session, or, on /api/ and /metrics,
// with the API key (D88). Anything else goes to the login page.
func (s *server) auth(next http.Handler) http.Handler {
	if s.opt.NoAuth {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A signed-in page mustn't come back from the browser's cache after
		// signing out (the Back button). A handler may allow caching again:
		// posters do.
		w.Header().Set("Cache-Control", "no-store")
		ok, err := s.signedIn(w, r)
		if err != nil {
			s.fail(w, err)
			return
		}
		switch {
		case ok:
			next.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/"), r.URL.Path == "/metrics":
			if s.apiKeyOK(w, r) {
				next.ServeHTTP(w, r)
			}
		default:
			s.toLogin(w, r)
		}
	})
}

// signedIn reports whether the request carries a live session, and moves
// the session's expiry forward if an hour has passed since it last moved.
func (s *server) signedIn(w http.ResponseWriter, r *http.Request) (bool, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false, nil
	}
	h := hashToken(c.Value)
	expires, ok, err := s.opt.Sessions.Session(r.Context(), h)
	if err != nil || !ok {
		return false, err
	}
	if now := s.now(); expires.Sub(now) < sessionLife-extendEvery {
		expires = now.Add(sessionLife)
		if err := s.opt.Sessions.ExtendSession(r.Context(), h, expires); err != nil {
			return false, err
		}
		s.setSessionCookie(w, c.Value, expires)
	}
	return true, nil
}

// apiKeyOK checks a script's key. If the request may not go on, it has
// already been answered.
func (s *server) apiKeyOK(w http.ResponseWriter, r *http.Request) bool {
	key, sent := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !sent || s.opt.APIKey == "" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="Discern"`)
		http.Error(w, "sign in, or send an API key", http.StatusUnauthorized)
		return false
	}
	// Keys are counted apart from sign-ins: behind a reverse proxy both come
	// from one address, and a scraper's good key every 30 s would clear the
	// count of someone guessing the password, or its wrong key lock everyone
	// out of signing in.
	ip := clientIP(r)
	guard := "key " + ip
	if wait := s.guards.blocked(guard); wait > 0 {
		tooManyLogins(w, wait)
		return false
	}
	got, want := sha256.Sum256([]byte(key)), sha256.Sum256([]byte(s.opt.APIKey))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		n := s.guards.fail(guard)
		s.log.Warn("wrong API key", "ip", ip, "failures", n)
		w.Header().Set("WWW-Authenticate", `Bearer realm="Discern", error="invalid_token"`)
		http.Error(w, "wrong API key", http.StatusUnauthorized)
		return false
	}
	s.guards.reset(guard)
	return true
}

func tooManyLogins(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	http.Error(w, "too many failed sign-ins; try again later", http.StatusTooManyRequests)
}

// toLogin sends a signed-out browser to the login page, which returns it
// here afterwards. An htmx refresh gets HX-Redirect, which htmx follows
// with the whole page, so a session that ends while the dashboard is open
// doesn't leave it frozen.
func (s *server) toLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") == "true" {
		back := "/"
		if u, err := url.Parse(r.Header.Get("HX-Current-URL")); err == nil {
			back = u.RequestURI()
		}
		w.Header().Set("HX-Redirect", loginURL(back))
		http.Error(w, "signed out", http.StatusUnauthorized)
		return
	}
	back := "/"
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		back = r.URL.RequestURI()
	}
	http.Redirect(w, r, loginURL(back), http.StatusSeeOther)
}

func loginURL(back string) string {
	if back = localPath(back); back == "/" {
		return "/login"
	}
	return "/login?next=" + url.QueryEscape(back)
}

// localPath returns p if it is a path on Discern itself, else "/". After
// signing in the browser goes to it, so it must never lead to another site
// (an open redirect). To a browser "//evil.example", "///evil.example" and
// "/\evil.example" are other sites, and so is "/<tab>/evil.example", as it
// drops tabs and newlines from an address. Go's URL parser sees no host in
// some of these, so the checks are on the text itself.
func localPath(p string) string {
	odd := func(r rune) bool { return r == '\\' || r < 0x20 || r == 0x7f }
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.IndexFunc(p, odd) >= 0 {
		return "/"
	}
	// The login page itself: a signed-in browser sent there would be sent
	// on to it again, forever.
	if i := strings.IndexAny(p, "?#"); p == "/login" || (i >= 0 && p[:i] == "/login") {
		return "/"
	}
	return p
}

func (s *server) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   int(expires.Sub(s.now()).Seconds()),
		HttpOnly: true,                 // page scripts can't read it
		SameSite: http.SameSiteLaxMode, // another site's forms never carry it
		Secure:   s.opt.SecureCookie,   // D89: only when Discern is behind HTTPS
	})
}

// The login page.

// loginData doesn't carry the username typed: after a wrong password the
// page would show it again, and it may be the password, typed into the
// wrong box.
type loginData struct {
	Next, Error string
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := localPath(r.URL.Query().Get("next"))
	if s.opt.NoAuth {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	if ok, err := s.signedIn(w, r); err != nil {
		s.fail(w, err)
		return
	} else if ok {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	d := loginData{Next: next}
	if s.plainHTTPWithSecureCookie(r) {
		d.Error = "This page was opened over plain HTTP, but DISCERN_SECURE_COOKIE is on: the browser won't keep the sign-in. Open Discern over HTTPS, or turn the setting off."
	}
	s.render(w, http.StatusOK, "login.html", "login", d)
}

// plainHTTPWithSecureCookie reports a sign-in that can't work: the cookie is
// Secure (D89), so a browser on plain HTTP drops it, and every sign-in ends
// on the login page again. It logs a warning the first time. Behind an
// HTTPS proxy the request itself is plain HTTP, so the proxy's
// X-Forwarded-Proto is read too: only to decide on this warning, never on
// the cookie.
func (s *server) plainHTTPWithSecureCookie(r *http.Request) bool {
	if !s.opt.SecureCookie || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return false
	}
	if !s.secureWarned.Swap(true) {
		s.log.Warn("DISCERN_SECURE_COOKIE is on, but a sign-in came over plain HTTP: the browser drops a Secure cookie there, so signing in can't work")
	}
	return true
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	next := localPath(r.PostFormValue("next"))
	if s.opt.NoAuth {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	ip := clientIP(r)
	if wait := s.guards.blocked(ip); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.render(w, http.StatusTooManyRequests, "login.html", "login", loginData{Next: next,
			Error: fmt.Sprintf("Too many failed sign-ins from this address. Try again in %d min.", int(wait.Minutes())+1)})
		return
	}
	if !s.credentialsOK(r.PostFormValue("username"), r.PostFormValue("password")) {
		// Not the username typed: a password typed into the wrong box would
		// land in the log.
		n := s.guards.fail(ip)
		s.log.Warn("failed web login", "ip", ip, "failures", n)
		s.render(w, http.StatusUnauthorized, "login.html", "login", loginData{Next: next, Error: "Wrong username or password."})
		return
	}
	s.guards.reset(ip)
	b := make([]byte, 32)
	rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	expires := s.now().Add(sessionLife)
	if err := s.opt.Sessions.CreateSession(r.Context(), hashToken(token), expires); err != nil {
		s.fail(w, err)
		return
	}
	s.plainHTTPWithSecureCookie(r)
	s.setSessionCookie(w, token, expires)
	s.log.Info("signed in", "ip", ip)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// logout ends the session, in the database as well as in this browser.
func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" && !s.opt.NoAuth {
		if err := s.opt.Sessions.DeleteSession(r.Context(), hashToken(c.Value)); err != nil {
			s.fail(w, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.opt.SecureCookie})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}
