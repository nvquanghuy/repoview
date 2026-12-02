package main

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// asAgent makes a request the way an AI agent's fetch tool or curl does: no
// Sec-Fetch-Dest header.
var asAgent = map[string]string{"Sec-Fetch-Dest": ""}

func withHeaders(a map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func (e *authEnv) agentGet(path string, hdr map[string]string) resp {
	e.t.Helper()
	return e.do(e.client(), "GET", path, nil, withHeaders(asAgent, flatten(hdr)...))
}

func flatten(m map[string]string) []string {
	var kv []string
	for k, v := range m {
		kv = append(kv, k, v)
	}
	return kv
}

func TestAgentRequest(t *testing.T) {
	for _, tc := range []struct {
		method, dest, accept string
		want                 bool
	}{
		{"GET", "", "*/*", true},
		{"HEAD", "", "", true},
		{"GET", "document", "text/html,*/*;q=0.8", false},
		{"GET", "empty", "*/*", false},
		{"GET", "document", "text/markdown, text/html;q=0.9", true},
		{"GET", "document", "text/markdown;q=0", false},
		{"POST", "", "", false},
	} {
		r, _ := http.NewRequest(tc.method, "/s/x/", nil)
		if tc.dest != "" {
			r.Header.Set("Sec-Fetch-Dest", tc.dest)
		}
		r.Header.Set("Accept", tc.accept)
		if got := agentRequest(r); got != tc.want {
			t.Errorf("%s dest=%q accept=%q: got %v", tc.method, tc.dest, tc.accept, got)
		}
	}
}

func TestBearerPassword(t *testing.T) {
	for h, want := range map[string]string{
		"Bearer s3cret":    "s3cret",
		"bearer  spaced ":  "spaced",
		"Basic dXNlcjpwdw": "",
		"Bearer ":          "",
		"":                 "",
	} {
		r, _ := http.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", h)
		got, ok := bearerPassword(r)
		if got != want || ok != (want != "") {
			t.Errorf("%q: got %q %v", h, got, ok)
		}
	}
}

func TestAgent_FileShareReturnsRawText(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "hello.md", "", 0)
	want, _ := os.ReadFile(filepath.Join(e.root, "hello.md"))

	r := e.agentGet(sh.URL+"/", nil)
	if r.code != 200 || r.body != string(want) {
		t.Fatalf("agent view: %d %q", r.code, r.body)
	}
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/markdown") {
		t.Errorf("content type %q", ct)
	}
	// Agents that send browser headers can ask for the text view.
	r = e.do(e.client(), "GET", sh.URL+"/", nil, map[string]string{"Sec-Fetch-Dest": "document", "Accept": "text/markdown"})
	if r.body != string(want) {
		t.Errorf("Accept: text/markdown got %q", r.body)
	}
	// Browsers still get the app, with hints for agents that don't run JS.
	r = e.do(e.client(), "GET", sh.URL+"/", nil, map[string]string{"Sec-Fetch-Dest": "document"})
	for _, s := range []string{`"mode":"share"`, `<noscript>`, `rel="alternate" type="text/markdown"`} {
		if !strings.Contains(r.body, s) {
			t.Errorf("browser page lacks %s", s)
		}
	}
	// Nothing but the shared file.
	if r := e.agentGet(sh.URL+"/data.csv", nil); r.code != 404 {
		t.Errorf("other file in a file share: %d", r.code)
	}
}

func TestAgent_OwnerAppHasNoAgentHints(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	r := e.get(owner, "/")
	if strings.Contains(r.body, "<noscript>") || strings.Contains(r.body, "__RV_") {
		t.Error("owner page has share hints or unfilled placeholders")
	}
	// The owner area stays behind the login for agents.
	if r := e.agentGet("/hello.md", nil); r.code != http.StatusSeeOther {
		t.Errorf("owner area as agent: %d", r.code)
	}
}

var linkRe = regexp.MustCompile(`\]\((http[^)]+)\)`)

