package main

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/fsnotify/fsnotify"
	"github.com/gorilla/websocket"
	"github.com/pkg/browser"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"gopkg.in/yaml.v3"
)

//go:embed static/index.html static/icons/*.png
var staticFiles embed.FS

var version = "dev"

var rootDir string

var isObsidianVault bool

// Editor configuration for the edit button feature.
var editorCommands = map[string]struct {
	Name    string
	Command string
}{
	"vscode":  {"VS Code", "code"},
	"cursor":  {"Cursor", "cursor"},
	"sublime": {"Sublime Text", "subl"},
	"zed":     {"Zed", "zed"},
}

var editorSetupURLs = map[string]string{
	"vscode":  "https://code.visualstudio.com/docs/editor/command-line",
	"cursor":  "https://cursor.com/docs/cli/installation",
	"sublime": "https://www.sublimetext.com/docs/command_line.html",
	"zed":     "https://zed.dev/features#cli",
}

// TreeEntry represents a single item in the file tree.
type TreeEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	Extension string `json:"extension,omitempty"`
	Size      int64  `json:"size"`
	ModTime   int64  `json:"modTime"`
	// Thumb: the grid view can ask /api/thumb for this file.
	Thumb bool `json:"thumb,omitempty"`
	// PreviewURL: HTML files, where the grid view's live preview loads from.
	PreviewURL string `json:"previewURL,omitempty"`
}

func main() {
	// Handle subcommands before flag parsing
	if len(os.Args) > 1 && os.Args[1] == "update" {
		runUpdate(os.Args[2:])
		return
	}

	host := flag.String("host", "127.0.0.1", "host/IP to bind to")
	port := flag.Int("port", 7777, "port to serve on")
	noBrowser := flag.Bool("no-browser", false, "don't open browser on startup")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.StringVar(&clientIPHeader, "client-ip-header", clientIPHeader, "header a proxy on this machine puts the visitor's address in; empty to use the connection's address (set it empty behind tailscale serve or a proxy that doesn't overwrite Cf-Connecting-IP)")
	allowedHosts := flag.String("allowed-hosts", "", "comma-separated extra host names to answer to without a password (\".example.com\" allows subdomains)")
	flag.Parse()

	// Check if port was explicitly set by the user
	portExplicitlySet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portExplicitlySet = true
		}
	})

	if *showVersion {
		fmt.Println("repoview v" + version)
		os.Exit(0)
	}

	// Check for updates in background (at most once per day)
	maybeCheckForUpdates()

	if flag.NArg() > 0 {
		rootDir = flag.Arg(0)
	} else {
		var err error
		rootDir, err = os.Getwd()
		if err != nil {
			log.Fatal(err)
		}
	}

	var err error
	rootDir, err = filepath.Abs(rootDir)
	if err != nil {
		log.Fatal(err)
	}

	// Check if this is an Obsidian vault
	if _, err := os.Stat(filepath.Join(rootDir, ".obsidian")); err == nil {
		isObsidianVault = true
		log.Println("Obsidian vault detected, enabling wiki links")
	}

	cfg, err := serverConfigFromEnv(rootDir)
	if err != nil {
		log.Fatal(err)
	}
	cfg.hosts = append(strings.Split(*allowedHosts, ","), *host)
	app := newServer(cfg)

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Fatal(err)
	}
	defer watcher.Close()
	app.watch(watcher)

	// Find an available port (auto-increment if default port is taken)
	actualPort := *port
	if !portExplicitlySet {
		actualPort = findAvailablePort(*host, *port, 100)
	}

	addr := fmt.Sprintf("%s:%d", *host, actualPort)
	url := fmt.Sprintf("http://localhost:%d", actualPort)
	fmt.Printf("RepoView v%s · %s\n→ http://%s\n", version, rootDir, addr)
	if app.authEnabled() {
		fmt.Println("Password login on; share links enabled")
	} else if !isLoopbackHost(*host) {
		fmt.Println("WARNING: listening beyond localhost without a password; set REPOVIEW_PASSWORD")
	}
	fmt.Print("\nPress Ctrl+C to stop\n")

	if !*noBrowser {
		_ = browser.OpenURL(url)
	}

	log.Fatal(newHTTPServer(addr, app.handler()).ListenAndServe())
}

// rawPrefix is the path-based route for raw file bytes: /_raw/<relative/path>.
// HTML previews load from it so relative URLs inside a page (img, link,
// script, CSS url(), <a href>) resolve against the file's own folder. The
// leading underscore keeps it from shadowing a real top-level "raw/" folder,
// whose files are reachable at the SPA's clean URL /raw/<file>.
const rawPrefix = "/_raw/"

// findAvailablePort tries to find an available port starting from startPort.
// It tries up to maxAttempts ports, incrementing by 1 each time.
// Returns the first available port, or startPort + maxAttempts - 1 if none found.
func findAvailablePort(host string, startPort, maxAttempts int) int {
	for i := 0; i < maxAttempts; i++ {
		port := startPort + i
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, port))
		if err == nil {
			ln.Close()
			return port
		}
	}
	return startPort + maxAttempts - 1
}

// safePath resolves a request path within rootDir and rejects traversal.
func safePath(reqPath string) (string, error) {
	return scope{root: rootDir}.resolve(reqPath)
}

