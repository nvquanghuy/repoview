package main

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// gitTimeout bounds `git ls-files`; on timeout the listing falls back to a walk.
var gitTimeout = 10 * time.Second

// scope is the slice of the filesystem a request may see. The owner gets
// the whole root; a share gets a sub-folder (or a single file) with stricter
// rules. Every API handler resolves paths through the request's scope, so
// the boundary is enforced in one place.
type scope struct {
	root       string // absolute directory request paths are relative to
	only       string // when set, the single file (a name in root) visible in this scope
	restricted bool   // shares: hide dot-paths, also behind symlinks
}

var (
	errOutsideScope = errors.New("path outside scope")
	errLinkOutside  = errors.New("this link points outside the served folder")
)

// pathErrorText is what a request for an unresolvable path is told.
func pathErrorText(err error) string {
	if errors.Is(err, errLinkOutside) {
		return err.Error()
	}
	return "invalid path"
}

// checkRel normalises a slash-separated request path and decides whether it
// is visible in a scope. It touches no filesystem. "." means the scope root.
func checkRel(rel, only string, restricted bool) (string, bool) {
	if restricted || os.PathSeparator == '\\' {
		rel = strings.ReplaceAll(rel, `\`, "/")
	}
	// A request that climbs above its root is refused outright rather than
	// clamped, so "../x" can't quietly turn into "x".
	if escapes(rel) {
		return "", false
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleaned == "" {
		cleaned = "."
	}
	// The file a single-file share names is visible even if it is a dotfile:
	// the owner chose it. Dot-paths are hidden from browsing, not from that.
	if restricted && cleaned != "." && cleaned != only {
		for _, seg := range strings.Split(cleaned, "/") {
			if strings.HasPrefix(seg, ".") {
				return "", false
			}
		}
	}
	if only != "" && cleaned != "." && cleaned != only {
		return "", false
	}
	return cleaned, true
}

// escapes reports whether a relative path climbs above its starting point at
// any step (e.g. "../x" or "a/../../x").
func escapes(rel string) bool {
	depth := 0
	for _, seg := range strings.Split(rel, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

// resolve maps a request path to an absolute filesystem path inside the scope.
func (s scope) resolve(rel string) (string, error) {
	cleaned, ok := checkRel(rel, s.only, s.restricted)
	if !ok {
		return "", errOutsideScope
	}
	abs := filepath.Join(s.root, filepath.FromSlash(cleaned))
	if s.restricted {
		realRoot, err := filepath.EvalSymlinks(s.root)
		if err != nil || !s.realPathInside(realRoot, abs, cleaned) {
			return "", errOutsideScope
		}
		return abs, nil
	}
	// The owner's files are untrusted too (a cloned repository can hold a
	// symlink to ~/.ssh), so links leaving the root are refused here as well.
	// Paths that don't exist can't leak anything; handlers answer 404.
	_, err := realPathInRoot(s.root, abs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", errLinkOutside
	}
	return abs, nil
}

// realPathInside reports whether abs (the scope path cleaned), after
// following symlinks, still lies within the scope's real root and isn't a
// dot-path there: a symlink "env -> .env" inside the share must not expose
// what the name rule hides. The file a single-file share names is exempt,
// as in checkRel. Paths that don't exist yet are judged by their lexical
// location (they can't leak anything).
func (s scope) realPathInside(realRoot, abs, cleaned string) bool {
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	if !within(real, realRoot) {
		return false
	}
	if cleaned == s.only {
		return true
	}
	rel, err := filepath.Rel(realRoot, real)
	if err != nil {
		return false
	}
	return !hasDotSegment(filepath.ToSlash(rel))
}

// hasDotSegment: some segment of a slash path starts with "." ("." alone,
// the root itself, doesn't count).
func hasDotSegment(rel string) bool {
	if rel == "." {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// within reports whether p is dir or lies below it (both cleaned, absolute).
// A root that already ends in a separator ("/", `C:\`) isn't given another.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, string(os.PathSeparator))+string(os.PathSeparator))
}

// visibleEntry is visible() for an entry of a folder that already resolved
// in this scope: only symlinks need their real path checked (the folder's
// own real path was), which makes large listings cheap. realRoot is the
// scope root's real path ("" unless restricted).
func (s scope) visibleEntry(realRoot, dirAbs, rel string, e fs.DirEntry) bool {
	cleaned, ok := checkRel(rel, s.only, s.restricted)
	if !ok {
		return false
	}
	if !s.restricted || e.Type()&fs.ModeSymlink == 0 {
		return true
	}
	return s.realPathInside(realRoot, filepath.Join(dirAbs, e.Name()), cleaned)
}

// visible reports whether a slash path relative to the scope root may be
// shown. Cheap check for listings; resolve() is the authoritative one.
func (s scope) visible(rel string) bool {
	_, err := s.resolve(rel)
	return err == nil
}

// files returns every visible file path under the scope root (slash-separated,
// relative). It uses `git ls-files` when the root is inside a git repo,
// otherwise walks the tree skipping dotfiles and dot-directories. Paths that
// aren't valid UTF-8 are left out: JSON would turn them into names that don't
// exist (see nameListable).
func (s scope) files() []string {
	all := s.allFiles()
	out := all[:0]
	for _, f := range all {
		if nameListable(f) {
			out = append(out, f)
		}
	}
	return out
}

// nameListable: file names travel to the browser as JSON strings, which
// can't carry bytes that aren't UTF-8 (they become U+FFFD), so such a file
// could be listed but never opened. Listings leave them out.
func nameListable(name string) bool { return utf8.ValidString(name) }

func (s scope) allFiles() []string {
	if s.only != "" {
		if s.visible(s.only) {
			return []string{s.only}
		}
		return nil
	}
	if !s.restricted {
		return cachedListFiles(s.root)
	}
	// Share visitors never make us run git: a repository's own config can
	// make git execute commands (core.fsmonitor), and a walk is enough here.
	return s.restrictedFiles()
}

// restrictedFiles walks a share's folder. WalkDir doesn't follow symlinked
// folders and skips dot-names, so only symlinks themselves need the
// (costly) real-path check; everything else is visible by construction.
// The root is resolved once, not per file.
func (s scope) restrictedFiles() []string {
	realRoot, err := filepath.EvalSymlinks(s.root)
	if err != nil {
		return nil
	}
	var files []string
	filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") && p != s.root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 && !s.realPathInside(realRoot, p, rel) {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	return files
}

// fileListTTL is how long the owner's file list is reused. Search runs on
// every pause in typing and each run listed the tree again (`git ls-files`
// took 25 ms of a 90 ms search in a 3,400-note vault). The browser's own
// list is at least this stale; file events from watched folders end it
// early (invalidateFileLists).
var fileListTTL = 3 * time.Second

// fileListGen is bumped by invalidateFileLists; a list made under an older
// generation is not reused.
var fileListGen atomic.Int64

type fileListEntry struct {
	mu    sync.Mutex // one listing per root at a time; others wait for it
	ok    bool
	gen   int64
	at    time.Time
	files []string
}

var fileLists sync.Map // root -> *fileListEntry

// cachedListFiles is listFilesIn(root), reused for fileListTTL. Callers get
// their own copy (scope.files filters it in place).
func cachedListFiles(root string) []string {
	v, _ := fileLists.LoadOrStore(root, &fileListEntry{})
	e := v.(*fileListEntry)
	e.mu.Lock()
	defer e.mu.Unlock()
	gen := fileListGen.Load()
	if !e.ok || e.gen != gen || time.Since(e.at) >= fileListTTL {
		e.files, e.ok, e.gen, e.at = listFilesIn(root), true, gen, time.Now()
	}
	return slices.Clone(e.files)
}

// invalidateFileLists makes the next listing of every root fresh.
func invalidateFileLists() { fileListGen.Add(1) }

// listFilesIn lists files under root, preferring `git ls-files` (fast and
// respects .gitignore; includes untracked files, so new ones show up before
// they are committed) and falling back to a walk.
func listFilesIn(root string) []string {
	files := gitFiles(root)
	if len(files) == 0 {
		files = walkFiles(root)
	}
	return filesInside(root, files)
}

// filesInside drops files that are really outside root, because they or a
// folder above them are symlinks leaving it: search and backlinks read every
// listed file. Only symlinks and each distinct folder need the costly check.
func filesInside(root string, files []string) []string {
	dirs := map[string]bool{} // folder -> inside root
	out := files[:0]
	for _, f := range files {
		abs := filepath.Join(root, filepath.FromSlash(f))
		dir := filepath.Dir(abs)
		inside, ok := dirs[dir]
		if !ok {
			_, err := realPathInRoot(root, dir)
			inside = err == nil
			dirs[dir] = inside
		}
		if !inside {
			continue
		}
		if info, err := os.Lstat(abs); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			if _, err := realPathInRoot(root, abs); err != nil {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// gitFiles runs `git ls-files` with the repository's command-running
// settings neutralised: a planted .git/config could otherwise make git
// execute arbitrary commands (core.fsmonitor). Command-line -c settings take
// precedence over the repository's config. -z gives raw NUL-separated paths;
// without it git C-quotes non-ASCII names (e.g. "T\341\273\255.md"). In a
// sub-directory of a repo it lists only that directory, relative to it.
// --others --exclude-standard adds untracked files that aren't ignored.
//
// A partial clone's missing blobs (e.g. a skip-worktree .gitignore) make git
// fetch them, running the repository's core.sshCommand or an ext:: remote:
// GIT_NO_LAZY_FETCH and protocol.allow=never (for git < 2.45) stop that.
// A FIFO as .gitignore or core.excludesFile would block git forever, so it
// gets gitTimeout.
func gitFiles(root string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "protocol.allow=never",
		"-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	cmd.WaitDelay = time.Second // don't wait on pipes a killed git's children hold
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var files []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name != "" {
			files = append(files, name)
		}
	}
	return files
}

// walkFiles lists files under root, skipping dotfiles and dot-directories.
func walkFiles(root string) []string {
	var files []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") && p != root {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	return files
}

type scopeKey struct{}

func withScope(ctx context.Context, s scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

// scopeOf returns the request's scope, defaulting to the whole root.
func scopeOf(r *http.Request) scope {
	if s, ok := r.Context().Value(scopeKey{}).(scope); ok {
		return s
	}
	return scope{root: rootDir}
}

// apiHandler serves the read-only API that both the owner and share
// visitors use. Each handler reads the scope from the request context.
func apiHandler() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tree", handleTree)
	mux.HandleFunc("/api/file", handleFile)
	mux.HandleFunc("/api/files", handleFiles)
	mux.HandleFunc("/api/search", handleSearch)
	mux.HandleFunc("/api/recent", handleRecent)
	mux.HandleFunc("/api/backlinks", handleBacklinks)
	mux.HandleFunc("/api/raw", handleRaw)
	mux.HandleFunc("/api/jsonl", handleJSONL)
	mux.HandleFunc("/api/thumb", handleThumb)
	mux.HandleFunc(rawPrefix, handleRawPath)
	return mux
}
