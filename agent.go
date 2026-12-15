package main

import (
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"unicode"
)

// Agent access to share links: AI agents and scripts fetch a share URL over
// plain HTTP, without running the SPA's JavaScript. They get the shared
// content as text from the same URL, and password shares accept the
// password as "Authorization: Bearer <password>". The instructions they need
// are in the responses themselves. See docs/design/public-access-and-sharing.md.

// maxAgentListing caps the files a folder listing names.
const maxAgentListing = 5000

// agentRequest reports whether a page request comes from something other
// than a browser loading the page. Every current browser sends
// Sec-Fetch-Dest on navigations and HTTP clients (curl, agents' fetch tools)
// don't; "Accept: text/markdown" asks for the text view explicitly.
func agentRequest(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	return acceptsMarkdown(r.Header.Get("Accept")) || r.Header.Get("Sec-Fetch-Dest") == ""
}

func acceptsMarkdown(accept string) bool {
	for _, part := range strings.Split(accept, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err == nil && mt == "text/markdown" && params["q"] != "0" {
			return true
		}
	}
	return false
}

// bearerPassword returns the password from "Authorization: Bearer <password>".
func bearerPassword(r *http.Request) (string, bool) {
	scheme, val, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	val = strings.TrimSpace(val)
	return val, val != ""
}

// absURL is the public URL of a local path, as the client reached us.
func absURL(r *http.Request, p string) string {
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host + p
}

// escapeURLPath escapes each segment of a slash path, plus parentheses so the
// URL can sit inside a markdown link.
func escapeURLPath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = strings.NewReplacer("(", "%28", ")", "%29").Replace(url.PathEscape(s))
	}
	return strings.Join(segs, "/")
}

func writeText(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprint(w, body)
}

// agentLockedText tells an agent how to unlock a password share.
func agentLockedText(shareURL string) string {
	return "This RepoView link is password protected.\n\n" +
		"Send the password in an Authorization header on every request to this link:\n\n" +
		"    Authorization: Bearer <password>\n\n" +
		"If the link you were given ends in #k=<value>, URL-decode <value>: that is the password.\n" +
		"Browsers never send the part after #, so it never reached this server.\n\n" +
		"Example:\n\n" +
		"    curl -H \"Authorization: Bearer <password>\" " + shareURL + "/\n"
}

// writeLocked answers an agent or API client that reached a password share
// without a password.
func writeLocked(w http.ResponseWriter, r *http.Request, base string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="RepoView share"`)
	writeText(w, http.StatusUnauthorized, agentLockedText(absURL(r, base)))
}

// serveAgentView serves the text view of a share page: a file's raw
// contents, or a markdown list of a folder's files with full URLs.
func serveAgentView(w http.ResponseWriter, r *http.Request, sc scope, base, name, sub string, bearer bool) {
	rel := strings.Trim(sub, "/")
	if rel == "" {
		rel = "."
		if sc.only != "" {
			rel = sc.only
		}
	}
	notFound := func() { writeText(w, http.StatusNotFound, "Not found in this shared item.\n") }
	abs, err := sc.resolve(rel)
	if err != nil {
		notFound()
		return
	}
	info, err := os.Stat(abs)
	if err != nil {
		notFound()
		return
	}
	if info.IsDir() {
		writeAgentListing(w, r, sc, base, name, rel, bearer)
		return
	}
	if !info.Mode().IsRegular() {
		notFound()
		return
	}
	if _, binary := sniffBinary(abs); binary {
		serveRawFile(w, r, rel) // its own content type, sandboxed if scriptable
		return
	}
	f, info, err := openRegular(abs)
	if err != nil {
		notFound()
		return
	}
	defer f.Close()
	// Text is always served as text, never as HTML or SVG a browser would run.
	ct := "text/plain; charset=utf-8"
	switch strings.ToLower(path.Ext(rel)) {
	case ".md", ".markdown":
		ct = "text/markdown; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func writeAgentListing(w http.ResponseWriter, r *http.Request, sc scope, base, name, rel string, bearer bool) {
	prefix := ""
	title := name
	if rel != "." {
		prefix = rel + "/"
		title = name + "/" + rel
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", mdEscape(title))
	b.WriteString("Shared folder (RepoView). Each link below returns that file's raw contents.\n")
	b.WriteString("Fetch each one the same way you fetched this page")
	if bearer {
		b.WriteString(", including the Authorization header")
	}
	b.WriteString(".\n\n")
	if !acquireHeavy(w, r) {
		return
	}
	files := sc.files()
	releaseHeavy()
	n := 0
	for _, f := range files {
		if !strings.HasPrefix(f, prefix) {
			continue
		}
		if n == maxAgentListing {
			fmt.Fprintf(&b, "\n(Listing stops at %d files.)\n", maxAgentListing)
			break
		}
		n++
		size := ""
		if abs, err := sc.resolve(f); err == nil {
			if info, err := os.Stat(abs); err == nil {
				size = " (" + humanSize(info.Size()) + ")"
			}
		}
		fmt.Fprintf(&b, "- [%s](%s)%s\n", mdEscape(strings.TrimPrefix(f, prefix)), absURL(r, base+"/"+escapeURLPath(f)), size)
	}
	if n == 0 {
		b.WriteString("(This folder has no files.)\n")
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	fmt.Fprint(w, b.String())
}

func mdEscape(s string) string {
	// File names are untrusted and the listing is presented as RepoView's
	// own text: a name with line breaks could add lines that read like the
	// server's instructions (prompt injection). Line breaks, other control
	// characters and bidi overrides become U+FFFD.
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' ||
			(r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') || r == '\u200e' || r == '\u200f' {
			return '\ufffd'
		}
		return r
	}, s)
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "*", `\*`, "_", `\_`, "`", "\\`").Replace(s)
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// robotsTxt lets fetchers that check robots.txt before following a user's
// link reach share links; nothing else is for robots.
const robotsTxt = "User-agent: *\nAllow: /s/\nDisallow: /\n"

func handleRobots(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, robotsTxt)
}
