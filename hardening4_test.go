package main

// Regressions for the December 2026 security scan: each test states the
// property it protects.

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The share page builds every URL from RV.base and the password form from
// its action. Both must be the share's canonical link, never the slug as it
// arrived: a slug with backslashes and "?" would point the page's requests
// at other endpoints (browsers turn "\" into "/").
func TestShareArea_BaseIsCanonical(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	open := e.createShare(owner, "subdir", "", 0)
	locked := e.createShare(owner, "hello.md", "pw", 0)

	for _, sh := range []shareView{open, locked} {
		crafted := "/s/" + url.PathEscape(`\..\..\api\file?path=.env&x=-`+sh.ID) + "/"
		r := e.get(e.client(), crafted)
		if r.code != http.StatusMovedPermanently || r.header.Get("Location") != sh.URL+"/" {
			t.Fatalf("crafted ref: %d %q, want 301 to %s/", r.code, r.header.Get("Location"), sh.URL)
		}
	}

	r := e.get(e.client(), open.URL+"/")
	if r.code != http.StatusOK || !strings.Contains(r.body, `"base":"`+open.URL+`"`) {
		t.Fatalf("canonical page: %d, base not %s", r.code, open.URL)
	}
	r = e.get(e.client(), locked.URL+"/")
	if !strings.Contains(r.body, `action="`+locked.URL+`/login"`) {
		t.Fatalf("prompt form action is not canonical")
	}
}

// A non-canonical password POST keeps its method and body through the
// redirect (308), so a renamed link's form still works.
func TestShareArea_NonCanonicalPostKeepsMethod(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "hello.md", "pw", 0)
	r := e.postForm(e.client(), "/s/"+sh.ID+"/login", url.Values{"password": {"pw"}})
	if r.code != http.StatusPermanentRedirect || r.header.Get("Location") != sh.URL+"/login" {
		t.Fatalf("got %d %q", r.code, r.header.Get("Location"))
	}
}

// Slugs that aren't what slugify makes (a hand-edited store) are left out
// of the link rather than reflected into pages.
func TestShareRef_UnsafeSlugFallsBackToID(t *testing.T) {
	for slug, want := range map[string]string{
		"notes":                           "notes-ID",
		"":                                "ID",
		`a\..\b`:                          "ID",
		"x?y":                             "ID",
		"UPPER":                           "ID",
		strings.Repeat("a", slugMaxLen+1): "ID",
	} {
		if got := (Share{ID: "ID", Slug: slug}).Ref(); got != want {
			t.Errorf("slug %q: Ref() = %q, want %q", slug, got, want)
		}
	}
}

func lockShareTarget(e *authEnv, sh shareView) {
	for i := 0; i < loginTargetMax+5; i++ {
		e.do(e.client(), "POST", sh.URL+"/login", strings.NewReader(url.Values{"password": {"guess"}}.Encode()), map[string]string{
			"Content-Type": "application/x-www-form-urlencoded", "Origin": e.srv.URL,
			"Cf-Connecting-IP": fmt.Sprintf("198.51.%d.%d", i/250, i%250),
		})
	}
}

func shareLoginFrom(e *authEnv, c *http.Client, sh shareView, ip, pw string) int {
	return e.do(c, "POST", sh.URL+"/login", strings.NewReader(url.Values{"password": {pw}}.Encode()), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded", "Origin": e.srv.URL, "Cf-Connecting-IP": ip,
	}).code
}

// Someone flooding a share's password form with wrong guesses can block
// browsers that never unlocked it, but not those that did.
func TestShareLogin_KnownDeviceSurvivesTargetLockout(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "hello.md", "pw", 0)

	visitor := e.client()
	if code := shareLoginFrom(e, visitor, sh, "192.0.2.1", "pw"); code != http.StatusSeeOther {
		t.Fatalf("first unlock: %d", code)
	}
	lockShareTarget(e, sh)
	if code := shareLoginFrom(e, e.client(), sh, "203.0.113.7", "pw"); code != http.StatusTooManyRequests {
		t.Fatalf("new browser during the attack: %d, want 429", code)
	}
	if code := shareLoginFrom(e, visitor, sh, "203.0.113.8", "pw"); code != http.StatusSeeOther {
		t.Fatalf("known browser during the attack: %d, want 303", code)
	}
}

