package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	searchMaxFileSize     = 2 << 20 // skip files larger than 2 MB
	searchDefaultLimit    = 50
	searchMaxLimit        = 200
	searchSnippetsPerFile = 3
	searchSnippetMaxRunes = 160
	searchMinQueryRunes   = 2
	// Every term is matched against every file, so a query of thousands of
	// terms costs thousands of scans; real queries have a handful.
	searchMaxTerms      = 32
	searchMaxQueryBytes = 1024
)

// SearchSnippet is one matching line within a file.
type SearchSnippet struct {
	Line int    `json:"line"` // 1-based line number
	Text string `json:"text"` // the line (possibly trimmed around the match)
}

// SearchResult is one file that matches every term in the query.
type SearchResult struct {
	Path      string          `json:"path"`
	NameMatch bool            `json:"nameMatch"` // all terms appear in the file name
	Count     int             `json:"count"`     // number of matching lines
	Snippets  []SearchSnippet `json:"snippets"`
}

// SearchResponse is the body of GET /api/search.
type SearchResponse struct {
	Query     string         `json:"query"`
	Terms     []string       `json:"terms"`
	Results   []SearchResult `json:"results"`
	Total     int            `json:"total"`     // matching files before the limit
	Truncated bool           `json:"truncated"` // Total > len(Results)
}

// parseSearchQuery splits a query into lower-cased terms. Double-quoted
// phrases are kept together ("weekly review" matches that exact phrase).
// At most searchMaxTerms terms from the first searchMaxQueryBytes bytes.
func parseSearchQuery(q string) []string {
	if len(q) > searchMaxQueryBytes {
		q = strings.ToValidUTF8(q[:searchMaxQueryBytes], "")
	}
	var terms []string
	seen := map[string]bool{}
	add := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" && !seen[t] && len(terms) < searchMaxTerms {
			seen[t] = true
			terms = append(terms, t)
		}
	}
	for {
		start := strings.IndexByte(q, '"')
		if start < 0 {
			break
		}
		end := strings.IndexByte(q[start+1:], '"')
		if end < 0 {
			break
		}
		for _, f := range strings.Fields(q[:start]) {
			add(f)
		}
		add(q[start+1 : start+1+end])
		q = q[start+1+end+1:]
	}
	for _, f := range strings.Fields(strings.ReplaceAll(q, `"`, " ")) {
		add(f)
	}
	return terms
}

