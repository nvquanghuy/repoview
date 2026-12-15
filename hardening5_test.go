package main

// Regressions for the second (input-driven) security scan: each test states
// the property it protects.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Listing a planted partial clone must not make git fetch its missing
// blobs: the fetch runs the repository's own core.sshCommand.
func TestGitFiles_NoLazyFetchCommand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "pwned")
	gitIn(t, dir, "init", "-q", ".")
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "a.md"), []byte("hi\n"), 0o644)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=x", "-c", "user.email=x@x", "commit", "-qm", "i")
	blob := gitIn(t, dir, "rev-parse", "HEAD:.gitignore")
	gitIn(t, dir, "update-index", "--skip-worktree", ".gitignore")
	os.Remove(filepath.Join(dir, ".gitignore"))
	os.Remove(filepath.Join(dir, ".git", "objects", blob[:2], blob[2:]))
	gitIn(t, dir, "config", "core.repositoryformatversion", "1")
	gitIn(t, dir, "config", "extensions.partialClone", "origin")
	gitIn(t, dir, "config", "remote.origin.url", "ssh://evil.invalid/x")
	gitIn(t, dir, "config", "remote.origin.promisor", "true")
	gitIn(t, dir, "config", "core.sshCommand", "sh -c 'touch "+marker+"; exit 1' #")
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("y\n"), 0o644)

	listFilesIn(dir)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("listing the folder ran the repository's core.sshCommand")
	}
}

// A FIFO where git reads ignore rules must not hang the listing.
func TestGitFiles_FifoDoesNotHang(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", ".")
	os.WriteFile(filepath.Join(dir, "a.md"), []byte("hi\n"), 0o644)
	if err := syscall.Mkfifo(filepath.Join(dir, ".gitignore"), 0o644); err != nil {
		t.Skip("no FIFOs here:", err)
	}
	defer func(d time.Duration) { gitTimeout = d }(gitTimeout)
	gitTimeout = time.Second
	done := make(chan []string, 1)
	go func() { done <- listFilesIn(dir) }()
	select {
	case files := <-done:
		found := false
		for _, f := range files {
			found = found || f == "a.md"
		}
		if !found {
			t.Fatalf("fallback walk should list a.md, got %v", files)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listing hung on a FIFO")
	}
}

// The config dir (signing secret, share store) must never be inside the
// served folder, where the owner and shares could fetch it.
func TestConfigDir_RefusedInsideServedFolder(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(outside, "link")
	os.Symlink(root, link)
	for dir, inside := range map[string]bool{
		filepath.Join(root, "rvstate"):          true, // doesn't exist yet
		filepath.Join(root, "a", "b"):           true,
		root:                                    true,
		filepath.Join(link, "rvstate"):          true, // through a symlink
		filepath.Join(outside, "repoview"):      false,
		filepath.Join(root+"-sibling", "state"): false,
	} {
		err := checkConfigOutsideRoot(dir, root)
		if (err != nil) != inside {
			t.Errorf("%s: err=%v, want refused=%v", dir, err, inside)
		}
	}

	// A relative REPOVIEW_CONFIG_DIR resolves against the working directory
	// (the default served folder), and startup refuses it.
	t.Chdir(root)
	t.Setenv("REPOVIEW_CONFIG_DIR", "rvstate")
	t.Setenv("REPOVIEW_PASSWORD", "pw")
	if _, err := serverConfigFromEnv(root); err == nil || !strings.Contains(err.Error(), "inside the served folder") {
		t.Fatalf("relative config dir inside the root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "rvstate", "secret")); err == nil {
		t.Fatal("a secret was written into the served folder")
	}
}

// The update-check state lives in the private config dir, is replaced
// atomically (never written through a symlink) and is skipped when there is
// no config dir.
func TestUpdateState_PrivateAndNotFollowed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("REPOVIEW_CONFIG_DIR", dir)
	if got := stateFilePath(); got != filepath.Join(dir, "state.json") {
		t.Fatalf("state path %q", got)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("keep"), 0o600)
	os.Symlink(victim, filepath.Join(dir, "state.json"))
	saveUpdateState(UpdateState{LastUpdateCheck: time.Now()})
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("wrote through a symlink: %q", b)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "state.json")); err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file not replaced with a private file: %v %v", fi, err)
	}

	// A timestamp in the future doesn't silence update checks.
	future, _ := json.Marshal(UpdateState{LastUpdateCheck: time.Now().Add(1000 * time.Hour)})
	os.Remove(filepath.Join(dir, "state.json"))
	os.WriteFile(filepath.Join(dir, "state.json"), future, 0o600)
	if !loadUpdateState().LastUpdateCheck.IsZero() {
		t.Fatal("future LastUpdateCheck accepted")
	}

	// No config dir at all: nothing is read or written (no /tmp fallback).
	t.Setenv("REPOVIEW_CONFIG_DIR", "")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	if got := stateFilePath(); got != "" {
		t.Fatalf("without a config dir the state path should be empty, got %q", got)
	}
	saveUpdateState(UpdateState{LastUpdateCheck: time.Now()}) // must not panic
}

// Release downloads only follow redirects to HTTPS.
func TestDownload_RedirectsStayOnHTTPS(t *testing.T) {
	via := []*http.Request{{URL: &url.URL{Scheme: "https", Host: "github.com"}}}
	if err := httpsOnlyRedirect(&http.Request{URL: &url.URL{Scheme: "http", Host: "evil.example"}}, via); err == nil {
		t.Fatal("redirect to http allowed")
	}
	if err := httpsOnlyRedirect(&http.Request{URL: &url.URL{Scheme: "https", Host: "objects.githubusercontent.com"}}, via); err != nil {
		t.Fatalf("https redirect refused: %v", err)
	}
}

// Downloads and extracted binaries are size-capped.
func TestCopyLimited_CapsSize(t *testing.T) {
	defer func(n int64) { maxReleaseBytes = n }(maxReleaseBytes)
	maxReleaseBytes = 10
	var buf bytes.Buffer
	if err := copyLimited(&buf, strings.NewReader(strings.Repeat("x", 10))); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if err := copyLimited(&buf, strings.NewReader(strings.Repeat("x", 11))); err != errTooLarge {
		t.Fatalf("over the limit: %v", err)
	}
}