// A share's device token is not the owner's: presented as the owner's
// device cookie, it doesn't skip the owner login's ceiling.
func TestShareDeviceToken_NotAnOwnerDevice(t *testing.T) {
	e := newAuthEnv(t)
	shareDev := signToken(e.app.secret, claims{Kind: kindDevice, Inst: e.app.inst, Share: "x", Exp: e.now().Unix() + 3600})
	req := httpRequestWithCookie(t, e, deviceCookieName(e.app.inst), shareDev)
	if e.app.knownDevice(req) {
		t.Fatal("share device token accepted as an owner device")
	}
	ownerDev := signToken(e.app.secret, claims{Kind: kindDevice, Inst: e.app.inst, Exp: e.now().Unix() + 3600})
	if !e.app.knownDevice(httpRequestWithCookie(t, e, deviceCookieName(e.app.inst), ownerDev)) {
		t.Fatal("owner device token refused")
	}
	// Nor is an owner device token a device of any share.
	if e.app.knownShareDevice(httpRequestWithCookie(t, e, shareDeviceCookieName("x"), ownerDev), Share{ID: "x"}) {
		t.Fatal("owner device token accepted for a share")
	}
}

func httpRequestWithCookie(t *testing.T, e *authEnv, name, value string) *http.Request {
	t.Helper()
	req, err := http.NewRequest("GET", e.srv.URL+"/login", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: name, Value: value})
	return req
}

// A correct Bearer password is checked with bcrypt once, then remembered:
// an agent fetching many files can't keep the bcrypt slots busy, and keeps
// working while someone floods the share with wrong guesses.
func TestBearer_CorrectPasswordIsRemembered(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "subdir", "agent pw", 0)
	auth := map[string]string{"Authorization": "Bearer agent pw"}
	if r := e.agentGet(sh.URL+"/", auth); r.code != 200 {
		t.Fatalf("first request: %d", r.code)
	}
	lockShareTarget(e, sh)
	if r := e.agentGet(sh.URL+"/", map[string]string{"Authorization": "Bearer other"}); r.code != http.StatusTooManyRequests {
		t.Fatalf("wrong password during the attack: %d, want 429", r.code)
	}
	if r := e.agentGet(sh.URL+"/", auth); r.code != 200 {
		t.Fatalf("remembered password during the attack: %d", r.code)
	}
	// The cache is per client: another address guessing the right password
	// during the lockout learns nothing (no free oracle).
	other := map[string]string{"Authorization": "Bearer agent pw", "Cf-Connecting-IP": "203.0.113.50"}
	if r := e.agentGet(sh.URL+"/", other); r.code != http.StatusTooManyRequests {
		t.Fatalf("right password from another client during the lockout: %d, want 429", r.code)
	}
	e.advance(bearerCacheTTL + 1)
	if r := e.agentGet(sh.URL+"/", auth); r.code != http.StatusTooManyRequests {
		t.Fatalf("after the cache expired it is checked again: %d, want 429", r.code)
	}
}

// Behind a local proxy that doesn't overwrite Cf-Connecting-IP, the header
// can be switched off so clients can't pick their own rate-limit key.
func TestClientIP_HeaderCanBeDisabled(t *testing.T) {
	req, _ := http.NewRequest("GET", "/", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Cf-Connecting-IP", "203.0.113.9")
	if got := clientIP(req); got != "203.0.113.9" {
		t.Fatalf("default: %q", got)
	}
	defer func(h string) { clientIPHeader = h }(clientIPHeader)
	clientIPHeader = ""
	if got := clientIP(req); got != "127.0.0.1" {
		t.Fatalf("disabled: %q", got)
	}
	clientIPHeader = "X-Real-IP"
	req.Header.Set("X-Real-IP", "198.51.100.4")
	if got := clientIP(req); got != "198.51.100.4" {
		t.Fatalf("custom header: %q", got)
	}
}

// Encoded dot segments after a share ref don't redirect out of the share
// area (the redirect target is cleaned).
func TestShareArea_DotSegmentsNotRedirectedOut(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "subdir", "", 0)
	for _, p := range []string{"/s/" + sh.ID + "/..%2F..%2Fapi%2Ftree", "/s/" + sh.ID + "/a%2F..%2F..%2F..%2Flogin"} {
		r := e.get(e.client(), p)
		if loc := r.header.Get("Location"); loc != "" && !strings.HasPrefix(loc, "/s/") {
			t.Errorf("%s redirected out of the share area to %s", p, loc)
		}
	}
	if r := e.get(e.client(), sh.URL+"/nested.md/"); r.code == http.StatusNotFound {
		t.Errorf("a trailing slash is not a dot segment: %d", r.code)
	}
}
