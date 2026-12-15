package main

// Regressions for the file-content scan: small planted files that made
// rendering allocate gigabytes or burn minutes of CPU. Each test states the
// bound it protects.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func contentServer(t *testing.T, files map[string]string) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rootDir = dir
	srv := httptest.NewServer(newServer(serverConfig{root: dir}).handler())
	t.Cleanup(srv.Close)
	return srv
}

// getBounded fetches p and fails if it takes longer than d or returns more
// than max bytes.
func getBounded(t *testing.T, srv *httptest.Server, p string, d time.Duration, max int64) []byte {
	t.Helper()
	client := &http.Client{Timeout: d}
	start := time.Now()
	resp, err := client.Get(srv.URL + p)
	if err != nil {
		t.Fatalf("%s: %v after %s", p, err, time.Since(start))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if int64(len(body)) > max {
		t.Fatalf("%s: response over %d bytes", p, max)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %s", p, resp.StatusCode, body)
	}
	return body
}

func TestNestingDepth(t *testing.T) {
	for in, want := range map[string]int{
		`{}`:                1,
		`[[1],[2,[3]]]`:     3,
		`"[[[["`:            0,
		`{"a":"\"[[["}`:     1,
		`a: [x, {b: '[['}]`: 2,
	} {
		if got := nestingDepth([]byte(in), 100); got != want {
			t.Errorf("nestingDepth(%s) = %d, want %d", in, got, want)
		}
	}
}

// Deeply nested JSON/YAML/JSONL is shown as written, not re-indented into
// gigabytes (depth×2 spaces before every value).
func TestPrettyPrint_DeepNestingNotExpanded(t *testing.T) {
	deep := strings.Repeat("[", 9999) + strings.Repeat("1,", 20000) + "1" + strings.Repeat("]", 9999)
	flow := strings.Repeat("{a: ", 5000) + "1" + strings.Repeat("}", 5000)
	srv := contentServer(t, map[string]string{
		"deep.json":  deep,
		"deep.jsonl": deep + "\n" + deep + "\n",
		"deep.yaml":  flow,
		"ok.json":    `{"a":[1,2]}`,
	})
	// Unbounded, these were hundreds of MB to GBs; highlighting markup alone
	// stays within tens of MB.
	getBounded(t, srv, "/api/file?path=deep.json", 20*time.Second, 40<<20)
	getBounded(t, srv, "/api/jsonl?path=deep.jsonl", 20*time.Second, 2<<20)
	getBounded(t, srv, "/api/file?path=deep.yaml", 20*time.Second, 40<<20)
	// Ordinary JSON is still pretty-printed.
	if got := string(prettyPrint([]byte(`{"a":[1,2]}`), ".json")); !strings.Contains(got, "\n  \"a\"") {
		t.Errorf("shallow JSON not pretty-printed: %q", got)
	}
}

// A markdown table header with 10,000 cells (each row padded to it by
// GFM) is shown as plain text.
func TestMarkdown_TableBombIsPlainText(t *testing.T) {
	bomb := strings.Repeat("|a", 10000) + "|\n" + strings.Repeat("|-", 10000) + "|\n" + strings.Repeat("a\n", 10000)
	srv := contentServer(t, map[string]string{"bomb.md": bomb, "table.md": "|a|b|\n|-|-|\n|1|2|\n"})
	body := getBounded(t, srv, "/api/file?path=bomb.md", 20*time.Second, 40<<20)
	var resp FileResponse
	json.Unmarshal(body, &resp)
	if !strings.HasPrefix(resp.Content, "<pre>") {
		t.Errorf("table bomb not shown as plain text: %.80q", resp.Content)
	}
	json.Unmarshal(getBounded(t, srv, "/api/file?path=table.md", 10*time.Second, 1<<20), &resp)
	if !strings.Contains(resp.Content, "<table>") {
		t.Errorf("ordinary table lost: %q", resp.Content)
	}
}

// Highlighting has a time budget: a file that makes a lexer quadratic
// (Ruby's =begin, ~44 s unbounded) comes back as plain text in seconds.
func TestHighlight_TimeBudget(t *testing.T) {
	rb := strings.Repeat("=begin\n", 20000)
	srv := contentServer(t, map[string]string{"slow.rb": rb})
	start := time.Now()
	body := getBounded(t, srv, "/api/file?path=slow.rb", renderWait+5*time.Second, 10<<20)
	if d := time.Since(start); d > renderWait+3*time.Second {
		t.Fatalf("took %s", d)
	}
	var resp FileResponse
	json.Unmarshal(body, &resp)
	if !strings.Contains(resp.Content, "=begin") {
		t.Fatalf("source missing from the fallback")
	}
}

// Large CSVs render at most maxCSVRows rows and don't also send their raw text.
func TestCSV_RowsCapped(t *testing.T) {
	big := "h\n" + strings.Repeat("a\n", 600_000) // 1.2 MB
	wide := strings.Repeat("a,", 1_000_000) + "a\n"
	srv := contentServer(t, map[string]string{"big.csv": big, "small.csv": "h\n1\n", "wide.csv": wide})
	var w FileResponse
	json.Unmarshal(getBounded(t, srv, "/api/file?path=wide.csv", 20*time.Second, 8<<20), &w)
	if !strings.HasPrefix(w.Content, "<pre>") {
		t.Errorf("a million columns not shown as text: %.60q", w.Content)
	}
	var resp FileResponse
	json.Unmarshal(getBounded(t, srv, "/api/file?path=big.csv", 20*time.Second, 8<<20), &resp)
	if n := strings.Count(resp.Content, "<tr>"); n != maxCSVRows+1 || !strings.Contains(resp.Content, "csv-truncated") {
		t.Errorf("%d rows rendered, want %d plus a notice", n, maxCSVRows+1)
	}
	if resp.RawCSV != "" {
		t.Error("raw CSV sent for a large file")
	}
	json.Unmarshal(getBounded(t, srv, "/api/file?path=small.csv", 5*time.Second, 1<<20), &resp)
	if resp.RawCSV == "" {
		t.Error("raw CSV missing for a small file")
	}
}

// A file's rendering is computed once per version and cached.
func TestRender_CachedPerVersion(t *testing.T) {
	srv := contentServer(t, map[string]string{"a.md": "# one\n"})
	var r1, r2 FileResponse
	json.Unmarshal(getBounded(t, srv, "/api/file?path=a.md", 5*time.Second, 1<<20), &r1)
	calls := 0
	key := ""
	renderCache.mu.Lock()
	for k := range renderCache.entries {
		if strings.HasPrefix(k, filepath.Join(rootDir, "a.md")+"\x00") {
			key = k
		}
	}
	renderCache.mu.Unlock()
	if key == "" {
		t.Fatal("rendering not cached")
	}
	renderCache.render(t.Context(), key, func() renderResult { calls++; return renderResult{} }, func() renderResult { return renderResult{} })
	if calls != 0 {
		t.Fatal("cached rendering was computed again")
	}
	// A new version renders anew.
	time.Sleep(10 * time.Millisecond)
	os.WriteFile(filepath.Join(rootDir, "a.md"), []byte("# two\n"), 0o644)
	json.Unmarshal(getBounded(t, srv, "/api/file?path=a.md", 5*time.Second, 1<<20), &r2)
	if !strings.Contains(r2.Content, "two") {
		t.Fatalf("stale rendering: %q", r2.Content)
	}
}

// Resolving the same wiki link again is answered from the memo, with the
// same result.
func TestWikiResolver_Memo(t *testing.T) {
	r := newWikiResolver([]string{"x/a.md", "y/a.md", "a.md"})
	for i := 0; i < 3; i++ {
		if got := r.resolve("a", "y"); got != "a.md" {
			t.Fatalf("resolve = %q", got)
		}
		if got := r.resolve("a", "x"); got != "a.md" {
			t.Fatalf("resolve = %q", got)
		}
	}
	if len(r.memo) != 2 {
		t.Fatalf("memo has %d entries", len(r.memo))
	}
}