// handleTree returns immediate children of a directory as JSON.
func handleTree(w http.ResponseWriter, r *http.Request) {
	reqPath := r.URL.Query().Get("path")
	if reqPath == "" {
		reqPath = "."
	}

	sc := scopeOf(r)
	dirPath, err := sc.resolve(reqPath)
	if err != nil {
		http.Error(w, pathErrorText(err), http.StatusBadRequest)
		return
	}

	// A share's huge folder costs real work per entry; share links make it
	// cheap to ask for, so restricted listings take a heavy slot.
	var realRoot string
	if sc.restricted {
		if !acquireHeavy(w, r) {
			return
		}
		defer releaseHeavy()
		if realRoot, err = filepath.EvalSymlinks(sc.root); err != nil {
			http.Error(w, "cannot read directory", http.StatusNotFound)
			return
		}
	}

	entries, err := os.ReadDir(dirPath)
	if err != nil {
		http.Error(w, "cannot read directory", http.StatusNotFound)
		return
	}

	result := make([]TreeEntry, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !nameListable(name) {
			continue
		}
		relPath, _ := filepath.Rel(sc.root, filepath.Join(dirPath, name))
		relPath = filepath.ToSlash(relPath)
		if (sc.restricted || sc.only != "") && !sc.visibleEntry(realRoot, dirPath, relPath, e) {
			continue
		}
		ext := ""
		if !e.IsDir() {
			ext = strings.TrimPrefix(filepath.Ext(name), ".")
		}
		var size int64
		var modTime int64
		if info, err := e.Info(); err == nil {
			size = info.Size()
			modTime = info.ModTime().UnixMilli()
		}
		entry := TreeEntry{
			Name:      name,
			Path:      relPath,
			IsDir:     e.IsDir(),
			Extension: ext,
			Size:      size,
			ModTime:   modTime,
		}
		if !e.IsDir() {
			entry.Thumb = thumbKind(name) != ""
			if lower := strings.ToLower(ext); lower == "html" || lower == "htm" {
				entry.PreviewURL = previewURLFor(r, relPath)
			}
		}
		result = append(result, entry)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// FileResponse is the JSON envelope returned by the /api/file endpoint.
type FileResponse struct {
	Content    string `json:"content"`
	RawContent string `json:"rawContent,omitempty"`
	RawCSV     string `json:"rawCSV,omitempty"`
	Name       string `json:"name"`
	Path       string `json:"path"`
	IsMarkdown bool   `json:"isMarkdown"`
	IsCSV      bool   `json:"isCSV"`
	IsSVG      bool   `json:"isSVG,omitempty"`
	RawSVG     string `json:"rawSVG,omitempty"`
	IsHTML     bool   `json:"isHTML,omitempty"`
	PreviewURL string `json:"previewURL,omitempty"` // HTML: where the sandboxed preview loads from
	IsPDF      bool   `json:"isPDF,omitempty"`
	IsBinary   bool   `json:"isBinary,omitempty"`
	IsJSONL    bool   `json:"isJSONL,omitempty"`
	IsWord     bool   `json:"isWord,omitempty"`
	IsTooLarge bool   `json:"isTooLarge,omitempty"`
	MimeType   string `json:"mimeType,omitempty"`
	Size       int64  `json:"size,omitempty"`
}

// JSONLResponse represents paginated JSONL data.
type JSONLResponse struct {
	Records     []string `json:"records"`
	TotalLines  int64    `json:"totalLines"`
	Page        int      `json:"page"`
	PageSize    int      `json:"pageSize"`
	HasMore     bool     `json:"hasMore"`
	ParseErrors []string `json:"parseErrors,omitempty"`
}

// handleFile returns rendered file content as JSON.
func handleFile(w http.ResponseWriter, r *http.Request) {
	reqPath := r.URL.Query().Get("path")
	if reqPath == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}

	filePath, err := scopeOf(r).resolve(reqPath)
	if err != nil {
		http.Error(w, pathErrorText(err), http.StatusBadRequest)
		return
	}

	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() { // directories, FIFOs, devices
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	// Get file extension early to avoid reading large files unnecessarily.
	ext := strings.ToLower(filepath.Ext(filePath))

	// Detect PDF files and return metadata for frontend rendering.
	if ext == ".pdf" {
		resp := FileResponse{
			Name:     filepath.Base(filePath),
			Path:     reqPath,
			IsPDF:    true,
			MimeType: "application/pdf",
			Size:     info.Size(),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}

	// Detect Word (.docx) documents; the frontend renders them from /api/raw.
	if ext == ".docx" {
		resp := FileResponse{
			Name:     filepath.Base(filePath),
			Path:     reqPath,
			IsWord:   true,
			MimeType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			Size:     info.Size(),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}

	// Detect JSONL files and return metadata for frontend pagination.
	if ext == ".jsonl" {
		resp := FileResponse{
			Name:     filepath.Base(filePath),
			Path:     reqPath,
			IsJSONL:  true,
			MimeType: "application/x-ndjson",
			Size:     info.Size(),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}

	if info.Size() > maxRenderSize {
		// The cap guards server-side rendering of text. Binary files (images,
		// video, audio) are shown by the browser from /api/raw, so sniff the
		// head and let them through at any size.
		if mime, ok := sniffBinary(filePath); ok {
			resp := FileResponse{
				Name:     filepath.Base(filePath),
				Path:     reqPath,
				IsBinary: true,
				MimeType: mime,
				Size:     info.Size(),
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)
			return
		}
		resp := FileResponse{
			Name:       filepath.Base(filePath),
			Path:       reqPath,
			IsTooLarge: true,
			Size:       info.Size(),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}

	data, err := readRegular(filePath, maxRenderSize)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	// Detect binary files and return metadata instead of content.
	if isBinaryContent(data) {
		resp := FileResponse{
			Name:     filepath.Base(filePath),
			Path:     reqPath,
			IsBinary: true,
			MimeType: http.DetectContentType(data),
			Size:     info.Size(),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
		return
	}

	isMarkdown := ext == ".md" || ext == ".markdown"
	isCSV := ext == ".csv"
	isSVG := ext == ".svg"
	isHTML := ext == ".html" || ext == ".htm"

	name := filepath.Base(filePath)
	withRaw := isMarkdown || isSVG || isHTML
	// Rendering untrusted content is bounded (render_limits.go): a few
	// slots, a cache per file version, and plain text when it takes too long.
	out := renderCache.render(r.Context(), renderKey(filePath, info, ext), func() renderResult {
		var buf, rawBuf bytes.Buffer
		switch {
		case isMarkdown:
			renderMarkdown(&buf, data)
		case isCSV:
			renderCSV(&buf, data)
		case isHTML:
			// HTML files render via /api/raw in an iframe; no server-side rendering needed.
		default:
			renderCode(&buf, prettyPrint(data, ext), name)
		}
		if withRaw {
			if len(data) <= maxHighlightRaw {
				renderCode(&rawBuf, data, name)
			} else {
				plainPre(&rawBuf, data)
			}
		}
		return renderResult{content: buf.String(), raw: rawBuf.String()}
	}, func() renderResult {
		var buf bytes.Buffer
		plainPre(&buf, data)
		res := renderResult{raw: buf.String()}
		if !isHTML {
			res.content = res.raw
		}
		if !withRaw {
			res.raw = ""
		}
		return res
	})

	resp := FileResponse{
		Content:    out.content,
		Name:       filepath.Base(filePath),
		Path:       reqPath,
		IsMarkdown: isMarkdown,
		IsCSV:      isCSV,
		IsSVG:      isSVG,
		IsHTML:     isHTML,
	}

	if isCSV && len(data) <= maxRawCSV {
		resp.RawCSV = string(data)
	}

	if withRaw {
		resp.RawContent = out.raw
	}

	if isSVG {
		resp.RawSVG = string(data)
	}

	if isHTML {
		// Path relative to the scope, so relative URLs inside the page
		// resolve within it.
		if rel, err := filepath.Rel(scopeOf(r).root, filePath); err == nil {
			resp.PreviewURL = previewURLFor(r, filepath.ToSlash(rel))
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// parseFrontmatter extracts YAML frontmatter key-value pairs from markdown data.
// It returns the pairs and the remaining body. If no valid frontmatter is found,
// it returns nil and the original data unchanged.
func parseFrontmatter(data []byte) ([][2]string, []byte) {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(s, "---\n") {
		return nil, data
	}
	end := strings.Index(s[4:], "\n---\n")
	if end < 0 {
		return nil, data
	}
	block := s[4 : 4+end]
	body := []byte(s[4+end+5:])

	var pairs [][2]string
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if key != "" {
			pairs = append(pairs, [2]string{key, val})
		}
	}
	if len(pairs) == 0 {
		return nil, data
	}
	return pairs, body
}

// wikiLinkRe matches Obsidian wiki links: [[target]], [[target|display]], [[target#heading]], [[target#heading|display]]
// The inner content may contain \| (an escaped pipe used inside markdown tables); splitting on the
// alias separator and unescaping is done in preprocessWikiLinks rather than the regex itself.
var wikiLinkRe = regexp.MustCompile(`\[\[([^\]]+)\]\]`)

var wikiImageExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true,
	".webp": true, ".svg": true, ".bmp": true, ".tiff": true, ".tif": true, ".avif": true,
}

// preprocessWikiLinks converts Obsidian wiki link syntax to HTML placeholders for frontend resolution.
func preprocessWikiLinks(data []byte) []byte {
	return wikiLinkRe.ReplaceAllFunc(data, func(match []byte) []byte {
		return []byte(renderWikiLink(string(match[2:len(match)-2]), true))
	})
}

func renderWikiLink(link string, embedImages bool) string {
	// Inside a markdown table, the alias separator is written as \| to avoid colliding with
	// the column separator. Treat \| identically to | by unescaping before splitting.
	inner := strings.ReplaceAll(link, `\|`, `|`)

	targetPart, alias, hasAlias := strings.Cut(inner, "|")

	heading := ""
	target := targetPart
	if idx := strings.IndexByte(targetPart, '#'); idx >= 0 {
		target = targetPart[:idx]
		heading = targetPart[idx+1:]
	}

	// Obsidian renders image wiki-links as <img> elements.
	if embedImages && wikiImageExts[strings.ToLower(filepath.Ext(target))] {
		altText := strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))
		result := fmt.Sprintf(`<img class="wiki-image" data-wiki-target="%s"`, html.EscapeString(target))
		if hasAlias && alias != "" {
			// Alias may be a width ("200"), WxH ("200x300"), or alt text.
			if w, err := strconv.Atoi(alias); err == nil {
				result += fmt.Sprintf(` width="%d"`, w)
			} else if parts := strings.SplitN(alias, "x", 2); len(parts) == 2 {
				if w, err1 := strconv.Atoi(parts[0]); err1 == nil {
					if h, err2 := strconv.Atoi(parts[1]); err2 == nil {
						result += fmt.Sprintf(` width="%d" height="%d"`, w, h)
					} else {
						altText = alias
					}
				} else {
					altText = alias
				}
			} else {
				altText = alias
			}
		}
		result += fmt.Sprintf(` alt="%s">`, html.EscapeString(altText))
		return result
	}

	display := target
	if hasAlias {
		display = alias
	}

	// Build the placeholder anchor tag with href="#" so it's clickable
	result := fmt.Sprintf(`<a class="wiki-link" href="#" data-wiki-target="%s"`,
		html.EscapeString(target))
	if heading != "" {
		result += fmt.Sprintf(` data-wiki-heading="%s"`, html.EscapeString(heading))
	}
	result += fmt.Sprintf(`>%s</a>`, html.EscapeString(display))
	return result
}

func renderFrontmatterValue(value string) string {
	if !isObsidianVault {
		return html.EscapeString(value)
	}

	var buf strings.Builder
	end := 0
	for _, match := range wikiLinkRe.FindAllStringSubmatchIndex(value, -1) {
		buf.WriteString(html.EscapeString(value[end:match[0]]))
		buf.WriteString(renderWikiLink(value[match[2]:match[3]], false))
		end = match[1]
	}
	buf.WriteString(html.EscapeString(value[end:]))
	return buf.String()
}

// renderMarkdown converts markdown bytes to HTML using goldmark with GFM.
func renderMarkdown(w io.Writer, data []byte) {
	if hugeTable(data) {
		plainPre(w, data) // see maxTableCells
		return
	}
	pairs, body := parseFrontmatter(data)

	if len(pairs) > 0 {
		fmt.Fprint(w, "<table><thead><tr><th>Key</th><th>Value</th></tr></thead><tbody>")
		for _, p := range pairs {
			fmt.Fprintf(w, "<tr><td>%s</td><td>%s</td></tr>",
				html.EscapeString(p[0]), renderFrontmatterValue(p[1]))
		}
		fmt.Fprint(w, "</tbody></table>")
	}

	rendererOpts := []renderer.Option{gmhtml.WithHardWraps()}
	if isObsidianVault {
		body = preprocessWikiLinks(body)
		rendererOpts = append(rendererOpts, gmhtml.WithUnsafe())
	}
	md := goldmark.New(
		goldmark.WithExtensions(
			extension.GFM,
			safeAutoLinks{},
		),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
		),
		goldmark.WithRendererOptions(
			rendererOpts...,
		),
	)

	var buf bytes.Buffer
	if err := md.Convert(body, &buf); err != nil {
		fmt.Fprintf(w, "<pre>%s</pre>", html.EscapeString(string(body)))
		return
	}
	if isObsidianVault {
		// Raw HTML was let through: reduce it to safe markup (html_sanitize.go).
		w.Write(sanitizeNoteHTML(buf.Bytes()))
		return
	}
	buf.WriteTo(w)
}

// renderCSV parses CSV data and writes a GitHub-style HTML table.
func renderCSV(w io.Writer, data []byte) {
	reader := csv.NewReader(bytes.NewReader(data))
	reader.FieldsPerRecord = -1 // allow variable fields
	records, err := reader.ReadAll()
	if err != nil {
		fmt.Fprintf(w, "<pre>%s</pre>", html.EscapeString(string(data)))
		return
	}
	if len(records) == 0 {
		return
	}
	// A table thousands of columns wide is unreadable and was the costliest
	// shape (one 5 MB row became a 145 MB response): show it as text.
	for _, row := range records {
		if len(row) > maxCSVColumns {
			plainPre(w, data)
			return
		}
	}

	fmt.Fprint(w, "<table><thead><tr>")
	for _, cell := range records[0] {
		fmt.Fprintf(w, "<th>%s</th>", html.EscapeString(cell))
	}
	fmt.Fprint(w, `<th class="csv-row-link-header"></th>`)
	fmt.Fprint(w, "</tr></thead><tbody>")
	rows := records[1:]
	truncated := len(rows) > maxCSVRows
	if truncated {
		rows = rows[:maxCSVRows]
	}
	for rowIdx, row := range rows {
		fmt.Fprint(w, "<tr>")
		for _, cell := range row {
			fmt.Fprintf(w, "<td>%s</td>", html.EscapeString(cell))
		}
		fmt.Fprintf(w, `<td class="csv-row-link"><button class="csv-record-link-btn" data-row="%d" title="View record">→</button></td>`, rowIdx+1)
		fmt.Fprint(w, "</tr>")
	}
	fmt.Fprint(w, "</tbody></table>")
	if truncated {
		fmt.Fprintf(w, `<p class="csv-truncated">Showing the first %d of %d rows. Use Raw or Download for the rest.</p>`, maxCSVRows, len(records)-1)
	}
}

// renderCode syntax-highlights code using chroma and writes HTML to w.
// Falls back to plain <pre> on any error or when no lexer matches.
func renderCode(w io.Writer, data []byte, filename string) {
	lexer := lexers.Match(filename)
	if lexer == nil {
		lexer = lexers.Analyse(string(data))
	}
	if lexer == nil {
		lexer = lexers.Fallback
	}
	lexer = chroma.Coalesce(lexer)

	style := styles.Get("github")
	formatter := chromahtml.New(chromahtml.WithLineNumbers(true))

	iterator, err := lexer.Tokenise(nil, string(data))
	if err != nil {
		plainPre(w, data)
		return
	}
	// Some lexers are quadratic on crafted input (minutes for 100 KB): past
	// the budget, show the source unhighlighted.
	expired := false
	var out bytes.Buffer
	capped := &capWriter{w: &out, max: maxHighlightOutput}
	if err := formatter.Format(capped, style, budgetIterator(iterator, time.Now().Add(highlightBudget), &expired)); err != nil || expired {
		plainPre(w, data)
		return
	}
	out.WriteTo(w)
}

// prettyPrint re-formats JSON and YAML content with proper indentation.
// If parsing fails, the original data is returned unchanged.
func prettyPrint(data []byte, ext string) []byte {
	switch ext {
	case ".json":
		if !prettyOK(data) {
			return data
		}
		var v any
		if err := json.Unmarshal(data, &v); err == nil {
			if pretty, err := json.MarshalIndent(v, "", "  "); err == nil {
				return prettyBounded(data, pretty)
			}
		}
	case ".yaml", ".yml":
		if !prettyOK(data) {
			return data
		}
		var v any
		if err := yaml.Unmarshal(data, &v); err == nil {
			if pretty, err := yaml.Marshal(v); err == nil {
				return prettyBounded(data, pretty)
			}
		}
	}
	return data
}

// isBinaryContent returns true if the data appears to be binary (non-text).
// sniffBinary reads only the first 512 bytes of a file and reports whether it
// is binary, with its detected MIME type.
func sniffBinary(path string) (string, bool) {
	f, _, err := openRegular(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if !isBinaryContent(head) {
		return "", false
	}
	return http.DetectContentType(head), true
}

func isBinaryContent(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	sample := data
	if len(sample) > 512 {
		sample = sample[:512]
	}
	mime := http.DetectContentType(sample)
	if strings.HasPrefix(mime, "text/") {
		return false
	}
	for _, t := range []string{"application/json", "application/xml", "application/javascript"} {
		if strings.HasPrefix(mime, t) {
			return false
		}
	}
	return true
}

// handleRaw serves raw file bytes with proper Content-Type for inline display.
// Kept for backwards compatibility; the frontend uses /_raw/<path>.
func handleRaw(w http.ResponseWriter, r *http.Request) {
	reqPath := r.URL.Query().Get("path")
	if reqPath == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}
	serveRawFile(w, r, reqPath)
}

// handleRawPath serves raw file bytes at /_raw/<relative/path>.
func handleRawPath(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, rawPrefix)
	if rel == "" {
		http.NotFound(w, r)
		return
	}
	serveRawFile(w, r, rel)
}

// serveRawFile serves the file at rel, relative to the request's scope.
// Traversal is rejected with 400; missing files, directories and symlinks
// resolving outside the scope root are 404.
func serveRawFile(w http.ResponseWriter, r *http.Request, rel string) {
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == ".." {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
	}
	sc := scopeOf(r)
	filePath, err := sc.resolve(rel)
	if errors.Is(err, errLinkOutside) {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	real, err := realPathInRoot(sc.root, filePath)
	if err != nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	f, info, err := openRegular(real)
	if err != nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	// ServeContent, not ServeFile: ServeFile redirects ".../index.html" to
	// the directory, which would break previews of index.html files. The
	// sandboxWriter sandboxes anything whose final type can run script.
	http.ServeContent(newSandboxWriter(w, r), r, info.Name(), info.ModTime(), f)
}

// realPathInRoot resolves symlinks in p and checks the result is still inside
// the (symlink-resolved) root directory.
func realPathInRoot(rootPath, p string) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return "", err
	}
	if !within(real, root) {
		return "", fmt.Errorf("path outside root")
	}
	return real, nil
}

// handleFiles returns a flat list of all file paths for fuzzy search.
func handleFiles(w http.ResponseWriter, r *http.Request) {
	// A walk of a large folder costs seconds of CPU; share links make it
	// cheap to ask for, so it takes a heavy slot like search.
	if !acquireHeavy(w, r) {
		return
	}
	defer releaseHeavy()
	files := scopeOf(r).files()
	if files == nil {
		files = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(files)
}

// EditorInfo is returned by the /api/editors endpoint.
type EditorInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	SetupURL  string `json:"setupUrl,omitempty"`
}

// handleEditors returns a list of all editors with availability status.
func handleEditors(w http.ResponseWriter, r *http.Request) {
	var editors []EditorInfo
	for id, info := range editorCommands {
		_, err := exec.LookPath(info.Command)
		editor := EditorInfo{
			ID:        id,
			Name:      info.Name,
			Available: err == nil,
		}
		if err != nil {
			editor.SetupURL = editorSetupURLs[id]
		}
		editors = append(editors, editor)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(editors)
}

// OpenResponse is returned by the /api/open endpoint.
type OpenResponse struct {
	Success  bool   `json:"success"`
	Error    string `json:"error,omitempty"`
	SetupURL string `json:"setupUrl,omitempty"`
}

// handleOpen opens a file in the specified editor.
func handleOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	reqPath := r.URL.Query().Get("path")
	editorID := r.URL.Query().Get("editor")

	if reqPath == "" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OpenResponse{Success: false, Error: "path required"})
		return
	}
	if editorID == "" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OpenResponse{Success: false, Error: "editor required"})
		return
	}

	editor, ok := editorCommands[editorID]
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OpenResponse{Success: false, Error: "unknown editor"})
		return
	}

	filePath, err := safePath(reqPath)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OpenResponse{Success: false, Error: "invalid path"})
		return
	}

	// Verify file exists
	if _, err := os.Stat(filePath); err != nil {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OpenResponse{Success: false, Error: "file not found"})
		return
	}

	// Try to run the editor command
	cmd := exec.Command(editor.Command, filePath)
	if err := cmd.Start(); err == nil {
		go cmd.Wait() // reap it, or every open leaves a zombie process
	} else {
		setupURL := editorSetupURLs[editorID]
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(OpenResponse{
			Success:  false,
			Error:    fmt.Sprintf("Could not open in %s. Make sure the '%s' CLI command is set up.", editor.Name, editor.Command),
			SetupURL: setupURL,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(OpenResponse{Success: true})
}

// --- WebSocket hub and client ---

type hub struct {
	mu       sync.Mutex
	clients  map[*wsClient]bool
	reserved int // slots taken by handshakes still in progress
	// Share connections, in total and per visitor address (reserved or
	// registered): visitors can't take the slots the owner needs.
	shares      int
	sharesPerIP map[string]int
	// watchRefs counts clients watching each absolute path, so the fsnotify
	// watch is removed when the last one stops (inotify watches are a
	// per-user resource shared with every other program). Its own lock:
	// readPump holds c.mu while adding, and notifyAbs takes mu then c.mu.
	watchMu   sync.Mutex
	watchRefs map[string]int
}

type wsClient struct {
	conn       *websocket.Conn
	hub        *hub
	send       chan []byte
	watched    map[string]bool   // paths this client wants watched
	watchedAbs map[string]string // watched key -> absolute path holding a watchRefs count
	fsw        *fsnotify.Watcher
	share      bool   // a share visitor's connection (counted in hub.shares)
	ipKey      string // rate key of the share visitor's address
	mu         sync.Mutex
	scope      scope       // what this client may watch; zero value = whole root
	alive      func() bool // nil, or false once the client's share is gone
}

func (c *wsClient) scopeOrRoot() scope {
	if c.scope.root == "" {
		return scope{root: rootDir}
	}
	return c.scope
}

func newHub() *hub {
	return &hub{clients: make(map[*wsClient]bool), sharesPerIP: map[string]int{}, watchRefs: map[string]int{}}
}

// addWatch starts (or shares) the fsnotify watch on abs. It refuses new
// paths beyond maxWatchedPaths.
func (h *hub) addWatch(w *fsnotify.Watcher, abs string) bool {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	if h.watchRefs[abs] == 0 {
		if len(h.watchRefs) >= maxWatchedPaths {
			return false
		}
		if w != nil && w.Add(abs) != nil {
			return false
		}
	}
	h.watchRefs[abs]++
	return true
}

// dropWatch releases one client's interest in abs, removing the fsnotify
// watch with the last one.
func (h *hub) dropWatch(w *fsnotify.Watcher, abs string) {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	if n := h.watchRefs[abs] - 1; n > 0 {
		h.watchRefs[abs] = n
		return
	}
	delete(h.watchRefs, abs)
	if w != nil {
		_ = w.Remove(abs)
	}
}

func (h *hub) register(c *wsClient) {
	h.mu.Lock()
	h.clients[c] = true
	h.mu.Unlock()
}

// reserve takes one of maxWSClients slots before a handshake, so concurrent
// handshakes can't all pass a count taken before any of them registered.
// The slot is handed to the client by registerReserved, or given back by
// release.
//
// Share connections (share true, ipKey the visitor's rate key) also count
// against maxWSShareClients in total and maxWSPerShareIP per address, so
// visitors with a link can't hold every slot and lock the owner's live
// reload out.
func (h *hub) reserve() bool { return h.reserveFor(false, "") }

func (h *hub) reserveFor(share bool, ipKey string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients)+h.reserved >= maxWSClients {
		return false
	}
	if share && (h.shares >= maxWSShareClients || h.sharesPerIP[ipKey] >= maxWSPerShareIP) {
		return false
	}
	h.reserved++
	if share {
		h.shares++
		h.sharesPerIP[ipKey]++
	}
	return true
}

// release gives back a reservation whose handshake failed.
func (h *hub) release() { h.releaseFor(false, "") }

func (h *hub) releaseFor(share bool, ipKey string) {
	h.mu.Lock()
	h.reserved--
	h.dropShare(share, ipKey)
	h.mu.Unlock()
}

// dropShare undoes a share connection's counts; h.mu must be held.
func (h *hub) dropShare(share bool, ipKey string) {
	if !share {
		return
	}
	h.shares--
	if h.sharesPerIP[ipKey]--; h.sharesPerIP[ipKey] <= 0 {
		delete(h.sharesPerIP, ipKey)
	}
}

// registerReserved registers c in the slot reserve took. The slot is given
// back after registering, so c is never counted zero times. Share counts
// stay with c until it unregisters.
func (h *hub) registerReserved(c *wsClient) {
	h.mu.Lock()
	h.clients[c] = true
	h.reserved--
	h.mu.Unlock()
}

func (h *hub) unregister(c *wsClient) {
	h.mu.Lock()
	_, registered := h.clients[c]
	delete(h.clients, c)
	if registered {
		h.dropShare(c.share, c.ipKey)
	}
	h.mu.Unlock()
	c.mu.Lock()
	abs := c.watchedAbs
	c.watchedAbs = nil
	c.mu.Unlock()
	for _, p := range abs {
		h.dropWatch(c.fsw, p)
	}
	close(c.send)
}

// sweep disconnects clients whose share was revoked or expired.
func (h *hub) sweep() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if c.alive != nil && !c.alive() {
			c.conn.Close() // readPump then unregisters
		}
	}
}

