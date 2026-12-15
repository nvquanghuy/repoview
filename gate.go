package main

// Imperative shell for access control: assembles the HTTP routes, checks
// sessions, serves the login and share-password pages and the shares API.
// Decisions are delegated to the pure functions in auth.go and scope.go.

import (
	"crypto/hmac"
	cryptoRand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	maxShareExpiry   = 10 * 365 * 24 * time.Hour
	maxPasswordBytes = 72 // bcrypt's limit
	// shareCheckTTL: how long a share's validity is cached for websockets,
	// which otherwise re-read the store on every filesystem event.
	shareCheckTTL = 2 * time.Second
	sweepInterval = 30 * time.Second
)

type serverConfig struct {
	root   string
	owner  *ownerCredential // nil: no password configured (local mode, as before)
	secret []byte
	shares shareStore
	now    func() time.Time
	rand   io.Reader
	// hosts: extra names this server may be reached by without a password
	// (--allowed-hosts); see allowedHost.
	hosts []string
}

type server struct {
	serverConfig
	inst    string
	limMu   sync.Mutex
	clients map[string]*limiter // per login target: attempts per client
	targets *limiter            // per login target, all clients together
	checks  chan struct{}       // semaphore for concurrent bcrypt checks

	bearerMu sync.Mutex
	bearers  map[string]bearerEntry // share id|client -> last accepted Bearer password

	validMu sync.Mutex
	valid   map[string]validity // share id -> cached shareStillValid result
	index   []byte              // raw embedded index.html
	hub     *hub
	api     *http.ServeMux // read-only API, shared by owner and share visitors
	watcher *fsnotify.Watcher
}

// serverConfigFromEnv turns on password login when REPOVIEW_PASSWORD or
// REPOVIEW_PASSWORD_HASH is set. The variables are removed from the
// environment afterwards so editors launched by /api/open don't inherit them.
func serverConfigFromEnv(root string) (serverConfig, error) {
	cfg := serverConfig{root: root}
	plain, hash := os.Getenv("REPOVIEW_PASSWORD"), os.Getenv("REPOVIEW_PASSWORD_HASH")
	os.Unsetenv("REPOVIEW_PASSWORD")
	os.Unsetenv("REPOVIEW_PASSWORD_HASH")
	if plain == "" && hash == "" {
		return cfg, nil
	}
	dir, err := configDir()
	if err != nil {
		return cfg, err
	}
	if err := checkConfigOutsideRoot(dir, root); err != nil {
		return cfg, err
	}
	secret, err := loadOrCreateSecret(dir)
	if err != nil {
		return cfg, err
	}
	cred, err := newOwnerCredential(secret, plain, hash)
	if err != nil {
		return cfg, err
	}
	cfg.owner, cfg.secret = &cred, secret
	cfg.shares = newFileShareStore(dir, root)
	return cfg, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func newServer(cfg serverConfig) *server {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.rand == nil {
		cfg.rand = cryptoRand.Reader
	}
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err)
	}
	index, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic(err)
	}
	return &server{
		serverConfig: cfg,
		inst:         instanceID(cfg.root),
		clients:      map[string]*limiter{},
		targets:      newLimiter(loginTargetMax, loginLockout),
		checks:       make(chan struct{}, maxConcurrentChecks),
		valid:        map[string]validity{},
		bearers:      map[string]bearerEntry{},
		index:        index,
		hub:          newHub(),
		api:          apiHandler(),
	}
}

func (s *server) authEnabled() bool { return s.owner != nil }

func (s *server) serveWS(w http.ResponseWriter, r *http.Request, alive func() bool) {
	handleWSScoped(w, r, s.hub, s.watcher, alive)
}

// watch starts delivering filesystem change events to websocket clients and
// periodically disconnects clients whose share was revoked or expired.
func (s *server) watch(w *fsnotify.Watcher) {
	s.watcher = w
	go watchLoop(w, s.hub)
	go func() {
		for range time.Tick(sweepInterval) {
			s.hub.sweep()
		}
	}()
}

// ── Routing ─────────────────────────────────────────────────