func TestAgent_FolderShareListsFilesWithFollowableLinks(t *testing.T) {
	e := newAuthEnv(t)
	sub := filepath.Join(e.root, "subdir")
	os.WriteFile(filepath.Join(sub, "a (b) c.md"), []byte("paren file"), 0o644)
	os.WriteFile(filepath.Join(sub, ".secret"), []byte("hidden"), 0o644)
	os.WriteFile(filepath.Join(sub, "page.html"), []byte("<script>alert(1)</script>"), 0o644)
	os.WriteFile(filepath.Join(sub, "img.png"), []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644)
	os.MkdirAll(filepath.Join(sub, "deep"), 0o755)
	os.WriteFile(filepath.Join(sub, "deep", "x.txt"), []byte("deep text"), 0o644)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "subdir", "", 0)

	r := e.agentGet(sh.URL+"/", nil)
	if r.code != 200 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/markdown") {
		t.Fatalf("listing: %d %s", r.code, r.header.Get("Content-Type"))
	}
	if !strings.Contains(r.body, "Shared folder") || strings.Contains(r.body, "secret") {
		t.Errorf("listing:\n%s", r.body)
	}
	links := map[string]string{}
	for _, m := range linkRe.FindAllStringSubmatch(r.body, -1) {
		if !strings.HasPrefix(m[1], e.srv.URL+sh.URL+"/") {
			t.Errorf("link not absolute in the share: %s", m[1])
		}
		links[m[1]] = strings.TrimPrefix(m[1], e.srv.URL)
	}
	if len(links) != 6 { // README.md, nested.md, a (b) c.md, page.html, img.png, deep/x.txt
		t.Fatalf("want 6 links, got %v\n%s", links, r.body)
	}
	for _, p := range links {
		got := e.agentGet(p, nil)
		switch {
		case strings.HasSuffix(p, "c.md"):
			if got.body != "paren file" {
				t.Errorf("%s: %d %q", p, got.code, got.body)
			}
		case strings.HasSuffix(p, ".html"):
			// Never served as something a browser would run.
			if ct := got.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
				t.Errorf("html served as %q", ct)
			}
		case strings.HasSuffix(p, ".png"):
			if ct := got.header.Get("Content-Type"); ct != "image/png" {
				t.Errorf("png served as %q", ct)
			}
		default:
			if got.code != 200 {
				t.Errorf("%s: %d", p, got.code)
			}
		}
	}
	// A sub-folder lists just its files.
	if r := e.agentGet(sh.URL+"/deep", nil); !strings.Contains(r.body, "x.txt") || strings.Contains(r.body, "nested.md") {
		t.Errorf("sub-folder listing:\n%s", r.body)
	}
	for _, p := range []string{"/.secret", "/missing.md", "/../hello.md"} {
		if r := e.agentGet(sh.URL+p, nil); r.code == 200 {
			t.Errorf("%s: %d %q", p, r.code, r.body)
		}
	}
}

func TestAgent_PasswordShareWithBearer(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "subdir", "pw for agents", 0)

	// No password: instructions, without the item's name.
	r := e.agentGet(sh.URL+"/", nil)
	if r.code != 401 || !strings.Contains(r.body, "Authorization: Bearer <password>") || !strings.Contains(r.body, "#k=") {
		t.Fatalf("locked: %d %s", r.code, r.body)
	}
	if strings.Contains(r.body, "nested") || r.header.Get("WWW-Authenticate") == "" {
		t.Errorf("locked response: %v %s", r.header, r.body)
	}
	if r := e.agentGet(sh.URL+"/api/tree", nil); r.code != 401 || !strings.Contains(r.body, "Bearer") {
		t.Errorf("locked API: %d %s", r.code, r.body)
	}

	auth := map[string]string{"Authorization": "Bearer pw for agents"}
	r = e.agentGet(sh.URL+"/", auth)
	if r.code != 200 || !strings.Contains(r.body, "nested.md") || !strings.Contains(r.body, "Authorization header") {
		t.Fatalf("unlocked listing: %d %s", r.code, r.body)
	}
	if r := e.agentGet(sh.URL+"/nested.md", auth); r.code != 200 || r.body == "" {
		t.Errorf("file: %d", r.code)
	}
	if r := e.agentGet(sh.URL+"/api/tree", auth); r.code != 200 {
		t.Errorf("API with bearer: %d", r.code)
	}
	// No cookie is set: every request carries the password.
	if r.header.Get("Set-Cookie") != "" {
		t.Error("bearer request set a cookie")
	}

	// Wrong passwords are rate limited like the form.
	bad := map[string]string{"Authorization": "Bearer nope"}
	if r := e.agentGet(sh.URL+"/", bad); r.code != 401 || !strings.Contains(r.body, "Incorrect") {
		t.Errorf("wrong password: %d %s", r.code, r.body)
	}
	var last resp
	for i := 0; i < loginMaxFailures+1; i++ {
		last = e.agentGet(sh.URL+"/", bad)
	}
	if last.code != http.StatusTooManyRequests || last.header.Get("Retry-After") == "" {
		t.Errorf("after many failures: %d", last.code)
	}
}

func TestAgent_BrowserPromptHasAgentNote(t *testing.T) {
	e := newAuthEnv(t)
	owner := e.client()
	e.login(owner)
	sh := e.createShare(owner, "subdir", "pw", 0)
	r := e.do(e.client(), "GET", sh.URL+"/", nil, map[string]string{"Sec-Fetch-Dest": "document"})
	if r.code != 200 || !strings.Contains(r.body, `class="agent-note"`) || !strings.Contains(r.body, "Authorization: Bearer") {
		t.Errorf("prompt page: %d %s", r.code, r.body)
	}
}

func TestRobotsTxtAllowsShares(t *testing.T) {
	e := newAuthEnv(t)
	r := e.agentGet("/robots.txt", nil)
	if r.code != 200 || !strings.Contains(r.body, "Allow: /s/") || !strings.Contains(r.body, "Disallow: /\n") {
		t.Errorf("robots.txt: %d %q", r.code, r.body)
	}
}
