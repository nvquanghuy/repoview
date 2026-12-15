package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	repoOwner   = "nvquanghuy"
	repoName    = "repoview"
	releasesURL = "https://api.github.com/repos/nvquanghuy/repoview/releases/latest"
	// Release assets must come from this repository's releases.
	releaseDownloadPrefix = "https://github.com/nvquanghuy/repoview/releases/download/"
	checkInterval         = 24 * time.Hour
)

// Release represents a GitHub release.
type Release struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// UpdateState tracks update check timing.
type UpdateState struct {
	LastUpdateCheck time.Time `json:"lastUpdateCheck"`
}

// runUpdate handles the "update" subcommand.
func runUpdate(args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	checkOnly := fs.Bool("check", false, "check for updates without installing")
	fs.Parse(args)

	// Get executable path early to show the user
	execPath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: cannot determine executable path: %v\n", err)
		os.Exit(1)
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: cannot resolve symlinks: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Current version: v%s\n", version)
	fmt.Printf("Executable: %s\n", execPath)
	fmt.Println()

	fmt.Println("Checking for updates...")
	release, err := checkLatestVersion()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error checking for updates: %v\n", err)
		os.Exit(1)
	}

	cmp := compareVersions(version, release.Version)
	if cmp >= 0 {
		fmt.Println("You're up to date!")
		return
	}

	fmt.Printf("Update available: v%s → %s\n", version, release.Version)

	if release.URL != "" {
		fmt.Printf("Details: %s\n", release.URL)
	}

	if release.Notes != "" {
		fmt.Println("\nRelease notes:")
		fmt.Println(release.Notes)
	}

	if *checkOnly {
		fmt.Println("\nRun 'repoview update' to install the update.")
		return
	}

	fmt.Printf("\nDownloading %s...\n", release.Version)
	var progressOut io.Writer
	if isTerminal(os.Stdout) {
		progressOut = os.Stdout
	}
	if err := selfUpdate(release.DownloadURL, progressOut); err != nil {
		fmt.Fprintf(os.Stderr, "Error updating: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Successfully updated %s to %s!\n", execPath, release.Version)
}

// ReleaseInfo contains information about a GitHub release.
type ReleaseInfo struct {
	Version     string
	DownloadURL string
	Notes       string
	URL         string
}

// checkLatestVersion queries the GitHub API for the latest release.
func checkLatestVersion() (*ReleaseInfo, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(releasesURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var release Release
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, fmt.Errorf("failed to parse release: %w", err)
	}

	info := &ReleaseInfo{
		Version: release.TagName,
		Notes:   strings.TrimSpace(release.Body),
		URL:     release.HTMLURL,
	}

	// Find the right asset for this OS/arch
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	assetName := fmt.Sprintf("repoview-%s-%s%s", runtime.GOOS, runtime.GOARCH, ext)
	for _, asset := range release.Assets {
		if asset.Name == assetName {
			if !strings.HasPrefix(asset.BrowserDownloadURL, releaseDownloadPrefix) {
				return info, fmt.Errorf("unexpected download URL %q", asset.BrowserDownloadURL)
			}
			info.DownloadURL = asset.BrowserDownloadURL
			return info, nil
		}
	}

	return info, fmt.Errorf("no binary found for %s/%s", runtime.GOOS, runtime.GOARCH)
}

// compareVersions compares two semver strings.
// Returns -1 if a < b, 0 if a == b, 1 if a > b.
func compareVersions(a, b string) int {
	// Strip leading 'v' if present
	a = strings.TrimPrefix(a, "v")
	b = strings.TrimPrefix(b, "v")

	// Handle dev version
	if a == "dev" {
		return -1
	}
	if b == "dev" {
		return 1
	}

	partsA := strings.Split(a, ".")
	partsB := strings.Split(b, ".")

	maxLen := len(partsA)
	if len(partsB) > maxLen {
		maxLen = len(partsB)
	}

	for i := 0; i < maxLen; i++ {
		var numA, numB int
		if i < len(partsA) {
			numA, _ = strconv.Atoi(partsA[i])
		}
		if i < len(partsB) {
			numB, _ = strconv.Atoi(partsB[i])
		}

		if numA < numB {
			return -1
		}
		if numA > numB {
			return 1
		}
	}

	return 0
}

// binaryName returns the expected binary name for the current OS.
func binaryName() string {
	if runtime.GOOS == "windows" {
		return "repoview.exe"
	}
	return "repoview"
}

// downloadIdleTimeout is how long a download may go without receiving any
// bytes before it is abandoned. There is deliberately no cap on the total
// transfer time, so slow-but-progressing connections still complete.
const downloadIdleTimeout = 30 * time.Second

var errDownloadStalled = errors.New("download stalled")

// newDownloadClient returns a client that bounds connecting (dial and TLS,
// via DefaultTransport) and waiting for response headers, but not the body.
// Redirects (GitHub sends release downloads to its CDN) must stay on HTTPS.
func newDownloadClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t, CheckRedirect: httpsOnlyRedirect}
}