// notifyAbs sends a change notification to clients watching a path or any
// of its parent directories. Each client gets the path relative to its own
// scope; clients whose scope doesn't include it hear nothing. Clients whose
// share was revoked or expired are disconnected.
func (h *hub) notifyAbs(absPath string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		if c.alive != nil && !c.alive() {
			c.conn.Close() // readPump then unregisters
			continue
		}
		sc := c.scopeOrRoot()
		rel, err := filepath.Rel(sc.root, absPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		relPath := filepath.ToSlash(rel)
		if (sc.restricted || sc.only != "") && relPath != "." && !sc.visible(relPath) {
			continue
		}
		msg, _ := json.Marshal(map[string]string{"type": "change", "path": relPath})
		c.mu.Lock()
		// Check if client is watching the exact path or any parent directory
		watching := c.watched[relPath]
		if !watching {
			// Check parent directories using filepath.Dir for cross-platform support
			p := relPath
			for {
				parent := filepath.Dir(p)
				if parent == p || parent == "." {
					// Reached root - check root directory (empty string or ".")
					if c.watched[""] || c.watched["."] {
						watching = true
					}
					break
				}
				p = parent
				if c.watched[p] {
					watching = true
					break
				}
			}
		}
		c.mu.Unlock()
		if watching {
			select {
			case c.send <- msg:
			default:
			}
		}
	}
}