func (s *server) handler() http.Handler {
	rootName := filepath.Base(s.root)

	mode := "local"
	if s.authEnabled() {
		mode = "owner"
	}
	index := s.serveIndex(rootName, pageConfig{Mode: mode})

	app := http.NewServeMux() // what the owner (or anyone, in local mode) sees
	app.Handle("/api/", s.apiOr(index))
	app.Handle(rawPrefix, s.api)
	app.HandleFunc("/api/editors", handleEditors)
	app.Handle("/api/open", requireSameOrigin(http.HandlerFunc(handleOpen)))
	app.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) { s.serveWS(w, r, nil) })
	registerPWARoutes(app, rootName)
	app.HandleFunc("/", index)
	if !s.authEnabled() {
		// No login form to fake, so HTML may run full-tab ("Open original").
		return localHeaders(requireKnownHost(s.hosts, s.withRootScope(allowTopLevelScripts(app))))
	}
	app.Handle("/api/shares", requireSameOrigin(http.HandlerFunc(s.handleShares)))

	public := http.NewServeMux()
	public.HandleFunc("/login", s.handleLogin)
	public.HandleFunc("/logout", s.handleLogout)
	public.HandleFunc("/s/", s.handleShareArea)
	public.HandleFunc("/robots.txt", handleRobots)
	public.HandleFunc(previewPrefix, s.handleOwnerPreview)
	public.Handle(pwaIconPrefix, app) // icons are harmless and fetched without cookies
	public.Handle("/", s.requireOwner(s.withRootScope(s.withOwnerPreview(app))))
	return securityHeaders(public)
}

// withOwnerPreview lets owner requests mint HTML preview URLs.
func (s *server) withOwnerPreview(next http.Handler) http.Handler {
	mint := s.previewMinter("", "", s.owner.fp)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(withPreview(r.Context(), mint)))
	})
}

// withRootScope gives owner requests the whole served root as their scope.
func (s *server) withRootScope(next http.Handler) http.Handler {
	sc := scope{root: s.root}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(withScope(r.Context(), sc)))
	})
}

// securityHeaders applies to every response once the server is exposed.
// no-store keeps Cloudflare (and browsers) from caching private pages;
// handlers that serve public assets override it.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin (not no-referrer): share URLs never leak to other sites,
		// while our own form POSTs keep a real Origin header (no-referrer makes
		// browsers send "Origin: null", which sameOrigin rightly refuses).
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		next.ServeHTTP(w, r)
	})
}

// localHeaders: the minimum that still matters without a password, e.g. on
// a LAN (--host 0.0.0.0): no framing by other sites, no MIME sniffing.
func allowTopLevelScripts(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, withTopLevelScripts(r))
	})
}

// requireKnownHost guards local mode (no password) against DNS rebinding: a
// web page whose own domain is re-pointed at this machine reaches us with
// that domain in Host, and its requests count as same-origin. Without a
// password nothing else stands in its way, so only names that can't be such
// a domain are accepted (see allowedHost). Password mode doesn't need this:
// a rebound page gets no cookies, so it sees only the login page and links.
func requireKnownHost(extra []string, next http.Handler) http.Handler {
	self, _ := os.Hostname()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowedHost(r.Host, self, extra) {
			host := hostOnly(r.Host)
			http.Error(w, fmt.Sprintf("RepoView doesn't answer to the name %q. If you meant to reach it by that name, start it with --allowed-hosts %s", host, host), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func hostOnly(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = strings.Trim(hostport, "[]")
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// allowedHost accepts IP addresses, localhost and *.localhost, single-label
// names (a LAN or tailnet short name such as "fedora"; no one can register
// one in public DNS), this machine's hostname and the extra names given (a
// leading dot allows a domain's subdomains: ".ts.net").
func allowedHost(hostport, self string, extra []string) bool {
	host := hostOnly(hostport)
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		!strings.Contains(host, ".") || strings.EqualFold(host, strings.TrimSuffix(self, ".")) {
		return true
	}
	for _, e := range extra {
		e = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(e)), ".")
		if e == "" {
			continue
		}
		if host == e || strings.HasPrefix(e, ".") && strings.HasSuffix(host, e) {
			return true
		}
	}
	return false
}

func localHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		next.ServeHTTP(w, r)
	})
}

func requireSameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// apiOr serves the read-only API. Unknown /api/... paths get the SPA when
// they name a real file or folder in the scope (a repo folder called "api",
// whose clean URLs start with /api/), else 404 so broken URLs fail visibly.
func (s *server) apiOr(index http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := s.api.Handler(r); pattern != "" {
			s.api.ServeHTTP(w, r)
			return
		}
		if p, err := scopeOf(r).resolve(strings.TrimPrefix(r.URL.Path, "/")); err == nil {
			if _, err := os.Stat(p); err == nil {
				index(w, r)
				return
			}
		}
		http.NotFound(w, r)
	})
}

// isAPIPath: requests that get 401 rather than a login redirect.
func isAPIPath(p string) bool {
	return strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, rawPrefix) || p == "/ws"
}

func (s *server) requireOwner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.ownerSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		if isAPIPath(r.URL.Path) {
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
	})
}

// ── Sessions ────────────────────────────────────────────────

func (s *server) sessionClaims(r *http.Request, cookie string) (claims, bool) {
	ck, err := r.Cookie(cookie)
	if err != nil {
		return claims{}, false
	}
	c, err := verifyToken(s.secret, ck.Value, s.now())
	if err != nil || c.Inst != s.inst {
		return claims{}, false
	}
	return c, true
}

func (s *server) ownerSession(r *http.Request) bool {
	if !s.authEnabled() {
		return false
	}
	c, ok := s.sessionClaims(r, ownerCookieName(s.inst))
	return ok && c.Kind == kindOwner && constantTimeEqual(c.FP, s.owner.fp)
}

func (s *server) shareSession(r *http.Request, sh Share) bool {
	c, ok := s.sessionClaims(r, shareCookieName(sh.ID))
	return ok && c.Kind == kindShare && constantTimeEqual(c.Share, sh.ID) && constantTimeEqual(c.FP, sh.fingerprint())
}

func (s *server) setSession(w http.ResponseWriter, r *http.Request, name, cookiePath string, c claims) {
	maxAge := int(c.Exp - s.now().Unix())
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    signToken(s.secret, c),
		Path:     cookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func clearCookie(w http.ResponseWriter, r *http.Request, name, cookiePath string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: cookiePath, MaxAge: -1,
		HttpOnly: true, Secure: isHTTPS(r), SameSite: http.SameSiteLaxMode})
}

// clientLimiter returns the per-client limiter of one login target. Each
// target has its own, so flooding one login (filling its table) can't
// affect another. Targets are the owner login and existing shares only.
func (s *server) clientLimiter(target string) *limiter {
	s.limMu.Lock()
	defer s.limMu.Unlock()
	l, ok := s.clients[target]
	if !ok {
		l = newLimiter(loginMaxFailures, loginLockout)
		s.clients[target] = l
	}
	return l
}

// parseSmallForm reads a login form of at most 4 KB.
func parseSmallForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
		return false
	}
	return true
}

// checkPassword runs a rate-limited check of the form's password for one
// login target and renders the failure page itself; it returns true only on
// success. The form must already be parsed.
func (s *server) checkPassword(w http.ResponseWriter, r *http.Request, target string, knownDevice bool, check func(string) bool, page pageData) bool {
	f := s.passwordAttempt(r, target, knownDevice, check, r.PostFormValue("password"))
	if f == nil {
		return true
	}
	if f.code != 0 {
		if f.code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(f.wait.Seconds()))))
		}
		page.Error = f.msg
		renderPage(w, f.code, page)
	}
	return false
}

// passwordFailure describes a refused password attempt; code 0 means the
// client went away and nothing should be written.
type passwordFailure struct {
	code int
	msg  string
	wait time.Duration
}