func httpsOnlyRedirect(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect to %s", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

// maxReleaseBytes bounds a release download and the binary extracted from
// it (the binary is ~15 MB), so a bad response can't fill the disk.
var maxReleaseBytes int64 = 200 << 20

var errTooLarge = errors.New("larger than expected for a repoview release")

// copyLimited copies at most maxReleaseBytes, failing if src has more.
func copyLimited(dst io.Writer, src io.Reader) error {
	n, err := io.Copy(dst, io.LimitReader(src, maxReleaseBytes+1))
	if err != nil {
		return err
	}
	if n > maxReleaseBytes {
		return errTooLarge
	}
	return nil
}

// download streams url into dst, failing only if no data arrives for idle.
// If p is non-nil, it is fed the bytes as they arrive to report progress.
func download(client *http.Client, url string, dst io.Writer, idle time.Duration, p *progress) error {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	timer := time.AfterFunc(idle, func() {
		cancel(fmt.Errorf("%w: no data received for %s", errDownloadStalled, idle))
	})
	defer timer.Stop()

	// Prefer the stall cause over the generic "context canceled" error.
	wrap := func(err error) error {
		if cause := context.Cause(ctx); errors.Is(cause, errDownloadStalled) {
			return cause
		}
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return wrap(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}

	body := &idleResetReader{r: resp.Body, timer: timer, idle: idle}
	if p != nil {
		p.total = resp.ContentLength
		dst = io.MultiWriter(dst, p)
	}
	err = copyLimited(dst, body)
	if p != nil {
		p.finish()
	}
	if err != nil {
		return wrap(err)
	}
	return nil
}

// progressInterval limits how often the progress line is redrawn.
const progressInterval = 200 * time.Millisecond

// progress is an io.Writer that counts bytes and redraws a single
// progress line on out (meant to be a terminal) as they arrive.
type progress struct {
	out   io.Writer
	total int64 // -1 when the server didn't send Content-Length
	done  int64
	now   func() time.Time
	start time.Time
	last  time.Time
}

func newProgress(out io.Writer) *progress {
	return &progress{out: out, total: -1, now: time.Now}
}

func (p *progress) Write(b []byte) (int, error) {
	t := p.now()
	if p.start.IsZero() {
		p.start = t
	}
	p.done += int64(len(b))
	if t.Sub(p.last) >= progressInterval {
		p.last = t
		p.draw(t)
	}
	return len(b), nil
}

// finish draws the final state and ends the line.
func (p *progress) finish() {
	if p.start.IsZero() {
		return // nothing was received; leave no stray line
	}
	p.draw(p.now())
	fmt.Fprintln(p.out)
}

func (p *progress) draw(t time.Time) {
	// \r returns to the line start; \x1b[K clears leftovers from a longer line.
	fmt.Fprintf(p.out, "\r  %s\x1b[K", formatProgress(p.done, p.total, t.Sub(p.start)))
}

// formatProgress renders e.g. "3.1 / 7.4 MB (42%)  65 KB/s".
// total < 0 means unknown size, in which case only bytes so far are shown.
func formatProgress(done, total int64, elapsed time.Duration) string {
	var s string
	if total > 0 {
		s = fmt.Sprintf("%s / %s (%d%%)", formatMB(done), formatBytes(total), done*100/total)
	} else {
		s = formatBytes(done)
	}
	if elapsed > 0 {
		s += "  " + formatBytes(int64(float64(done)/elapsed.Seconds())) + "/s"
	}
	return s
}

// formatMB renders n in megabytes without a unit, to pair with formatBytes(total).
func formatMB(n int64) string {
	return fmt.Sprintf("%.1f", float64(n)/(1<<20))
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// isTerminal reports whether f is an interactive terminal (not a pipe or file).
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// idleResetReader pushes back the stall timer every time bytes arrive.
type idleResetReader struct {
	r     io.Reader
	timer *time.Timer
	idle  time.Duration
}

func (ir *idleResetReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 {
		ir.timer.Reset(ir.idle)
	}
	return n, err
}

// selfUpdate downloads and installs a new version.
// If progressOut is non-nil, a live progress line is drawn on it.
func selfUpdate(downloadURL string, progressOut io.Writer) error {
	// Get path to current executable
	execPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot determine executable path: %w", err)
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		return fmt.Errorf("cannot resolve symlinks: %w", err)
	}

	// Create temp file for the archive
	suffix := ".tar.gz"
	if runtime.GOOS == "windows" {
		suffix = ".zip"
	}
	tmpArchive, err := os.CreateTemp("", "repoview-*"+suffix)
	if err != nil {
		return fmt.Errorf("cannot create temp file: %w", err)
	}
	tmpArchivePath := tmpArchive.Name()
	defer os.Remove(tmpArchivePath)

	var p *progress
	if progressOut != nil {
		p = newProgress(progressOut)
	}
	if err := download(newDownloadClient(), downloadURL, tmpArchive, downloadIdleTimeout, p); err != nil {
		tmpArchive.Close()
		return fmt.Errorf("download failed: %w", err)
	}
	tmpArchive.Close()

	// Extract the binary from archive
	tmpDir, err := os.MkdirTemp("", "repoview-extract-*")
	if err != nil {
		return fmt.Errorf("cannot create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if runtime.GOOS == "windows" {
		if err := extractZip(tmpArchivePath, tmpDir); err != nil {
			return fmt.Errorf("extraction failed: %w", err)
		}
	} else {
		if err := extractTarGz(tmpArchivePath, tmpDir); err != nil {
			return fmt.Errorf("extraction failed: %w", err)
		}
	}

	// Find the binary in extracted files
	newBinaryPath := filepath.Join(tmpDir, binaryName())
	if _, err := os.Stat(newBinaryPath); err != nil {
		return fmt.Errorf("binary not found in archive: %w", err)
	}

	// On Windows, the running executable is locked, so we rename it to .old
	// instead of .backup (the .old file is cleaned up on next run).
	backupPath := execPath + ".old"
	// Clean up any leftover .old file from a previous update
	os.Remove(backupPath)

	if err := os.Rename(execPath, backupPath); err != nil {
		return fmt.Errorf("cannot create backup: %w", err)
	}

	// Move new binary to executable path
	if err := copyFile(newBinaryPath, execPath); err != nil {
		// Try to restore backup
		os.Rename(backupPath, execPath)
		return fmt.Errorf("cannot install new binary: %w", err)
	}

	// Set executable permissions (no-op on Windows, but harmless)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(execPath, 0755); err != nil {
			// Try to restore backup
			os.Remove(execPath)
			os.Rename(backupPath, execPath)
			return fmt.Errorf("cannot set permissions: %w", err)
		}
	}

	// Remove backup (may fail on Windows if still running; cleaned up next time)
	os.Remove(backupPath)

	return nil
}

// extractTarGz extracts a .tar.gz file to a directory using pure Go.
func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Only extract regular files
		if hdr.Typeflag != tar.TypeReg {
			continue
		}

		// Use only the base name to avoid path traversal
		outPath := filepath.Join(destDir, filepath.Base(hdr.Name))
		out, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode))
		if err != nil {
			return err
		}
		if err := copyLimited(out, tr); err != nil {
			out.Close()
			return err
		}
		out.Close()
	}
	return nil
}