// handleSearch performs a case-insensitive full-text search over text files.
// Every term must appear somewhere in the file's contents or path.
func handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit := searchDefaultLimit
	if l, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && l > 0 {
		limit = min(l, searchMaxLimit)
	}

	if !acquireHeavy(w, r) {
		return
	}
	defer releaseHeavy()

	resp := SearchResponse{Query: q, Terms: parseSearchQuery(q), Results: []SearchResult{}}
	if utf8.RuneCountInString(strings.Join(resp.Terms, "")) >= searchMinQueryRunes {
		results := searchFilesIn(r.Context(), scopeOf(r), resp.Terms)
		resp.Total = len(results)
		if len(results) > limit {
			results = results[:limit]
			resp.Truncated = true
		}
		if results != nil {
			resp.Results = results
		}
	}
	if resp.Terms == nil {
		resp.Terms = []string{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// searchFilesIn searches every file visible in the scope.
func searchFilesIn(ctx context.Context, sc scope, terms []string) []SearchResult {
	if len(terms) == 0 {
		return nil
	}
	return searchFilesUnder(ctx, sc.root, sc.files(), terms)
}

// searchFilesUnder scans files in parallel and returns ranked matches:
// file-name matches first, then by number of matching lines, then by path.
func searchFilesUnder(ctx context.Context, root string, files []string, terms []string) []SearchResult {
	if len(terms) == 0 {
		return nil
	}
	q := newSearchTerms(terms)

	results := parallelMap(ctx, files, func(rel string) (SearchResult, bool) {
		return searchFile(root, rel, q)
	})

	sort.Slice(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.NameMatch != b.NameMatch {
			return a.NameMatch
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Path < b.Path
	})
	return results
}

// searchTerms is a parsed query prepared once for a whole scan.
type searchTerms struct {
	terms  []string // lower-cased
	bterms [][]byte
	// ascii: every term is plain ASCII, so files only need A-Z lowered
	// (asciiLower), which keeps byte offsets identical to the original.
	ascii bool
}

func newSearchTerms(terms []string) *searchTerms {
	q := &searchTerms{terms: terms, ascii: true}
	for _, t := range terms {
		q.bterms = append(q.bterms, []byte(t))
		for i := 0; i < len(t); i++ {
			if t[i] >= utf8.RuneSelf {
				q.ascii = false
			}
		}
	}
	return q
}

// searchBufPool holds read buffers so a scan doesn't allocate (and grow)
// one per file. Buffers above searchPoolMaxBytes are dropped instead of
// kept, bounding what idle pools hold to workers x that size.
var searchBufPool = sync.Pool{New: func() any { return new([]byte) }}

const searchPoolMaxBytes = 512 << 10

// asciiLower appends src to dst with A-Z lower-cased. Unlike bytes.ToLower
// it never changes lengths (offsets map 1:1 onto src) and stays fast on
// text with a few non-ASCII characters, where bytes.ToLower goes rune by
// rune through the whole file.
func asciiLower(dst, src []byte) []byte {
	start := len(dst)
	dst = append(dst, src...)
	for i := start; i < len(dst); i++ {
		if c := dst[i]; 'A' <= c && c <= 'Z' {
			dst[i] = c + ('a' - 'A')
		}
	}
	return dst
}

// searchFile checks a single file. ok is false when the file doesn't match,
// can't be read, is too large, or looks binary.
func searchFile(root, rel string, q *searchTerms) (res SearchResult, ok bool) {
	abs := filepath.Join(root, filepath.FromSlash(rel))
	f, info, err := openRegular(abs)
	if err != nil {
		return res, false
	}
	defer f.Close()
	if info.Size() > searchMaxFileSize {
		return res, false
	}
	size := int(info.Size())

	// Sniff the start before allocating for the rest: binaries are dropped
	// after 512 bytes.
	var head [512]byte
	n, _ := io.ReadFull(f, head[:min(len(head), size)])
	if isBinaryContent(head[:n]) {
		return res, false
	}

	// One buffer holds the file and, for ASCII queries, its lowered copy.
	need := size
	if q.ascii {
		need *= 2
	}
	bp := searchBufPool.Get().(*[]byte)
	if cap(*bp) < need {
		*bp = make([]byte, 0, need)
	}
	defer func() {
		if cap(*bp) <= searchPoolMaxBytes {
			searchBufPool.Put(bp)
		}
	}()
	// A file that grew since it was opened is cut at its old size.
	data := (*bp)[:size]
	copy(data, head[:n])
	if n == len(head) {
		m, _ := io.ReadFull(f, data[n:])
		n += m
	}
	data = data[:n]

	var lower []byte
	if q.ascii {
		lower = asciiLower((*bp)[size:size], data)
	} else {
		lower = bytes.ToLower(data)
	}

	lowerPath := strings.ToLower(rel)
	lowerName := path.Base(lowerPath)
	nameMatch := true
	for i, t := range q.terms {
		if !strings.Contains(lowerPath, t) && !bytes.Contains(lower, q.bterms[i]) {
			return res, false
		}
		if !strings.Contains(lowerName, t) {
			nameMatch = false
		}
	}

	res = SearchResult{Path: rel, NameMatch: nameMatch, Snippets: []SearchSnippet{}}
	addLine := func(lineNo int, line []byte, at int) {
		res.Count++
		if len(res.Snippets) < searchSnippetsPerFile {
			text := strings.TrimRight(string(line), "\r")
			res.Snippets = append(res.Snippets, SearchSnippet{Line: lineNo, Text: snippetAround(text, at)})
		}
	}

	if q.ascii {
		// lower and data share offsets: find lines in lower, show data.
		lineNo := 0
		for off := 0; off < len(lower); {
			lineNo++
			end := bytes.IndexByte(lower[off:], '\n')
			if end < 0 {
				end = len(lower)
			} else {
				end += off
			}
			if at := firstIndex(lower[off:end], q.bterms); at >= 0 {
				addLine(lineNo, data[off:end], at)
			}
			off = end + 1
		}
		return res, true
	}

	// Unicode lowering can change lengths, so each line is lowered on its
	// own; a match offset only carries over when the length didn't change.
	lineNo := 0
	for len(data) > 0 {
		lineNo++
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		lowerLine := bytes.ToLower(line)
		at := firstIndex(lowerLine, q.bterms)
		if at < 0 {
			continue
		}
		if len(lowerLine) != len(line) {
			at = 0
		}
		addLine(lineNo, line, at)
	}
	return res, true
}

// firstIndex returns the earliest offset in s of any of terms, or -1.
func firstIndex(s []byte, terms [][]byte) int {
	at := -1
	for _, t := range terms {
		if i := bytes.Index(s, t); i >= 0 && (at < 0 || i < at) {
			at = i
		}
	}
	return at
}

// snippetAround trims a long line to searchSnippetMaxRunes, keeping the match
// at byte offset `at` visible with some leading context.
func snippetAround(line string, at int) string {
	trimmed := strings.TrimLeft(line, " \t")
	at -= len(line) - len(trimmed)
	line = strings.TrimRight(trimmed, " \t")
	runes := []rune(line)
	if len(runes) <= searchSnippetMaxRunes {
		return line
	}
	at = min(max(at, 0), len(line))
	for at > 0 && !utf8.RuneStart(line[at]) {
		at--
	}
	runeAt := utf8.RuneCountInString(line[:at])
	start := max(runeAt-40, 0)
	end := min(start+searchSnippetMaxRunes, len(runes))
	start = max(end-searchSnippetMaxRunes, 0)
	out := string(runes[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(runes) {
		out += "…"
	}
	return out
}

// parallelMap applies fn to every item using one worker per CPU and returns
// the results for which fn reported ok, in no particular order. It stops
// handing out work once ctx is cancelled (e.g. the client disconnected).
func parallelMap[T any](ctx context.Context, items []string, fn func(string) (T, bool)) []T {
	jobs := make(chan string)
	var mu sync.Mutex
	var out []T
	var wg sync.WaitGroup

	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if v, ok := fn(item); ok {
					mu.Lock()
					out = append(out, v)
					mu.Unlock()
				}
			}
		}()
	}

feed:
	for _, item := range items {
		select {
		case jobs <- item:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	return out
}

// heavySlots bounds concurrent whole-tree scans (search, backlinks), which
// read up to every file; each already fans out across CPUs.
var heavySlots = make(chan struct{}, 4)

// acquireHeavy waits for a slot; if the client goes away first it answers
// 503 and returns false.
func acquireHeavy(w http.ResponseWriter, r *http.Request) bool {
	select {
	case heavySlots <- struct{}{}:
		return true
	case <-r.Context().Done():
		http.Error(w, "busy, try again", http.StatusServiceUnavailable)
		return false
	}
}

func releaseHeavy() { <-heavySlots }
