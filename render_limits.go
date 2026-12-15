package main

// Bounds on rendering untrusted file contents. A planted file of 60-100 KB
// could make one /api/file request allocate gigabytes (pretty-printing
// deeply nested JSON, a GFM table with 10,000 columns) or burn minutes of
// CPU (chroma lexers and goldmark have inputs that are quadratic), and a
// share visitor could repeat it at will. So: inputs that blow up are shown
// as plain text, highlighting has a time budget, renders run in a few slots
// and their results are cached per file version, so repeating a request
// costs nothing.

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"os"
	"sync"
	"time"

	"github.com/alecthomas/chroma/v2"
)

const (
	// maxPrettyDepth: JSON/YAML nested deeper is shown as written.
	// MarshalIndent puts depth×2 spaces before every value, so 10,000 levels
	// turned a 100 KB file into gigabytes.
	maxPrettyDepth = 64
	// maxTableCells: a line with more pipes than this makes a markdown file
	// render as plain text (goldmark pads every row to the header's width).
	maxTableCells = 1000
	// highlightBudget: chroma stops here and the source is shown unhighlighted.
	highlightBudget = 2 * time.Second
	// maxHighlightRaw: the "Code" view of markdown/SVG/HTML is highlighted
	// only up to this size (it is computed for every view of such a file).
	maxHighlightRaw = 256 << 10
	// maxCSVRows rendered as a table; maxRawCSV: larger files don't also
	// send their raw text for the records view.
	maxCSVRows    = 10_000
	maxCSVColumns = 1000
	maxRawCSV     = 1 << 20
	// maxHighlightOutput: highlighted HTML is ~25 bytes per token, so a
	// punctuation-heavy file grows a lot; past this, plain text instead.
	maxHighlightOutput = 32 << 20
	// renderWait: how long a request waits for a render before showing
	// plain text (the render goes on and is cached for the next view).
	renderWait = 5 * time.Second
	// renderCacheBytes bounds the cache; results over maxCachedRender aren't kept.
	renderCacheBytes = 64 << 20
	maxCachedRender  = 16 << 20
)

// nestingDepth returns the deepest [ / { nesting outside quoted strings
// (JSON, and YAML flow collections), stopping early past limit.
func nestingDepth(data []byte, limit int) int {
	depth, deepest := 0, 0
	var quote byte
	for i := 0; i < len(data); i++ {
		c := data[i]
		if quote != 0 {
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '[', '{':
			depth++
			if depth > deepest {
				deepest = depth
				if deepest > limit {
					return deepest
				}
			}
		case ']', '}':
			if depth > 0 {
				depth--
			}
		}
	}
	return deepest
}

// prettyOK: re-indenting data can't blow up (shallow enough).
func prettyOK(data []byte) bool { return nestingDepth(data, maxPrettyDepth) <= maxPrettyDepth }

// prettyBounded keeps a pretty-printed result only if it isn't much larger
// than the input.
func prettyBounded(orig, pretty []byte) []byte {
	if len(pretty) > 2*len(orig)+64<<10 {
		return orig
	}
	return pretty
}

// hugeTable reports whether a markdown file has a line with more than
// maxTableCells pipes.
func hugeTable(data []byte) bool {
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		if bytes.Count(line, []byte{'|'}) > maxTableCells {
			return true
		}
	}
	return false
}

// capWriter fails once more than max bytes have been written.
type capWriter struct {
	w   io.Writer
	max int
	n   int
}

var errOutputCap = fmt.Errorf("output over the render cap")

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n+len(p) > c.max {
		return 0, errOutputCap
	}
	c.n += len(p)
	return c.w.Write(p)
}

func plainPre(w io.Writer, data []byte) {
	fmt.Fprintf(w, "<pre>%s</pre>", html.EscapeString(string(data)))
}

// budgetIterator ends the token stream once the deadline passes, and
// records that it did, so the caller can fall back to plain text.
func budgetIterator(it chroma.Iterator, deadline time.Time, expired *bool) chroma.Iterator {
	n := 0
	return func() chroma.Token {
		if *expired {
			return chroma.EOF
		}
		// Checking the clock every token is cheap next to lexing it.
		n++
		if n%64 == 0 && time.Now().After(deadline) {
			*expired = true
			return chroma.EOF
		}
		return it()
	}
}

// ── Render slots and cache ─────────────────────────────────

type renderResult struct {
	content string
	raw     string // highlighted source, for markdown/SVG/HTML
}

type renderEntry struct {
	done chan struct{}
	val  renderResult
	size int
	used time.Time
}

type renderCacheT struct {
	mu      sync.Mutex
	entries map[string]*renderEntry
	bytes   int
}

var (
	renderCache = &renderCacheT{entries: map[string]*renderEntry{}}
	renderSlots = make(chan struct{}, 2)
)

// renderKey identifies one version of a file's rendering.
func renderKey(path string, info os.FileInfo, kind string) string {
	return fmt.Sprintf("%s\x00%d\x00%d\x00%s\x00%v", path, info.Size(), info.ModTime().UnixNano(), kind, isObsidianVault)
}

// render returns fn's result for key, running it at most once per key at a
// time, in one of renderSlots, and caching it. If it takes longer than
// renderWait (or no slot frees up in that time) the request gets
// fallback() instead; a started render finishes in the background and is
// cached for the next request.
func (rc *renderCacheT) render(ctx context.Context, key string, fn func() renderResult, fallback func() renderResult) renderResult {
	rc.mu.Lock()
	e, ok := rc.entries[key]
	if ok {
		e.used = time.Now()
		rc.mu.Unlock()
		return waitRender(ctx, e, fallback)
	}
	rc.mu.Unlock()

	timer := time.NewTimer(renderWait)
	defer timer.Stop()
	select {
	case renderSlots <- struct{}{}:
	case <-timer.C:
		return fallback()
	case <-ctx.Done():
		return fallback()
	}

	rc.mu.Lock()
	if e, ok := rc.entries[key]; ok { // someone else started it meanwhile
		rc.mu.Unlock()
		<-renderSlots
		return waitRender(ctx, e, fallback)
	}
	e = &renderEntry{done: make(chan struct{}), used: time.Now()}
	rc.entries[key] = e
	rc.mu.Unlock()

	go func() {
		defer func() { <-renderSlots }()
		var val renderResult
		func() {
			defer func() {
				if recover() != nil {
					val = fallback()
				}
			}()
			val = fn()
		}()
		rc.store(key, e, val)
	}()
	return waitRender(ctx, e, fallback)
}

func waitRender(ctx context.Context, e *renderEntry, fallback func() renderResult) renderResult {
	timer := time.NewTimer(renderWait)
	defer timer.Stop()
	select {
	case <-e.done:
		return e.val
	case <-timer.C:
	case <-ctx.Done():
	}
	return fallback()
}

func (rc *renderCacheT) store(key string, e *renderEntry, val renderResult) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	e.val = val
	close(e.done)
	e.size = len(val.content) + len(val.raw)
	if e.size > maxCachedRender {
		delete(rc.entries, key) // served to the waiters, not kept
		return
	}
	rc.bytes += e.size
	for rc.bytes > renderCacheBytes {
		var oldestKey string
		var oldest *renderEntry
		for k, c := range rc.entries {
			if !isDone(c) {
				continue
			}
			if oldest == nil || c.used.Before(oldest.used) {
				oldestKey, oldest = k, c
			}
		}
		if oldest == nil {
			break
		}
		rc.bytes -= oldest.size
		delete(rc.entries, oldestKey)
	}
}

func isDone(e *renderEntry) bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}