// extractZip extracts a .zip file to a directory.
func extractZip(archivePath, destDir string) error {
	r, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer r.Close()

	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}

		// Use only the base name to avoid path traversal
		outPath := filepath.Join(destDir, filepath.Base(f.Name))
		rc, err := f.Open()
		if err != nil {
			return err
		}

		out, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode())
		if err != nil {
			rc.Close()
			return err
		}
		if err := copyLimited(out, rc); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		out.Close()
		rc.Close()
	}
	return nil
}

// copyFile copies a file from src to dst.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}

	return out.Close()
}

// cleanupOldBinary removes leftover .old files from a previous update (Windows).
func cleanupOldBinary() {
	execPath, err := os.Executable()
	if err != nil {
		return
	}
	os.Remove(execPath + ".old")
}

// maybeCheckForUpdates runs an update check in the background if enough time has passed.
func maybeCheckForUpdates() {
	cleanupOldBinary()
	go func() {
		state := loadUpdateState()
		if time.Since(state.LastUpdateCheck) < checkInterval {
			return
		}

		release, err := checkLatestVersion()
		if err != nil {
			return
		}

		if compareVersions(version, release.Version) < 0 {
			fmt.Fprintf(os.Stderr, "\nUpdate available: v%s → %s\n", version, release.Version)
			if release.URL != "" {
				fmt.Fprintf(os.Stderr, "Details: %s\n", release.URL)
			}
			fmt.Fprintf(os.Stderr, "Run 'repoview update' to upgrade.\n\n")
		}

		state.LastUpdateCheck = time.Now()
		saveUpdateState(state)
	}()
}

// stateFilePath returns the path to the state file.
// This is a variable so it can be overridden in tests.
// "" means there's nowhere private to keep it (no config dir): skip it
// rather than fall back to a shared directory such as /tmp, where another
// user could plant a symlink for us to write through.
var stateFilePath = func() string {
	dir, err := configDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "state.json")
}

// loadUpdateState loads the update state from disk.
func loadUpdateState() UpdateState {
	var state UpdateState
	path := stateFilePath()
	if path == "" {
		return state
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	json.Unmarshal(data, &state)
	// A check "in the future" (clock change, tampered file) would silence
	// update notices indefinitely.
	if state.LastUpdateCheck.After(time.Now()) {
		state.LastUpdateCheck = time.Time{}
	}
	return state
}

// saveUpdateState saves the update state to disk.
func saveUpdateState(state UpdateState) {
	path := stateFilePath()
	if path == "" {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	data, err := json.Marshal(state)
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, data, 0o600) // replaces a symlink rather than writing through it
}
