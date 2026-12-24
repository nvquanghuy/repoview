package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// writeVault creates a temporary notes folder (not a git repo, so listFiles
// walks it) and points rootDir at it.
func writeVault(t *testing.T, files map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setRoot(t, dir)
}

func doSearch(t *testing.T, srv string, q string, extra string) SearchResponse {
	t.Helper()
	resp, err := http.Get(srv + "/api/search?q=" + url.QueryEscape(q) + extra)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q", ct)
	}
	var out SearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func resultPaths(r SearchResponse) []string {
	var paths []string
	for _, res := range r.Results {
		paths = append(paths, res.Path)
	}
	return paths
}

func TestParseSearchQuery(t *testing.T) {
	cases := map[string][]string{
		"":                         nil,
		"   ":                      nil,
		"Hello":                    {"hello"},
		"foo  BAR foo":             {"foo", "bar"},
		`"weekly review" tasks`:    {"weekly review", "tasks"},
		`a "b c" d "e f"`:          {"a", "b c", "d", "e f"},
		`unterminated "quote here`: {"unterminated", "quote", "here"},
		`"  spaced  " ""`:          {"spaced"},
	}
	for in, want := range cases {
		if got := parseSearchQuery(in); !reflect.DeepEqual(got, want) {
			t.Errorf("parseSearchQuery(%q) = %#v, want %#v", in, got, want)
		}
	}
}

