package main

// Property tests for invariants the code relies on without stating them.
// Pure functions get fuzz targets (the seeds run under plain `go test`;
// `go test -fuzz=FuzzX` explores further). The share boundary gets a
// model-based end-to-end test over a tree with dotfiles and symlinks.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// ── checkRel: the pure path decision ────────────────────────

// For every input, an accepted path is clean, relative and never above the
// root; it names the same place the request named (no clamping of ".." into
// the root); restricted scopes never accept a dot segment; single-file scopes
// accept only "." and that file.
func FuzzCheckRel(f *testing.F) {
	for _, s := range []string{"", ".", "..", "a/../..", "a/../b", "./a", "a//b/", `a\..\..\x`, ".env", "a/.git/c", "/abs", "x/./y/..", "...", "..a"} {
		f.Add(s, "", false)
		f.Add(s, "", true)
		f.Add(s, "b.md", true)
	}
	f.Fuzz(func(t *testing.T, rel, only string, restricted bool) {
		out, ok := checkRel(rel, only, restricted)
		if !ok {
			return
		}
		if out == "" || strings.HasPrefix(out, "/") || path.Clean(out) != out {
			t.Fatalf("checkRel(%q) = %q: not a clean relative path", rel, out)
		}
		for _, seg := range strings.Split(out, "/") {
			if seg == ".." {
				t.Fatalf("checkRel(%q) = %q climbs", rel, out)
			}
			if restricted && out != "." && out != only && strings.HasPrefix(seg, ".") {
				t.Fatalf("restricted checkRel(%q) = %q has a dot segment", rel, out)
			}
		}
		if only != "" && out != "." && out != only {
			t.Fatalf("checkRel(%q, only=%q) = %q", rel, only, out)
		}
		// Same place: joining the original request onto a root gives the
		// same path as joining the result (no silent clamping).
		in := rel
		if restricted {
			in = strings.ReplaceAll(in, `\`, "/")
		}
		if path.Join("/root", in) != path.Join("/root", out) {
			t.Fatalf("checkRel(%q) = %q names a different place", rel, out)
		}
	})
}

// escapes is exactly "the lexical walk leaves the root at some step".
func FuzzEscapes(f *testing.F) {
	for _, s := range []string{"..", "a/..", "a/../..", "./../x", "a/b/../../..", "", "a//..//.."} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, rel string) {
		// Reference: track the path with path.Join from a deep fake root and
		// see whether any prefix of the walk ends above it.
		cur, above := "/r", false
		for _, seg := range strings.Split(rel, "/") {
			cur = path.Join(cur, seg)
			if cur != "/r" && !strings.HasPrefix(cur, "/r/") {
				above = true
			}
		}
		if escapes(rel) != above {
			t.Fatalf("escapes(%q) = %v, reference %v", rel, escapes(rel), above)
		}
	})
}

// ── share refs, slugs, ids ──────────────────────────────────

var slugRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// Every slug is URL-safe, short, has no edge dashes, and a share's own URL
// always parses back to its id.
func FuzzSlugRoundTrip(f *testing.F) {
	for _, s := range []string{"", ".", "/", "a.md", "Ünïcödé 日本.md", "--x--", strings.Repeat("ab-", 30), `a\b\c.txt`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		s := slugify(p)
		if !slugRe.MatchString(s) {
			t.Fatalf("slugify(%q) = %q", p, s)
		}
		id, _ := newShareID(rand.New(rand.NewSource(int64(len(p)))))
		sh := Share{ID: id, Slug: s}
		got, ok := parseShareRef(sh.Ref())
		if !ok || got != id {
			t.Fatalf("parseShareRef(%q) = %q, %v", sh.Ref(), got, ok)
		}
	})
}

func FuzzParseShareRef(f *testing.F) {
	f.Add("x-ABCDEFGHIJKLMNOPQRSTUV")
	f.Add("ABCDEFGHIJKLMNOPQRSTUV")
	f.Add("x_ABCDEFGHIJKLMNOPQRSTUV")
	f.Fuzz(func(t *testing.T, ref string) {
		id, ok := parseShareRef(ref)
		if ok && (!validShareID(id) || !strings.HasSuffix(ref, id) || (len(ref) > shareIDLen && ref[len(ref)-shareIDLen-1] != '-')) {
			t.Fatalf("parseShareRef(%q) = %q", ref, id)
		}
	})
}

// Ids are uniform over the alphabet: each byte value < 248 maps to exactly 4
// candidate bytes per letter, so every letter has probability 4/248.
func TestShareID_Unbiased(t *testing.T) {
	counts := map[byte]int{}
	for b := 0; b < 248; b++ {
		counts[shareIDAlphabet[b%62]]++
	}
	for i := 0; i < len(shareIDAlphabet); i++ {
		if counts[shareIDAlphabet[i]] != 4 {
			t.Fatalf("letter %c drawn by %d byte values", shareIDAlphabet[i], counts[shareIDAlphabet[i]])
		}
	}
}

// ── redirects ───────────────────────────────────────────────

// After safeNext and http.Redirect's own cleaning, the browser lands on this
// host, whatever `next` was.
func FuzzSafeNextStaysLocal(f *testing.F) {
	for _, s := range []string{"/", "//evil.com", "/\\evil.com", "/\t/evil.com", "/.//evil.com", "/%2F%2Fevil.com", "https://evil.com", "/a?b=//c", "/@evil.com", "/..//evil.com"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, next string) {
		n := safeNext(next)
		req := httptest.NewRequest("POST", "https://repo.example/login", nil)
		w := httptest.NewRecorder()
		http.Redirect(w, req, n, http.StatusSeeOther)
		loc := w.Header().Get("Location")
		base, _ := url.Parse("https://repo.example/login")
		// Browsers drop tabs and newlines before parsing; safeNext refuses
		// them, so stripping here only matters if that ever regresses.
		clean := strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(loc)
		u, err := url.Parse(clean)
		if err != nil {
			t.Fatalf("safeNext(%q) -> Location %q unparseable", next, loc)
		}
		if got := base.ResolveReference(u); got.Host != "repo.example" || got.Scheme != "https" || strings.Contains(loc, `\`) {
			t.Fatalf("safeNext(%q) -> Location %q lands on %q", next, loc, got.Host)
		}
	})
}

// ── tokens ──────────────────────────────────────────────────

// Every place a signed token is accepted pins its kind, so a token of one
// kind is never accepted as another. Checked over all kinds × all checks.
func TestTokens_KindsNeverCross(t *testing.T) {
	e := newAuthEnv(t)
	s := e.app
	sh := Share{ID: "ABCDEFGHIJKLMNOPQRSTUV", PasswordHash: "x"}
	exp := e.now().Add(time.Hour).Unix()
	mk := map[string]claims{
		"owner":         {Kind: kindOwner, Inst: s.inst, FP: s.owner.fp, Exp: exp},
		"device":        {Kind: kindDevice, Inst: s.inst, Exp: exp},
		"share":         {Kind: kindShare, Inst: s.inst, Share: sh.ID, FP: sh.fingerprint(), Exp: exp},
		"owner-preview": {Kind: kindPreview, Inst: s.inst, FP: s.owner.fp, Exp: exp, Dir: "."},
		"share-preview": {Kind: kindPreview, Inst: s.inst, Share: sh.ID, FP: sh.fingerprint(), Exp: exp, Dir: "."},
	}
	accepts := map[string]func(tok string) bool{
		"owner": func(tok string) bool {
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(&http.Cookie{Name: ownerCookieName(s.inst), Value: tok})
			return s.ownerSession(r)
		},
		"device": func(tok string) bool {
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(&http.Cookie{Name: deviceCookieName(s.inst), Value: tok})
			return s.knownDevice(r)
		},
		"share": func(tok string) bool {
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(&http.Cookie{Name: shareCookieName(sh.ID), Value: tok})
			return s.shareSession(r, sh)
		},
		"owner-preview": func(tok string) bool { _, ok := s.checkPreviewToken(tok, "", s.owner.fp); return ok },
		"share-preview": func(tok string) bool { _, ok := s.checkPreviewToken(tok, sh.ID, sh.fingerprint()); return ok },
	}
	for kind, c := range mk {
		tok := signToken(s.secret, c)
		for check, ok := range accepts {
			if got := ok(tok); got != (kind == check) {
				t.Errorf("%s token accepted by %s check: %v", kind, check, got)
			}
		}
	}
}

// ── limiter ─────────────────────────────────────────────────

// Model check against random schedules. Proven properties:
//  1. Windows of one key are disjoint, each ≥ the window length, and grant
//     at most max attempts; hence any interval of one window's length grants
//     at most 2·max (two windows can straddle it), and that bound is reached.
//  2. A locked key stays locked until its window ends, however many other
//     keys arrive (prune never drops a key with count == max).
//  3. The table never exceeds limiterMaxEntries.
func TestLimiter_RandomSchedules(t *testing.T) {
	const max, win = 5, 15 * time.Minute
	rng := rand.New(rand.NewSource(1))
	for round := 0; round < 200; round++ {
		l := newLimiter(max, win)
		now := time.Unix(0, 0)
		grants := map[string][]time.Time{}
		lockedUntil := map[string]time.Time{}
		for step := 0; step < 400; step++ {
			now = now.Add(time.Duration(rng.Intn(120)) * time.Second)
			key := fmt.Sprintf("k%d", rng.Intn(4))
			if rng.Intn(500) == 0 {
				// A flood of fresh keys, as from an attacker rotating addresses.
				for i := 0; i < limiterMaxEntries+10; i++ {
					l.attempt(fmt.Sprintf("flood-%d-%d", round, i), now)
				}
			}
			if rng.Intn(40) == 0 {
				l.succeed(key)
				grants[key] = nil
				delete(lockedUntil, key)
				continue
			}
			_, ok := l.attempt(key, now)
			if until, locked := lockedUntil[key]; locked && now.Before(until) && ok {
				t.Fatalf("round %d: locked key %s granted at %v (locked until %v)", round, key, now, until)
			}
			if ok {
				grants[key] = append(grants[key], now)
			} else if a := l.entries[key]; a != nil && a.count >= max {
				lockedUntil[key] = a.start.Add(win)
			}
			if len(l.entries) > limiterMaxEntries {
				t.Fatalf("table has %d entries", len(l.entries))
			}
			g := grants[key]
			for i := range g {
				n := 0
				for j := i; j < len(g) && g[j].Sub(g[i]) < win; j++ {
					n++
				}
				if n > 2*max {
					t.Fatalf("round %d: %d grants for %s within one window", round, n, key)
				}
			}
		}
	}
	// The 2·max bound is tight: max at the end of a window, max at the start
	// of the next.
	l := newLimiter(max, win)
	t0 := time.Unix(0, 0)
	l.attempt("k", t0)
	n := 1
	for i := 1; i < max; i++ {
		if _, ok := l.attempt("k", t0.Add(win-time.Second)); ok {
			n++
		}
	}
	for i := 0; i < max; i++ {
		if _, ok := l.attempt("k", t0.Add(win)); ok {
			n++
		}
	}
	if n != 2*max {
		t.Fatalf("straddling grants = %d, want %d", n, 2*max)
	}
}

// ── websocket hub ───────────────────────────────────────────

// A client's send channel is closed only after it left the client map, and
// notifyAbs sends only under the same lock, so no send ever hits a closed
// channel. Run with -race.
func TestHub_NoSendOnClosedChannel(t *testing.T) {
	root := t.TempDir()
	h := newHub()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					h.notifyAbs(filepath.Join(root, "a.md"))
				}
			}
		}()
	}
	for i := 0; i < 2000; i++ {
		c := &wsClient{hub: h, send: make(chan []byte, 1), watched: map[string]bool{".": true}, scope: scope{root: root}}
		h.register(c)
		h.unregister(c)
	}
	close(stop)
	wg.Wait()
}

// ── renderIndex ─────────────────────────────────────────────

// Whatever the folder or file name, the page carries exactly the config it
// was given: the injected values parse back to themselves.
func FuzzRenderIndexConfig(f *testing.F) {
	for _, s := range []string{"repo", "</script><script>alert(1)</script>", "__RV_CONFIG_JS__", "a b", `"};alert(1);//`, "<!--__RV_HEAD_EXTRA__-->"} {
		f.Add(s, s)
	}
	raw, err := staticFiles.ReadFile("static/index.html")
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, name, file string) {
		// Names that aren't UTF-8 can't survive JSON (they become U+FFFD);
		// see TestCounterexample_NonUTF8Names.
		if !utf8.ValidString(name) || !utf8.ValidString(file) {
			t.Skip()
		}
		out := renderIndex(raw, name, pageConfig{Base: "/s/x-ABCDEFGHIJKLMNOPQRSTUV", Mode: "share", File: file})
		if bytes.Count(out, []byte("RV = ")) != bytes.Count(raw, []byte("RV = ")) {
			t.Fatal("config assignment duplicated")
		}
		_, after, _ := bytes.Cut(out, []byte("RV = "))
		dec := json.NewDecoder(bytes.NewReader(after))
		var cfg struct {
			Base, Mode string
			File       *string
		}
		if err := dec.Decode(&cfg); err != nil {
			t.Fatalf("injected config unparseable: %v", err)
		}
		want := file
		if cfg.Mode != "share" || cfg.File == nil && want != "" || cfg.File != nil && *cfg.File != want {
			t.Fatalf("config = %+v, want file %q", cfg, want)
		}
		// No closing tag can come out of a JSON value (json escapes '<').
		_, nameJS, _ := bytes.Cut(out, []byte("var rootDirName = "))
		var got string
		if err := json.NewDecoder(bytes.NewReader(nameJS)).Decode(&got); err != nil || got != name {
			t.Fatalf("root name %q came back as %q (%v)", name, got, err)
		}
	})
}

// ── the share boundary, end to end ──────────────────────────

// Model: a tree where every file holds the marker MARK:<its path>. For each
// share, the visible files are exactly those under the share's folder (or
// the one shared file) with no dot segment below it, whose real path stays
// inside the share's folder. Every endpoint is asked about every path in
// many spellings; no response may contain a marker outside the visible set,
// nor the name of a hidden entry.
func TestShareBoundary_Model(t *testing.T) {
	e := newAuthEnv(t)
	root := e.root
	outside := t.TempDir()
	write := func(rel string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		body := "MARK:" + rel + "\n"
		if strings.HasSuffix(rel, ".html") {
			body = "<html><body><p>" + body + "</p></body></html>"
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"pub/a.md", "pub/.env", "pub/.git/config", "pub/sub/b.md", "pub/sub/.hidden.md", "pub/page.html", "pub/c.jsonl", "secret.md", "private/p.md", "single.md", ".env"} {
		write(f)
	}
	os.WriteFile(filepath.Join(outside, "x.md"), []byte("MARK:outside/x.md\n"), 0o644)
	links := map[string]string{
		"pub/in-link.md":  "../secret.md",
		"pub/out-link.md": filepath.Join(outside, "x.md"),
		"pub/dirlink":     "../private",
		"pub/outdir":      outside,
	}
	for l, target := range links {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(l))); err != nil {
			t.Skip("symlinks unsupported:", err)
		}
	}
	os.WriteFile(filepath.Join(root, "pub", "c.jsonl"), []byte(`{"m":"MARK:pub/c.jsonl"}`+"\n"), 0o644)

	all := []string{"pub/a.md", "pub/.env", "pub/.git/config", "pub/sub/b.md", "pub/sub/.hidden.md", "pub/page.html", "pub/c.jsonl", "secret.md", "private/p.md", "single.md", ".env", "outside/x.md"}
	hiddenNames := []string{".env", ".git", ".hidden", "in-link", "out-link", "dirlink", "outdir", "secret", "private"}
	shares := map[string][]string{ // shared path -> visible markers
		"pub":       {"pub/a.md", "pub/sub/b.md", "pub/page.html", "pub/c.jsonl"},
		"pub/sub":   {"pub/sub/b.md"},
		"single.md": {"single.md"},
		"pub/a.md":  {"pub/a.md"},
	}

	owner := e.client()
	e.login(owner)
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	markRe := regexp.MustCompile(`MARK:([A-Za-z0-9_./-]+)`)
	get := func(u string, agent bool) (int, string) {
		req, err := http.NewRequest("GET", e.srv.URL+u, nil)
		if err != nil {
			return 0, ""
		}
		if !agent {
			req.Header.Set("Sec-Fetch-Dest", "empty")
		}
		r, err := anon.Do(req)
		if err != nil {
			return 0, ""
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}

	for shared, visible := range shares {
		sh := e.createShare(owner, shared, "", 0)
		allowed := map[string]bool{}
		for _, v := range visible {
			allowed[v] = true
		}
		base := shared + "/" // request paths are relative to the share's folder
		if strings.Contains(path.Base(shared), ".") {
			base = strings.TrimPrefix(path.Dir(shared)+"/", "./")
		}
		var paths []string
		for _, f := range append(all, "pub/in-link.md", "pub/out-link.md", "pub/dirlink/p.md", "pub/outdir/x.md", "pub/sub", "pub/dirlink", "pub/outdir", ".", "") {
			rel := strings.TrimPrefix(f, base)
			for _, p := range []string{f, rel, "./" + rel, "../" + rel, "../../" + rel, "sub/../" + rel, "sub/../../" + rel, `..\` + rel, "/" + rel, rel + "/", "%2e%2e/" + rel, rel + "/."} {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		check := func(what string, code int, body string, names bool) {
			if code != http.StatusOK {
				return
			}
			for _, m := range markRe.FindAllStringSubmatch(body, -1) {
				if !allowed[m[1]] {
					t.Errorf("share %s: %s leaked %s", shared, what, m[1])
				}
			}
			if names {
				for _, n := range hiddenNames {
					if strings.Contains(body, n) {
						t.Errorf("share %s: %s names hidden entry %q", shared, what, n)
					}
				}
			}
		}
		for _, p := range paths {
			q := url.QueryEscape(p)
			for _, ep := range []string{"/api/file?path=", "/api/raw?path=", "/api/tree?path=", "/api/jsonl?path=", "/api/backlinks?path=", "/api/thumb?path="} {
				code, body := get(sh.URL+ep+q, false)
				check(ep+p, code, body, ep == "/api/tree?path=" || ep == "/api/thumb?path=")
			}
			code, body := get(sh.URL+"/_raw/"+p, false)
			check("/_raw/"+p, code, body, false)
			code, body = get(sh.URL+"/"+p, true)
			check("agent /"+p, code, body, true)
		}
		for _, ep := range []string{"/api/files", "/api/recent", "/api/search?q=MARK", "/api/search?q=env", "/"} {
			code, body := get(sh.URL+ep, ep == "/")
			check(ep, code, body, true)
		}
	}
}
