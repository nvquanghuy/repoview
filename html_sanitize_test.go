package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func renderVaultNote(t *testing.T, src string) string {
	t.Helper()
	old := isObsidianVault
	isObsidianVault = true
	defer func() { isObsidianVault = old }()
	var buf bytes.Buffer
	renderMarkdown(&buf, []byte(src))
	return buf.String()
}

// Any cloned repository can ship an .obsidian folder, which turns raw HTML
// on: that HTML must not be able to run script in the app's page.
func TestVaultHTML_NothingRunsScript(t *testing.T) {
	for _, src := range []string{
		`<img src=x onerror="alert(1)">`,
		`<script>alert(1)</script>`,
		`<svg onload="alert(1)"><script>alert(1)</script></svg>`,
		`<iframe srcdoc="<script>alert(1)</script>"></iframe>`,
		`<iframe src="javascript:alert(1)"></iframe>`,
		`<iframe src="/_raw/evil.html"></iframe>`,
		`<iframe src="https://www.youtube.com.evil.example/embed/x"></iframe>`,
		"<a href=\"java\tscript:alert(1)\">x</a>",
		`<a href="data:text/html,<script>alert(1)</script>">x</a>`,
		`<details open ontoggle="alert(1)"><summary>x</summary></details>`,
		`<video src=x onerror="alert(1)"></video>`,
		`<form action="https://evil.example"><button formaction="javascript:alert(1)">x</button></form>`,
		`<input type="password" autofocus onfocus="alert(1)">`,
		`<object data="evil.html"></object><embed src="evil.html">`,
		`<style>@import "https://evil.example/x.css";</style>`,
		`<math><mtext><table><mglyph><style><img src=x onerror=alert(1)></style></mglyph></table></mtext></math>`,
		`<base href="https://evil.example/">`,
		`<meta http-equiv="refresh" content="0;url=https://evil.example">`,
		`<div class="rv-modal-overlay open" style="position:fixed;inset:0;background:url(https://evil.example/x)">x</div>`,
		"[[x\" onmouseover=\"alert(1)]]",
	} {
		out := strings.ToLower(renderVaultNote(t, src))
		// Text and attribute values are escaped, so raw markup is what counts.
		for _, bad := range []string{
			"<script", "<svg", "<math", "<object", "<embed", "<style", "<base", "<meta", "<form", "<button",
			` onerror="`, ` onload="`, ` ontoggle="`, ` onfocus="`, ` onmouseover="`, "srcdoc", "formaction",
			`href="java`, `href="data:`, `src="java`, "_raw/evil", "evil.example/embed", `"password"`, "rv-modal", "position", "url(",
		} {
			if strings.Contains(out, bad) {
				t.Errorf("%q rendered %q: %s", src, bad, out)
			}
		}
	}
}

func TestVaultHTML_FormattingKept(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"[[My Note#Part|see]]", `<a class="wiki-link" href="#" data-wiki-target="My Note" data-wiki-heading="Part">see</a>`},
		{"[[pic.png|300x200]]", `<img class="wiki-image" data-wiki-target="pic.png" width="300" height="200" alt="pic">`},
		{"[[Ghi chú Tử]]", `data-wiki-target="Ghi chú Tử"`},
		{"# Set up", `<h1 id="set-up">`},
		{"```mermaid\ngraph TD\n```", `<code class="language-mermaid">`},
		{"3. three", `<ol start="3">`},
		{"- [x] done", `<input checked="" disabled="" type="checkbox"`},
		{"|a|\n|:-:|\n|b|", `text-align: center`},
		{"[x](https://example.com/a)", `<a href="https://example.com/a">x</a>`},
		{"[x](sub/my%20note.md#part)", `<a href="sub/my%20note.md#part">x</a>`},
		{"[x](obsidian://open?vault=a)", `href="obsidian://open?vault=a"`},
		{"![x](img/a%20b.png)", `<img src="img/a%20b.png" alt="x"`},
		{`<img src="a.png" width="200">`, `<img src="a.png" width="200">`},
		{`<img src="data:image/png;base64,iVBORw0KGgo=">`, `src="data:image/png;base64,iVBORw0KGgo="`},
		{"<details open><summary>More</summary>text</details>", `<summary>More</summary>`},
		{`a <kbd>Ctrl</kbd> <mark>b</mark> x<sub>2</sub>`, `<kbd>Ctrl</kbd> <mark>b</mark> x<sub>2</sub>`},
		{`<span style="color: red; position: fixed">x</span>`, `<span style="color: red">x</span>`},
		{`<font color="#ff0000">x</font>`, `<font color="#ff0000">x</font>`},
		{`<p align="center">x</p>`, `<p align="center">x</p>`},
		{`<iframe width="560" height="315" src="https://www.youtube.com/embed/abc"></iframe>`, `src="https://www.youtube.com/embed/abc" sandbox="`},
		{`<video controls src="clip.mp4"></video>`, `<video controls="" src="clip.mp4">`},
	} {
		if out := renderVaultNote(t, tc.src); !strings.Contains(out, tc.want) {
			t.Errorf("%q: want %q in %s", tc.src, tc.want, out)
		}
	}
}