func TestSearch_AllTermsMustMatch(t *testing.T) {
	writeVault(t, map[string]string{
		"a.md":           "# Groceries\napples and bananas\n",
		"b.md":           "only apples here\n",
		"sub/c.md":       "Bananas.\n\nAPPLES too\n",
		".obsidian/x.md": "apples bananas in a hidden dir\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "apples bananas", "")
	paths := resultPaths(got)
	want := []string{"sub/c.md", "a.md"} // c.md has 2 matching lines, a.md has 1
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if got.Total != 2 || got.Truncated {
		t.Errorf("total=%d truncated=%v", got.Total, got.Truncated)
	}
	if !reflect.DeepEqual(got.Terms, []string{"apples", "bananas"}) {
		t.Errorf("terms = %v", got.Terms)
	}
}

func TestSearch_SnippetsAndLineNumbers(t *testing.T) {
	writeVault(t, map[string]string{
		"note.md": "line one\n    indented Needle here\nnothing\nneedle again\r\nthird needle\nfourth needle\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "needle", "")
	if len(got.Results) != 1 {
		t.Fatalf("results = %v", resultPaths(got))
	}
	r := got.Results[0]
	if r.Count != 4 {
		t.Errorf("count = %d, want 4", r.Count)
	}
	want := []SearchSnippet{
		{Line: 2, Text: "indented Needle here"},
		{Line: 4, Text: "needle again"},
		{Line: 5, Text: "third needle"},
	}
	if !reflect.DeepEqual(r.Snippets, want) {
		t.Errorf("snippets = %#v", r.Snippets)
	}
}

func TestSearch_PhraseAndFileNameRanking(t *testing.T) {
	writeVault(t, map[string]string{
		"journal/weekly review.md": "nothing relevant inside\n",
		"notes.md":                 "My weekly review checklist\nweekly review again\n",
		"other.md":                 "weekly stuff and a review\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, `"weekly review"`, "")
	paths := resultPaths(got)
	want := []string{"journal/weekly review.md", "notes.md"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
	if !got.Results[0].NameMatch || got.Results[1].NameMatch {
		t.Errorf("nameMatch flags wrong: %+v", got.Results)
	}

	// Without quotes, other.md matches too (both words, not adjacent).
	if n := len(doSearch(t, srv.URL, "weekly review", "").Results); n != 3 {
		t.Errorf("unquoted: %d results, want 3", n)
	}
}

func TestSearch_MatchesFolderInPath(t *testing.T) {
	writeVault(t, map[string]string{
		"projects/alpha.md": "kickoff notes\n",
		"misc.md":           "kickoff notes\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "projects kickoff", "")
	if paths := resultPaths(got); !reflect.DeepEqual(paths, []string{"projects/alpha.md"}) {
		t.Fatalf("paths = %v", paths)
	}
}

func TestSearch_SkipsBinaryAndLargeFiles(t *testing.T) {
	big := strings.Repeat("filler line\n", searchMaxFileSize/12+10) + "zebra\n"
	writeVault(t, map[string]string{
		"bin.dat":  "\x00\x01\x02zebra\x00\x00",
		"big.txt":  big,
		"small.md": "a zebra\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	if paths := resultPaths(doSearch(t, srv.URL, "zebra", "")); !reflect.DeepEqual(paths, []string{"small.md"}) {
		t.Fatalf("paths = %v", paths)
	}
}

func TestSearch_ShortEmptyOrUnmatchedQueryReturnsEmptyArrays(t *testing.T) {
	writeVault(t, map[string]string{"a.md": "a b c\n"})
	srv := newTestServer(t)
	defer srv.Close()

	for _, q := range []string{"", "  ", "a", "nomatchanywhere"} {
		got := doSearch(t, srv.URL, q, "")
		if len(got.Results) != 0 || got.Results == nil || got.Terms == nil {
			t.Errorf("q=%q: want empty non-null arrays, got %+v", q, got)
		}
	}
}

func TestSearch_Limit(t *testing.T) {
	files := map[string]string{}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		files[n+".md"] = "common word\n"
	}
	writeVault(t, files)
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "common", "&limit=2")
	if !reflect.DeepEqual(resultPaths(got), []string{"a.md", "b.md"}) || got.Total != 5 || !got.Truncated {
		t.Errorf("got %+v", got)
	}
}

func TestSearch_GitRepoUsesTrackedFiles(t *testing.T) {
	setRoot(t, "testdata")
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "hello world", "")
	found := false
	for _, r := range got.Results {
		if r.Path == "hello.md" {
			found = true
		}
	}
	if !found {
		t.Errorf("hello.md not found in %v", resultPaths(got))
	}
}

func TestSearch_CancelledContextStopsEarly(t *testing.T) {
	writeVault(t, map[string]string{"a.md": "term\n", "b.md": "term\n"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Must return promptly (not deadlock) and never return more than exist.
	if res := searchFilesIn(ctx, scope{root: rootDir}, []string{"term"}); len(res) > 2 {
		t.Errorf("unexpected results %v", res)
	}
}

func TestSnippetAround(t *testing.T) {
	long := strings.Repeat("x", 300) + "TARGET" + strings.Repeat("y", 300)
	got := snippetAround(long, 300)
	if !strings.Contains(got, "TARGET") {
		t.Errorf("snippet lost the match: %q", got)
	}
	if !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
		t.Errorf("expected ellipses on both ends: %q", got)
	}
	if n := len([]rune(got)); n > searchSnippetMaxRunes+2 {
		t.Errorf("snippet too long: %d runes", n)
	}

	// Leading indentation is trimmed and the offset adjusted with it.
	indented := "\t\t" + strings.Repeat("é", 300) + "MATCH" + strings.Repeat("é", 50)
	if got := snippetAround(indented, len("\t\t"+strings.Repeat("é", 300))); !strings.Contains(got, "MATCH") {
		t.Errorf("multibyte/indented snippet lost the match: %q", got)
	}

	if got := snippetAround("  short line  ", 2); got != "short line" {
		t.Errorf("short line = %q", got)
	}
}

func TestListFilesGitNonASCII(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	names := []string{"Tử vi/phong thủy.md", "plain.md"}
	for _, n := range names {
		p := filepath.Join(dir, filepath.FromSlash(n))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o644)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	setRoot(t, dir)
	got := listFilesIn(rootDir)
	want := map[string]bool{"Tử vi/phong thủy.md": true, "plain.md": true}
	if len(got) != 2 || !want[got[0]] || !want[got[1]] {
		t.Fatalf("listFilesIn() = %q, want unquoted UTF-8 paths %v", got, names)
	}
}

// ASCII queries lower only A-Z, so matches are case-insensitive in notes
// with non-ASCII text, and snippets of long lines stay centred on the match.
func TestSearch_ASCIIQueryInNonASCIINote(t *testing.T) {
	long := strings.Repeat("Tử vi “quote” ", 30) + "the KUBERNETES cluster" + strings.Repeat(" tail", 40)
	writeVault(t, map[string]string{
		"vn.md": "Đây là ghi chú\nUses Kubernetes here\n" + long + "\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "kubernetes", "")
	if len(got.Results) != 1 {
		t.Fatalf("results = %+v", got.Results)
	}
	r := got.Results[0]
	if r.Count != 2 || len(r.Snippets) != 2 || r.Snippets[0].Line != 2 || r.Snippets[1].Line != 3 {
		t.Fatalf("result = %+v", r)
	}
	if s := r.Snippets[1].Text; !strings.Contains(s, "KUBERNETES") || !strings.HasPrefix(s, "…") {
		t.Errorf("long-line snippet not centred on the match: %q", s)
	}
}

// A query with non-ASCII terms is matched with Unicode case folding.
func TestSearch_NonASCIIQuery(t *testing.T) {
	writeVault(t, map[string]string{
		"a.md": "line one\nTỬ VI hôm nay\n",
		"b.md": "tu vi\n",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "tử", "")
	if paths := resultPaths(got); !reflect.DeepEqual(paths, []string{"a.md"}) {
		t.Fatalf("paths = %v", paths)
	}
	if s := got.Results[0].Snippets; len(s) != 1 || s[0].Line != 2 || s[0].Text != "TỬ VI hôm nay" {
		t.Errorf("snippets = %+v", s)
	}
}

// Files are read in two steps (a 512-byte sniff, then the rest); matches
// on either side of that boundary, and in files of exactly that size, count.
func TestSearch_SniffBoundary(t *testing.T) {
	pad := func(n int) string { return strings.Repeat("a", n-1) + "\n" }
	writeVault(t, map[string]string{
		"exact.md":  pad(512-len("zebra\n")) + "zebra\n",
		"after.md":  pad(512) + "zebra\n",
		"across.md": strings.Repeat("a", 509) + "zebra\n",
		"short.md":  "zebra",
	})
	srv := newTestServer(t)
	defer srv.Close()

	got := doSearch(t, srv.URL, "zebra", "")
	if paths := resultPaths(got); !reflect.DeepEqual(paths, []string{"across.md", "after.md", "exact.md", "short.md"}) {
		t.Fatalf("paths = %v", paths)
	}
}

// Read buffers are reused across files: a small file must never match on
// what a larger file left in the buffer.
func TestSearch_ReusedBufferHoldsNoStaleData(t *testing.T) {
	writeVault(t, map[string]string{
		"big.md":   strings.Repeat("x", 4000) + " leftover\n",
		"small.md": "tiny\n",
	})
	files := []string{"big.md", "small.md", "big.md", "small.md"}
	for i := 0; i < 20; i++ {
		res := searchFilesUnder(context.Background(), rootDir, files, []string{"leftover"})
		for _, r := range res {
			if r.Path == "small.md" {
				t.Fatalf("small.md matched stale buffer contents: %+v", r)
			}
		}
	}
}

func TestAsciiLower(t *testing.T) {
	src := []byte("Hello ÀB Tử @[`{Z")
	got := asciiLower(nil, src)
	if string(got) != "hello Àb tử @[`{z" || len(got) != len(src) {
		t.Errorf("asciiLower = %q", got)
	}
	if string(src) != "Hello ÀB Tử @[`{Z" {
		t.Errorf("source changed: %q", src)
	}
}

// The owner's file list is reused for fileListTTL, handed out as copies,
// and made fresh again by invalidateFileLists.
func TestCachedListFiles(t *testing.T) {
	writeVault(t, map[string]string{"a.md": "a"})
	first := cachedListFiles(rootDir)
	if !reflect.DeepEqual(first, []string{"a.md"}) {
		t.Fatalf("first = %v", first)
	}
	first[0] = "mutated"

	if err := os.WriteFile(filepath.Join(rootDir, "b.md"), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cachedListFiles(rootDir); !reflect.DeepEqual(got, []string{"a.md"}) {
		t.Errorf("within TTL: got %v, want the cached, unmutated list", got)
	}
	invalidateFileLists()
	if got := cachedListFiles(rootDir); !reflect.DeepEqual(got, []string{"a.md", "b.md"}) {
		t.Errorf("after invalidate: got %v", got)
	}

	old := fileListTTL
	fileListTTL = 0
	defer func() { fileListTTL = old }()
	if err := os.WriteFile(filepath.Join(rootDir, "c.md"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cachedListFiles(rootDir); len(got) != 3 {
		t.Errorf("after TTL: got %v", got)
	}
}

// A file created in a watched folder ends the cached list early.
func TestWatchLoopInvalidatesFileLists(t *testing.T) {
	dir := t.TempDir()
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.Add(dir); err != nil {
		t.Fatal(err)
	}
	go watchLoop(w, newHub())

	before := fileListGen.Load()
	if err := os.WriteFile(filepath.Join(dir, "new.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for fileListGen.Load() == before {
		if time.Now().After(deadline) {
			t.Fatal("file list generation not bumped by a Create event")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