// Browsers attach cookies to cross-site websocket handshakes, so only accept
// connections from our own pages.
var upgrader = websocket.Upgrader{
	CheckOrigin: sameOrigin,
}

// Websocket limits: clients only send small watch/unwatch messages.
const (
	maxWSClients        = 256
	maxWSShareClients   = 192 // the rest stay free for the owner
	maxWSPerShareIP     = 16
	maxWatchesPerClient = 256
	maxWatchedPaths     = 4096 // distinct paths watched by all clients together
	maxWSMessage        = 4096
	// A client that answers no ping for wsPongWait is dropped, so dead
	// connections don't hold slots forever.
	wsPongWait   = 60 * time.Second
	wsPingPeriod = 25 * time.Second
	wsWriteWait  = 10 * time.Second
)

// handleWSScoped upgrades the connection; the client may only watch paths
// inside the request's scope.
func handleWSScoped(w http.ResponseWriter, r *http.Request, h *hub, watcher *fsnotify.Watcher, alive func() bool) {
	share, ipKey := alive != nil, ""
	if share {
		ipKey = rateKey(clientIP(r))
	}
	if !h.reserveFor(share, ipKey) {
		http.Error(w, "too many live-reload connections", http.StatusServiceUnavailable)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.releaseFor(share, ipKey)
		return
	}

	client := &wsClient{
		conn:       conn,
		hub:        h,
		send:       make(chan []byte, 64),
		watched:    make(map[string]bool),
		watchedAbs: make(map[string]string),
		fsw:        watcher,
		share:      share,
		ipKey:      ipKey,
		scope:      scopeOf(r),
		alive:      alive,
	}
	h.registerReserved(client)

	go client.writePump()
	go client.readPump(watcher)
}

