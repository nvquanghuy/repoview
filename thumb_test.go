package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// useThumbCache points the thumbnail disk cache at a fresh temp dir.
func useThumbCache(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := thumbCacheDir
	thumbCacheDir = dir
	t.Cleanup(func() { thumbCacheDir = old })
	return dir
}

func getThumb(t *testing.T, rel string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/thumb?path="+url.QueryEscape(rel), nil)
	w := httptest.NewRecorder()
	handleThumb(w, req)
	return w
}

// writePNG writes a w x h PNG whose left half is red and right half blue.
func writePNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{255, 0, 0, 255}
			if x >= w/2 {
				c = color.RGBA{0, 0, 255, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// jpegWithOrientation encodes a w x h JPEG and inserts an EXIF APP1 segment
// carrying the given orientation right after SOI.
func jpegWithOrientation(t *testing.T, w, h, orientation int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	// TIFF header (big endian), IFD0 at offset 8 with one entry: 0x0112 SHORT 1.
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08")
	tiff = binary.BigEndian.AppendUint16(tiff, 1)
	tiff = binary.BigEndian.AppendUint16(tiff, 0x0112)
	tiff = binary.BigEndian.AppendUint16(tiff, 3)
	tiff = binary.BigEndian.AppendUint32(tiff, 1)
	tiff = binary.BigEndian.AppendUint16(tiff, uint16(orientation))
	tiff = append(tiff, 0, 0, 0, 0, 0, 0) // value padding + next IFD = 0
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := []byte{0xFF, 0xE1}
	seg = binary.BigEndian.AppendUint16(seg, uint16(len(payload)+2))
	seg = append(seg, payload...)
	b := buf.Bytes()
	return append(append(append([]byte{}, b[:2]...), seg...), b[2:]...)
}

func decodeJPEG(t *testing.T, body []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("not a JPEG: %v", err)
	}
	return img
}

func TestThumb_PNGIsScaledToJPEG(t *testing.T) {
	dir := t.TempDir()
	setRoot(t, dir)
	useThumbCache(t)
	writePNG(t, filepath.Join(dir, "wide.png"), 1200, 600)

	w := getThumb(t, "wide.png")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q", ct)
	}
	img := decodeJPEG(t, w.Body.Bytes())
	if b := img.Bounds(); b.Dx() != thumbSize || b.Dy() != thumbSize/2 {
		t.Errorf("thumbnail is %dx%d, want %dx%d", b.Dx(), b.Dy(), thumbSize, thumbSize/2)
	}
	// Colours survive: left red, right blue.
	if r, _, b, _ := img.At(10, 10).RGBA(); r>>8 < 200 || b>>8 > 60 {
		t.Errorf("left pixel not red: r=%d b=%d", r>>8, b>>8)
	}
	if r, _, b, _ := img.At(thumbSize-10, 10).RGBA(); b>>8 < 200 || r>>8 > 60 {
		t.Errorf("right pixel not blue: r=%d b=%d", r>>8, b>>8)
	}
}

func TestThumb_SmallImageNotUpscaled(t *testing.T) {
	dir := t.TempDir()
	setRoot(t, dir)
	useThumbCache(t)
	writePNG(t, filepath.Join(dir, "dot.png"), 1, 1)
	w := getThumb(t, "dot.png")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if b := decodeJPEG(t, w.Body.Bytes()).Bounds(); b.Dx() != 1 || b.Dy() != 1 {
		t.Errorf("1x1 image became %dx%d", b.Dx(), b.Dy())
	}
}

func TestThumb_JPEGExifOrientationApplied(t *testing.T) {
	dir := t.TempDir()
	setRoot(t, dir)
	useThumbCache(t)
	// Stored landscape 800x400, orientation 6 = rotate 90° clockwise to view.
	if err := os.WriteFile(filepath.Join(dir, "phone.jpg"), jpegWithOrientation(t, 800, 400, 6), 0o644); err != nil {
		t.Fatal(err)
	}
	w := getThumb(t, "phone.jpg")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if b := decodeJPEG(t, w.Body.Bytes()).Bounds(); b.Dx() != 240 || b.Dy() != 480 {
		t.Errorf("thumbnail is %dx%d, want upright 240x480", b.Dx(), b.Dy())
	}
}