// A cloned repository can hold symlinks to anything the user can read.
func TestOwner_SymlinksLeavingRootRefused(t *testing.T) {
	base := t.TempDir()
	root, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
	os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	os.MkdirAll(outside, 0o755)
	for p, s := range map[string]string{
		filepath.Join(outside, "secret.md"):    "canaryword [a](a.md)",
		filepath.Join(outside, "secret.jsonl"): `{"k":"canaryword"}`,
		filepath.Join(root, "a.md"):            "hello",
	} {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"leak.md":    filepath.Join(outside, "secret.md"),
		"rel.md":     "../outside/secret.md",
		"leak.jsonl": filepath.Join(outside, "secret.jsonl"),
		"leakdir":    outside,
		"in.md":      filepath.Join(root, "a.md"),
		"indir":      "sub",
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Skip("symlinks unsupported:", err)
		}
	}
	// The served folder may itself be reached through a symlink.
	alias := filepath.Join(base, "alias")
	os.Symlink(root, alias)

	for _, served := range []string{root, alias} {
		setRoot(t, served)
		srv := newTestServer(t)
		get := func(u string) (int, string) {
			r, err := http.Get(srv.URL + u)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			var b bytes.Buffer
			b.ReadFrom(r.Body)
			return r.StatusCode, b.String()
		}
		for _, u := range []string{
			"/api/file?path=leak.md", "/api/file?path=rel.md", "/api/file?path=leakdir/secret.md",
			"/api/jsonl?path=leak.jsonl", "/api/raw?path=leak.md", "/_raw/leakdir/secret.md", "/api/tree?path=leakdir",
		} {
			if code, body := get(u); code == http.StatusOK || strings.Contains(body, "canaryword") {
				t.Errorf("%s: %d %s", u, code, body)
			}
		}
		if _, body := get("/api/search?q=canaryword"); strings.Contains(body, "secret") || !strings.Contains(body, `"total":0`) {
			t.Errorf("search reads outside the root: %s", body)
		}
		if _, body := get("/api/backlinks?path=a.md"); strings.Contains(body, "canaryword") {
			t.Errorf("backlinks read outside the root: %s", body)
		}
		for _, u := range []string{"/api/file?path=in.md", "/api/tree?path=indir", "/api/file?path=a.md"} {
			if code, body := get(u); code != http.StatusOK {
				t.Errorf("%s inside the root: %d %s", u, code, body)
			}
		}
		if served == alias {
			srv.Close() // a walk doesn't enter a symlinked root, so nothing is listed
			continue
		}
		_, body := get("/api/files")
		var files []string
		json.Unmarshal([]byte(body), &files)
		slices.Sort(files)
		if !slices.Contains(files, "in.md") || slices.Contains(files, "leak.md") {
			t.Errorf("files = %v", files)
		}
		// Opening in an editor resolves paths the same way.
		req := httptest.NewRequest("POST", "/api/open?editor=vscode&path="+url.QueryEscape("leak.md"), nil)
		w := httptest.NewRecorder()
		handleOpen(w, req)
		if !strings.Contains(w.Body.String(), "invalid path") {
			t.Errorf("open: %s", w.Body)
		}
		srv.Close()
	}
}

// A path listed below a folder that is really a symlink out (git's index can
// say so) is dropped too.
func TestFilesInside_SymlinkedParent(t *testing.T) {
	base := t.TempDir()
	root, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
	os.MkdirAll(root, 0o755)
	os.MkdirAll(outside, 0o755)
	os.WriteFile(filepath.Join(outside, "s.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "a.md"), []byte("x"), 0o644)
	if err := os.Symlink(outside, filepath.Join(root, "d")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	if got := filesInside(root, []string{"a.md", "d/s.md"}); !slices.Equal(got, []string{"a.md"}) {
		t.Fatalf("got %v", got)
	}
}