func (c *wsClient) readPump(watcher *fsnotify.Watcher) {
	defer func() {
		c.hub.unregister(c)
		c.conn.Close()
	}()
	c.conn.SetReadLimit(maxWSMessage)
	c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			break
		}
		var req struct {
			Action string `json:"action"` // "watch" or "unwatch"
			Path   string `json:"path"`
		}
		if json.Unmarshal(msg, &req) != nil {
			continue
		}

		sc := c.scopeOrRoot()
		absPath, err := sc.resolve(req.Path)
		if err != nil {
			continue
		}
		// Watches are keyed by the clean path notifyAbs compares against, so
		// "./a.md" and "a.md" are one watch.
		key, _ := checkRel(req.Path, sc.only, sc.restricted)

		c.mu.Lock()
		switch req.Action {
		case "watch":
			// Only existing paths, and a bounded number of them.
			if c.watched[key] {
				break
			}
			if _, err := os.Stat(absPath); err != nil || len(c.watched) >= maxWatchesPerClient {
				break
			}
			if !c.hub.addWatch(watcher, absPath) {
				break
			}
			c.watched[key] = true
			if c.watchedAbs != nil {
				c.watchedAbs[key] = absPath
			}
		case "unwatch":
			if abs, ok := c.watchedAbs[key]; ok {
				delete(c.watchedAbs, key)
				c.hub.dropWatch(watcher, abs)
			}
			delete(c.watched, key)
		}
		c.mu.Unlock()
	}
}