// passwordAttempt runs a rate-limited password check for one login target
// ("owner" or "share|<id>"); nil means success. knownDevice skips the
// per-target ceiling (but not the per-client limit), so an attack on the
// login can't lock the owner out of browsers they've used before.
func (s *server) passwordAttempt(r *http.Request, target string, knownDevice bool, check func(string) bool, pw string) *passwordFailure {
	now := s.now()
	// The client's own limit first: a client already refused must not use
	// up the target's shared budget, or one address could lock everyone out.
	wait, ok := s.clientLimiter(target).attempt(rateKey(clientIP(r)), now)
	if ok && !knownDevice {
		wait, ok = s.targets.attempt(target, now)
	}
	if !ok {
		return &passwordFailure{
			code: http.StatusTooManyRequests,
			msg:  fmt.Sprintf("Too many attempts. Try again in %d minutes.", int(math.Ceil(wait.Minutes()))),
			wait: wait,
		}
	}
	select {
	case s.checks <- struct{}{}:
	case <-r.Context().Done():
		return &passwordFailure{}
	}
	good := check(pw)
	<-s.checks
	if !good {
		return &passwordFailure{code: http.StatusUnauthorized, msg: "Incorrect password."}
	}
	s.clientLimiter(target).succeed(rateKey(clientIP(r)))
	if !knownDevice {
		s.targets.succeed(target)
	}
	return nil
}

// knownDevice: this browser has signed in as owner before. A share's
// device token (Share set) doesn't count, even renamed to the owner's cookie.
func (s *server) knownDevice(r *http.Request) bool {
	c, ok := s.sessionClaims(r, deviceCookieName(s.inst))
	return ok && c.Kind == kindDevice && c.Share == ""
}

// knownShareDevice: this browser has unlocked this share before, so a flood
// of wrong guesses at the share (its per-share ceiling) doesn't lock it out.
func (s *server) knownShareDevice(r *http.Request, sh Share) bool {
	c, ok := s.sessionClaims(r, shareDeviceCookieName(sh.ID))
	return ok && c.Kind == kindDevice && constantTimeEqual(c.Share, sh.ID)
}

// bearerCacheTTL: how long a correct Bearer password is remembered, so an
// agent fetching many files costs one bcrypt check, not one per request
// (which could keep the shared bcrypt slots busy and delay owner logins).
const bearerCacheTTL = 10 * time.Minute

type bearerEntry struct {
	sum []byte
	exp time.Time
}

// The cache is per share AND per client address: checked before the rate
// limiter, a cache shared by all clients would answer every guess at no
// cost, so anyone could test passwords freely once a real agent had used
// the right one. Per client, it only spares bcrypt to an address that
// already passed it.
func bearerKey(sh Share, r *http.Request) string {
	return sh.ID + "|" + rateKey(clientIP(r))
}

func (s *server) bearerSum(key string, sh Share, pw string) []byte {
	return mac(s.secret, "bearer\x00"+key+"\x00"+sh.fingerprint()+"\x00"+pw)
}

// bearerCached reports whether pw was recently accepted for this share from
// this client (with its current password: the fingerprint is in the sum).
func (s *server) bearerCached(r *http.Request, sh Share, pw string) bool {
	key := bearerKey(sh, r)
	s.bearerMu.Lock()
	e, ok := s.bearers[key]
	s.bearerMu.Unlock()
	return ok && s.now().Before(e.exp) && hmac.Equal(e.sum, s.bearerSum(key, sh, pw))
}

// cacheBearer remembers a correct password for this client. Only successes
// add entries; expired ones are dropped as new ones arrive.
func (s *server) cacheBearer(r *http.Request, sh Share, pw string) {
	key := bearerKey(sh, r)
	now := s.now()
	e := bearerEntry{sum: s.bearerSum(key, sh, pw), exp: now.Add(bearerCacheTTL)}
	s.bearerMu.Lock()
	for k, old := range s.bearers {
		if !now.Before(old.exp) {
			delete(s.bearers, k)
		}
	}
	s.bearers[key] = e
	s.bearerMu.Unlock()
}

