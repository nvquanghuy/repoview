package main

import (
	"bytes"
	"regexp"

	"github.com/microcosm-cc/bluemonday"
)

// Obsidian notes may contain raw HTML, and the SPA inserts rendered notes
// into its own page, so anything that can run script there runs with the
// viewer's session. A folder counts as a vault as soon as it has an
// .obsidian folder, which any cloned repository can ship, so notes are never
// trusted: their HTML is reduced to an allowlist of document markup.
//
// Left out on purpose:
//   - scripts, event handlers, forms, <style>, <svg>, <object>, <embed>
//   - classes other than the renderer's own (a note could borrow the app's
//     dialog classes) and CSS that positions or loads things
//   - iframes other than video embeds
var noteHTMLPolicy = newNoteHTMLPolicy()

// sanitizeNoteHTML reduces a rendered note to safe markup. bluemonday drops
// href="#" (an empty URL once parsed), which wiki links carry until the
// frontend resolves them, so it is put back. "<" is escaped everywhere but in
// real tags, so the replacement can't hit text or attribute values.
func sanitizeNoteHTML(b []byte) []byte {
	return bytes.ReplaceAll(noteHTMLPolicy.SanitizeBytes(b),
		[]byte(`<a class="wiki-link" data-wiki-target=`),
		[]byte(`<a class="wiki-link" href="#" data-wiki-target=`))
}

func newNoteHTMLPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.RequireNoFollowOnLinks(false)

	// Links. Schemes that open an app the reader may keep notes with; other
	// custom schemes and javascript:/vbscript: lose the link. data: is
	// allowed by bluemonday for base64 pictures only.
	p.AllowURLSchemes("http", "https", "mailto", "tel", "obsidian", "zotero")
	p.AllowDataURIImages()

	// Ids are prefixed by the SPA (isolateContentIds); they only need to be
	// one token. Headings and footnotes link to them.
	token := regexp.MustCompile(`^\S+$`)
	p.AllowAttrs("id").Matching(token).Globally()
	p.AllowAttrs("name").Matching(token).OnElements("a")

	// What the renderer itself produces.
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^language-\S+$`)).OnElements("code")
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^wiki-link$`)).OnElements("a")
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^wiki-image$`)).OnElements("img")
	p.AllowAttrs("data-wiki-target", "data-wiki-heading").OnElements("a", "img")
	p.AllowAttrs("start").Matching(bluemonday.Integer).OnElements("ol")
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").OnElements("input")

	// Formatting people write by hand.
	p.AllowElements("kbd", "center", "header", "footer", "picture")
	p.AllowAttrs("color", "size", "face").Matching(regexp.MustCompile(`^[\w#+\-, ]+$`)).OnElements("font")
	p.AllowAttrs("align").Matching(regexp.MustCompile(`(?i)^(left|right|center|justify)$`)).
		OnElements("p", "div", "h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowStyles("color", "background-color", "text-align", "text-decoration",
		"font-size", "font-style", "font-weight", "width", "height", "max-width").Globally()

	// Media.
	size := regexp.MustCompile(`^\d+(px|%)?$`)
	p.AllowAttrs("src").OnElements("video", "audio", "source")
	p.AllowAttrs("controls", "loop", "muted").OnElements("video", "audio")
	p.AllowAttrs("width", "height").Matching(size).OnElements("video", "iframe")
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^(video|audio)/[\w.+-]+$`)).OnElements("source")
	p.AllowAttrs("src").Matching(regexp.MustCompile(
		`^https://(www\.youtube\.com/embed/|www\.youtube-nocookie\.com/embed/|player\.vimeo\.com/video/)`)).OnElements("iframe")
	p.AllowAttrs("allowfullscreen").OnElements("iframe")
	p.RequireSandboxOnIFrame(bluemonday.SandboxAllowScripts, bluemonday.SandboxAllowSameOrigin,
		bluemonday.SandboxAllowPresentation, bluemonday.SandboxAllowPopups)
	return p
}