// writePump is the connection's only writer: notifications and pings.
func (c *wsClient) writePump() {
	ping := time.NewTicker(wsPingPeriod)
	defer ping.Stop()
	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				return
			}
			c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if c.conn.WriteMessage(websocket.TextMessage, msg) != nil {
				c.conn.Close() // readPump then unregisters
				return
			}
		case <-ping.C:
			c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if c.conn.WriteMessage(websocket.PingMessage, nil) != nil {
				c.conn.Close()
				return
			}
		}
	}
}

// watchLoop processes fsnotify events and notifies relevant clients.
func watchLoop(watcher *fsnotify.Watcher, h *hub) {
	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Op&(fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
				invalidateFileLists()
			}
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 {
				h.notifyAbs(event.Name)
			}
		case _, ok := <-watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

// handleJSONL serves paginated JSONL data.
func handleJSONL(w http.ResponseWriter, r *http.Request) {
	reqPath := r.URL.Query().Get("path")
	if reqPath == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}

	// Parse pagination parameters.
	page := 1
	if pageStr := r.URL.Query().Get("page"); pageStr != "" {
		if p, err := strconv.Atoi(pageStr); err == nil && p > 0 {
			page = p
		}
	}

	pageSize := 100 // Default page size
	if sizeStr := r.URL.Query().Get("pageSize"); sizeStr != "" {
		if s, err := strconv.Atoi(sizeStr); err == nil && s > 0 && s <= 500 {
			pageSize = s
		}
	}

	filePath, err := scopeOf(r).resolve(reqPath)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	info, err := os.Stat(filePath)
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	// Paging reads the file from the start each time; bound concurrent reads.
	if !acquireHeavy(w, r) {
		return
	}
	defer releaseHeavy()

	// Count total lines first.
	totalLines, err := countJSONLLines(filePath)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	// Read paginated records.
	records, parseErrors, err := readJSONLPage(filePath, page, pageSize)
	if err != nil {
		http.Error(w, "cannot read file", http.StatusInternalServerError)
		return
	}

	resp := JSONLResponse{
		Records:     records,
		TotalLines:  totalLines,
		Page:        page,
		PageSize:    pageSize,
		HasMore:     int64(page*pageSize) < totalLines,
		ParseErrors: parseErrors,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// countJSONLLines efficiently counts lines in a file.
func countJSONLLines(filePath string) (int64, error) {
	file, _, err := openRegular(filePath)
	if err != nil {
		return 0, err
	}
	defer file.Close()

	var count int64
	scanner := bufio.NewScanner(file)
	// Use larger buffer for better performance with large lines.
	buf := make([]byte, 1024*1024)    // 1MB buffer
	scanner.Buffer(buf, 10*1024*1024) // Max 10MB per line

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && line != "{}" { // Skip empty lines and empty objects
			count++
		}
	}

	if err := scanner.Err(); err != nil {
		return 0, err
	}

	return count, nil
}

// readJSONLPage reads a specific page of JSONL records.
func readJSONLPage(filePath string, page, pageSize int) ([]string, []string, error) {
	file, _, err := openRegular(filePath)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	buf := make([]byte, 1024*1024)
	scanner.Buffer(buf, 10*1024*1024)

	var records []string
	var parseErrors []string

	pageBytes := 0
	startIdx := (page - 1) * pageSize
	endIdx := page * pageSize
	currentIdx := 0
	lineNum := 0

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())

		if line == "" || line == "{}" {
			continue
		}

		if currentIdx >= startIdx && currentIdx < endIdx {
			if pageBytes > maxJSONLPageBytes {
				parseErrors = append(parseErrors, fmt.Sprintf("Page cut short at line %d: over %d MB", lineNum, maxJSONLPageBytes>>20))
				break
			}
			pageBytes += len(line)
			// Validate JSON.
			var v interface{}
			if !prettyOK([]byte(line)) {
				records = append(records, line) // too deep to re-indent safely
			} else if err := json.Unmarshal([]byte(line), &v); err != nil {
				parseErrors = append(parseErrors, fmt.Sprintf("Line %d: %s", lineNum, err.Error()))
				// Include the malformed line with error marker.
				records = append(records, line)
			} else {
				// Pretty-print the JSON for better display.
				prettyJSON, err := json.MarshalIndent(v, "", "  ")
				if err != nil {
					records = append(records, line)
				} else {
					records = append(records, string(prettyBounded([]byte(line), prettyJSON)))
				}
			}
		}

		currentIdx++

		if currentIdx >= endIdx {
			break
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, nil, err
	}

	return records, parseErrors, nil
}

// maxJSONLPageBytes bounds one page of JSONL records (lines may be 10 MB).
const maxJSONLPageBytes = 16 << 20

// maxRenderSize: larger files are not read or rendered by /api/file (a 20 MB
// source file took ~3.5 GB to highlight); the frontend offers a download.
const maxRenderSize = 5 << 20

// newHTTPServer bounds slow or oversized requests. No write timeout: raw
// downloads and websockets are long-lived by design.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}