// ── Owner login ─────────────────────────────────────────────

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	page := pageData{Title: "Sign in", Heading: "Sign in to RepoView", Action: "/login", Button: "Sign in"}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		next := safeNext(r.URL.Query().Get("next"))
		page.Next = next
		if s.ownerSession(r) {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		renderPage(w, http.StatusOK, page)
	case http.MethodPost:
		// Origin first, then a bounded body: nothing is read for refused requests.
		if !sameOrigin(r) {
			http.Error(w, "cross-site request refused", http.StatusForbidden)
			return
		}
		if !parseSmallForm(w, r) {
			return
		}
		next := safeNext(r.PostFormValue("next"))
		page.Next = next
		if !s.checkPassword(w, r, "owner", s.knownDevice(r), s.owner.check, page) {
			return
		}
		s.setSession(w, r, ownerCookieName(s.inst), "/", claims{
			Kind: kindOwner, Inst: s.inst, FP: s.owner.fp, Exp: s.now().Add(sessionMaxAge).Unix(),
		})
		s.setSession(w, r, deviceCookieName(s.inst), "/login", claims{
			Kind: kindDevice, Inst: s.inst, Exp: s.now().Add(deviceMaxAge).Unix(),
		})
		http.Redirect(w, r, next, http.StatusSeeOther)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	clearCookie(w, r, ownerCookieName(s.inst), "/")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ── Share area: /s/<slug>-<id>/... ──────────────────────────

func (s *server) handleShareArea(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/s/")
	ref, sub, hasSlash := strings.Cut(rest, "/")
	sh, ok := s.lookupShare(w, ref)
	if !ok {
		return
	}
	// Everything below builds URLs from base (the SPA's RV.base, the
	// password form's action), so it must be the canonical ref, never the
	// slug as typed: "/s/%5C..%5Capi%5Cfile%3Fpath=x&-<id>/" would otherwise
	// point the page's requests at other endpoints.
	base := sh.URL()
	if hasSlash && sub != "" && path.Clean("/"+sub) != "/"+strings.TrimSuffix(sub, "/") {
		// "..%2F.." would otherwise redirect out of the share area.
		http.NotFound(w, r)
		return
	}
	if ref != sh.Ref() || !hasSlash {
		target := base + "/" + escapePath(sub)
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		code := http.StatusMovedPermanently
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			code = http.StatusPermanentRedirect // keeps the method and body
		}
		http.Redirect(w, r, target, code)
		return
	}

	name := filepath.Base(filepath.FromSlash(sh.Path))
	if sh.Path == "." {
		name = filepath.Base(s.root)
	}
	if sub == "login" && r.Method == http.MethodPost {
		s.shareLogin(w, r, sh, base)
		return
	}
	// Preview capability URLs authenticate by their token, not cookies
	// (sandboxed previews can't send cookies); see preview.go.
	if rest, ok := strings.CutPrefix(sub, strings.TrimPrefix(previewPrefix, "/")); ok {
		tok, rel, ok := splitPreview(rest)
		dir, valid := s.checkPreviewToken(tok, sh.ID, sh.fingerprint())
		if !ok || !valid {
			http.Error(w, "preview link expired; reload the page", http.StatusUnauthorized)
			return
		}
		if sc, ok := s.sharedScope(w, sh); ok {
			servePreview(w, r, sc, dir, rel)
		}
		return
	}
	agent := agentRequest(r) && sub != "ws" && !isAPIPath("/"+sub)
	unlocked := sh.PasswordHash == "" || s.ownerSession(r) || s.shareSession(r, sh)
	// Agents and scripts send the password with every request (agent.go).
	pw, bearer := bearerPassword(r)
	if !unlocked && bearer && s.bearerCached(r, sh, pw) {
		unlocked = true
	}
	if !unlocked && bearer {
		if f := s.passwordAttempt(r, "share|"+sh.ID, false, sh.checkPassword, pw); f != nil {
			if f.code == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(f.wait.Seconds()))))
			}
			if f.code != 0 {
				writeText(w, f.code, f.msg+"\n")
			}
			return
		}
		s.cacheBearer(r, sh, pw)
		unlocked = true
	}
	if !unlocked {
		if agent || isAPIPath("/"+sub) {
			writeLocked(w, r, base)
			return
		}
		renderPage(w, http.StatusOK, sharePromptPage(base))
		return
	}

	sc, ok := s.sharedScope(w, sh)
	if !ok {
		return
	}

	cfg := pageConfig{Base: base, Mode: "share"}
	if sc.only != "" {
		cfg.File = sc.only
	}
	index := s.serveIndex(name, cfg)
	r2 := r.Clone(withPreview(withScope(r.Context(), sc), s.previewMinter(base, sh.ID, sh.fingerprint())))
	switch {
	case agent:
		serveAgentView(w, r2, sc, base, name, sub, bearer)
	case sub == "ws":
		s.serveWS(w, r2, func() bool { return s.shareStillValid(sh.ID) })
	case isAPIPath("/" + sub):
		// Unclean paths would make the inner mux redirect to a URL without
		// the share prefix; refuse them instead.
		if path.Clean("/"+sub) != "/"+sub {
			http.NotFound(w, r)
			return
		}
		r2.URL.Path = "/" + sub
		r2.URL.RawPath = ""
		s.apiOr(index).ServeHTTP(w, r2)
	default:
		index(w, r2)
	}
}