func TestExifOrientation(t *testing.T) {
	for o := 1; o <= 8; o++ {
		if got := exifOrientation(jpegWithOrientation(t, 4, 4, o)); got != o {
			t.Errorf("orientation %d read as %d", o, got)
		}
	}
	plain := jpegWithOrientation(t, 4, 4, 1)
	if got := exifOrientation(plain[:3]); got != 1 {
		t.Errorf("truncated: %d", got)
	}
	if got := exifOrientation([]byte("not a jpeg")); got != 1 {
		t.Errorf("garbage: %d", got)
	}
}

func TestOrient_Rotations(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	src.SetRGBA(0, 0, color.RGBA{255, 0, 0, 255}) // top-left marker
	cases := []struct {
		o          int
		w, h, x, y int // expected size and where the marker lands
	}{
		{1, 3, 2, 0, 0}, {2, 3, 2, 2, 0}, {3, 3, 2, 2, 1}, {4, 3, 2, 0, 1},
		{5, 2, 3, 0, 0}, {6, 2, 3, 1, 0}, {7, 2, 3, 1, 2}, {8, 2, 3, 0, 2},
	}
	for _, c := range cases {
		got := orient(src, c.o)
		if b := got.Bounds(); b.Dx() != c.w || b.Dy() != c.h {
			t.Errorf("o=%d: size %dx%d, want %dx%d", c.o, b.Dx(), b.Dy(), c.w, c.h)
			continue
		}
		if got.RGBAAt(c.x, c.y).R != 255 {
			t.Errorf("o=%d: marker not at (%d,%d)", c.o, c.x, c.y)
		}
	}
}

func TestThumb_CachedOnDiskAndRevalidates(t *testing.T) {
	dir := t.TempDir()
	setRoot(t, dir)
	cache := useThumbCache(t)
	p := filepath.Join(dir, "a.png")
	writePNG(t, p, 100, 100)

	first := getThumb(t, "a.png")
	if first.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", first.Code)
	}
	files, _ := filepath.Glob(filepath.Join(cache, "*", "*.jpg"))
	if len(files) != 1 {
		t.Fatalf("expected 1 cached thumbnail, found %d", len(files))
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}

	req := httptest.NewRequest("GET", "/api/thumb?path=a.png", nil)
	req.Header.Set("If-None-Match", etag)
	w := httptest.NewRecorder()
	handleThumb(w, req)
	if w.Code != http.StatusNotModified {
		t.Errorf("conditional GET: %d, want 304", w.Code)
	}

	// Changing the file changes the key.
	writePNG(t, p, 50, 100)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	second := getThumb(t, "a.png")
	if second.Header().Get("ETag") == etag {
		t.Error("ETag unchanged after the file changed")
	}
	if b := decodeJPEG(t, second.Body.Bytes()).Bounds(); b.Dx() != 50 {
		t.Errorf("stale thumbnail served: width %d", b.Dx())
	}
}

func TestThumb_PDFFirstPage(t *testing.T) {
	if pdftoppm() == "" {
		t.Skip("pdftoppm not installed")
	}
	setRoot(t, "testdata")
	useThumbCache(t)
	w := getThumb(t, "test.pdf")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	b := decodeJPEG(t, w.Body.Bytes()).Bounds()
	if b.Dx() > thumbSize || b.Dy() > thumbSize || (b.Dx() != thumbSize && b.Dy() != thumbSize) {
		t.Errorf("PDF thumbnail is %dx%d", b.Dx(), b.Dy())
	}
}

func TestThumb_RejectsOtherTypesAndBadPaths(t *testing.T) {
	setRoot(t, "testdata")
	useThumbCache(t)
	for rel, want := range map[string]int{
		"hello.md":         http.StatusNotFound,
		"missing.png":      http.StatusNotFound,
		"subdir":           http.StatusNotFound,
		"icon.svg":         http.StatusNotFound, // the browser draws SVGs itself
		"../main.go":       http.StatusBadRequest,
		"../../etc/passwd": http.StatusBadRequest,
	} {
		if w := getThumb(t, rel); w.Code != want {
			t.Errorf("%s: got %d, want %d", rel, w.Code, want)
		}
	}
	if w := getThumb(t, ""); w.Code != http.StatusBadRequest {
		t.Errorf("empty path: %d", w.Code)
	}
}