// sharedScope is what a share's visitors may see. The shared item must still
// exist and, after following symlinks, lie inside the served root: a shared
// folder later replaced by a symlink (a pull, a sync) must not expose what
// it points to. Writes a 404 otherwise.
func (s *server) sharedScope(w http.ResponseWriter, sh Share) (scope, bool) {
	sc := sh.scopeIn(s.root)
	target := sc.root
	if sc.only != "" {
		target = filepath.Join(sc.root, sc.only)
	}
	if _, err := realPathInRoot(s.root, target); err != nil {
		renderPage(w, http.StatusNotFound, messagePage("Not found", "The shared item no longer exists."))
		return scope{}, false
	}
	return sc, true
}

// lookupShare resolves a ref to an active share, writing a 404 otherwise.
func (s *server) lookupShare(w http.ResponseWriter, ref string) (Share, bool) {
	notFound := func() {
		renderPage(w, http.StatusNotFound, messagePage("Link not available", "This link is invalid, has expired or was revoked."))
	}
	id, ok := parseShareRef(ref)
	if !ok {
		notFound()
		return Share{}, false
	}
	sh, found, err := s.shares.get(id)
	if err != nil {
		log.Printf("shares: %v", err)
		http.Error(w, "share store unavailable", http.StatusInternalServerError)
		return Share{}, false
	}
	if !found || !sh.active(s.now()) {
		notFound()
		return Share{}, false
	}
	return sh, true
}

type validity struct {
	ok bool
	at time.Time
}

// shareStillValid reports whether a share exists and is active, caching the
// answer briefly (revocation takes effect within shareCheckTTL).
func (s *server) shareStillValid(id string) bool {
	now := s.now()
	s.validMu.Lock()
	if v, ok := s.valid[id]; ok && now.Sub(v.at) < shareCheckTTL {
		s.validMu.Unlock()
		return v.ok
	}
	s.validMu.Unlock()
	sh, found, err := s.shares.get(id)
	ok := err == nil && found && sh.active(now)
	s.validMu.Lock()
	s.valid[id] = validity{ok: ok, at: now}
	s.validMu.Unlock()
	return ok
}

func (s *server) shareLogin(w http.ResponseWriter, r *http.Request, sh Share, base string) {
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	if !parseSmallForm(w, r) {
		return
	}
	if !s.checkPassword(w, r, "share|"+sh.ID, s.knownShareDevice(r, sh), sh.checkPassword, sharePromptPage(base)) {
		return
	}
	s.setSession(w, r, shareCookieName(sh.ID), "/s/", claims{
		Kind: kindShare, Inst: s.inst, Share: sh.ID, FP: sh.fingerprint(), Exp: sh.sessionExpiry(s.now()).Unix(),
	})
	devExp := s.now().Add(deviceMaxAge)
	if sh.ExpiresAt != nil && sh.ExpiresAt.Before(devExp) {
		devExp = *sh.ExpiresAt
	}
	s.setSession(w, r, shareDeviceCookieName(sh.ID), "/s/", claims{
		Kind: kindDevice, Inst: s.inst, Share: sh.ID, Exp: devExp.Unix(),
	})
	http.Redirect(w, r, base+"/", http.StatusSeeOther)
}

// ── Shares API (owner only) ─────────────────────────────────

type shareView struct {
	ID          string     `json:"id"`
	Slug        string     `json:"slug"`
	URL         string     `json:"url"`
	Path        string     `json:"path"`
	IsDir       bool       `json:"isDir"`
	HasPassword bool       `json:"hasPassword"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   *time.Time `json:"expiresAt"`
	Expired     bool       `json:"expired"`
}

func viewOf(sh Share, now time.Time) shareView {
	return shareView{
		ID: sh.ID, Slug: sh.Slug, URL: sh.URL(), Path: sh.Path, IsDir: sh.IsDir,
		HasPassword: sh.PasswordHash != "", CreatedAt: sh.CreatedAt, ExpiresAt: sh.ExpiresAt,
		Expired: !sh.active(now),
	}
}

type createShareRequest struct {
	Path      string `json:"path"`
	Password  string `json:"password"`
	ExpiresIn int64  `json:"expiresIn"` // seconds; 0 = never
}

// validateShareRequest checks a create request against the owner's scope and
// returns the normalised path and whether it is a directory.
func validateShareRequest(req createShareRequest, root string) (string, bool, time.Duration, error) {
	rel, ok := checkRel(req.Path, "", false)
	if !ok {
		return "", false, 0, errors.New("invalid path")
	}
	if req.ExpiresIn < 0 || req.ExpiresIn > int64(maxShareExpiry/time.Second) {
		return "", false, 0, errors.New("expiresIn must be between 0 (never) and 10 years")
	}
	if len(req.Password) > maxPasswordBytes {
		return "", false, 0, fmt.Errorf("password must be at most %d bytes", maxPasswordBytes)
	}
	abs, err := scope{root: root}.resolve(rel)
	if err != nil {
		return "", false, 0, errors.New("invalid path")
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", false, 0, errors.New("no such file or folder")
	}
	if _, err := realPathInRoot(root, abs); err != nil {
		return "", false, 0, errors.New("can't share a link that points outside the served folder")
	}
	return rel, info.IsDir(), time.Duration(req.ExpiresIn) * time.Second, nil
}

func (s *server) handleShares(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	switch r.Method {
	case http.MethodGet:
		list, err := s.shares.list()
		if err != nil {
			log.Printf("shares: %v", err)
			http.Error(w, "share store unavailable", http.StatusInternalServerError)
			return
		}
		views := make([]shareView, 0, len(list))
		for _, sh := range list {
			views = append(views, viewOf(sh, now))
		}
		writeJSON(w, http.StatusOK, map[string]any{"shares": views})

	case http.MethodPost:
		var req createShareRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		rel, isDir, expiresIn, err := validateShareRequest(req, s.root)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sh, err := newShare(s.rand, now, rel, isDir, req.Password, expiresIn)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if rel == "." {
			sh.Slug = slugify(filepath.Base(s.root))
		}
		if err := s.shares.add(sh); err != nil {
			log.Printf("shares: %v", err)
			http.Error(w, "could not save share", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusCreated, viewOf(sh, now))

	case http.MethodDelete:
		removed, err := s.shares.remove(r.URL.Query().Get("id"))
		if err != nil {
			log.Printf("shares: %v", err)
			http.Error(w, "could not revoke share", http.StatusInternalServerError)
			return
		}
		if !removed {
			http.Error(w, "no such share", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// ── The SPA ─────────────────────────────────────────────────

// pageConfig is injected into index.html as `var RV = {...}`.
type pageConfig struct {
	Base string // URL prefix for API, websocket and page URLs ("" or "/s/<ref>")
	Mode string // local | owner | share
	File string // single-file share: the only file
}

func (s *server) serveIndex(rootName string, cfg pageConfig) http.HandlerFunc {
	html := renderIndex(s.index, rootName, cfg)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(html)
	}
}