func TestThumb_CorruptImageIs404(t *testing.T) {
	dir := t.TempDir()
	setRoot(t, dir)
	useThumbCache(t)
	os.WriteFile(filepath.Join(dir, "broken.jpg"), []byte("\xff\xd8 not really"), 0o644)
	if w := getThumb(t, "broken.jpg"); w.Code != http.StatusNotFound {
		t.Errorf("corrupt image: %d", w.Code)
	}
}

func TestTree_MarksThumbsAndHTMLPreviews(t *testing.T) {
	setRoot(t, "testdata")
	req := httptest.NewRequest("GET", "/api/tree", nil)
	w := httptest.NewRecorder()
	handleTree(w, req)
	var entries []TreeEntry
	if err := json.NewDecoder(w.Body).Decode(&entries); err != nil {
		t.Fatal(err)
	}
	byName := map[string]TreeEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if !byName["pixel.png"].Thumb || !byName["test.pdf"].Thumb && pdftoppm() != "" {
		t.Error("pixel.png and test.pdf should have thumbnails")
	}
	if byName["hello.md"].Thumb || byName["subdir"].Thumb {
		t.Error("markdown files and folders have no server thumbnail")
	}
	if got := byName["sample.html"].PreviewURL; got != "/_raw/sample.html" {
		t.Errorf("sample.html previewURL = %q", got)
	}
	if byName["hello.md"].PreviewURL != "" {
		t.Error("only HTML files get a previewURL")
	}
}

func TestThumb_ShareScoped(t *testing.T) {
	e := newAuthEnv(t)
	useThumbCache(t)
	writePNG(t, filepath.Join(e.root, "subdir", "in.png"), 10, 10)
	writePNG(t, filepath.Join(e.root, "out.png"), 10, 10)
	os.WriteFile(filepath.Join(e.root, "subdir", "page.html"), []byte("<p>hi</p>"), 0o644)

	anon := e.client()
	if r := e.get(anon, "/api/thumb?path=out.png"); r.code != http.StatusUnauthorized {
		t.Errorf("anonymous thumb: %d", r.code)
	}
	owner := e.client()
	e.login(owner)
	if r := e.get(owner, "/api/thumb?path=out.png"); r.code != http.StatusOK {
		t.Errorf("owner thumb: %d", r.code)
	}

	sh := e.createShare(owner, "subdir", "pw", 0)
	bob := e.client()
	e.unlockShare(bob, sh, "pw")
	if r := e.get(bob, sh.URL+"/api/thumb?path=in.png"); r.code != http.StatusOK {
		t.Errorf("share thumb inside: %d", r.code)
	}
	for _, p := range []string{"../out.png", "..%2fout.png", "/out.png"} {
		if r := e.get(bob, sh.URL+"/api/thumb?path="+p); r.code == http.StatusOK {
			t.Errorf("share thumb %q escaped the share", p)
		}
	}
	// HTML previews in a share's tree carry a token URL under the share,
	// since the sandboxed preview frame can't send cookies.
	r := e.get(bob, sh.URL+"/api/tree")
	var entries []TreeEntry
	if err := json.Unmarshal([]byte(r.body), &entries); err != nil {
		t.Fatalf("share tree: %d %v", r.code, err)
	}
	var preview string
	for _, en := range entries {
		if en.Name == "page.html" {
			preview = en.PreviewURL
		}
	}
	if !strings.HasPrefix(preview, sh.URL+previewPrefix) {
		t.Fatalf("share previewURL = %q", preview)
	}
	if r := e.get(e.client(), preview); r.code != http.StatusOK || !strings.Contains(r.body, "hi") {
		t.Errorf("preview URL without cookies: %d", r.code)
	}
}
