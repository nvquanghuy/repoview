package main

// Thumbnails for the folder listing's grid view: GET /api/thumb?path=<rel>.
//
// Images (JPEG, PNG, GIF) are decoded and scaled down here; PDFs get their
// first page rendered by pdftoppm (poppler) when it is installed. The result
// is always a small JPEG we encode ourselves, so nothing from the file can
// run as script. Other file types get 404 and the grid shows an icon.
//
// Thumbnails are cached on disk under the user cache dir, keyed by the
// file's real path, size and modification time, so an edited file gets a
// fresh one. Generation is limited to a few at a time to bound memory: a
// phone photo decodes to ~50 MB.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	thumbSize    = 480 // longest side, in pixels (2x a grid card)
	thumbQuality = 80  // JPEG quality
	// Go's decoders hold ~15 bytes per pixel for a progressive JPEG, and a
	// grid view asks for many thumbnails at once: 120 MP peaked at 1.8 GB
	// per image.
	thumbMaxPixels = 40 << 20  // refuse to decode images above ~42 megapixels
	thumbMaxBytes  = 200 << 20 // refuse source files above 200 MB
	thumbVersion   = "1"       // bump to invalidate cached thumbnails
	pdfTimeout     = 15 * time.Second
)

var (
	errNoThumb = errors.New("no thumbnail for this file type")
	// thumbSlots bounds concurrent generation (decode memory, pdftoppm processes).
	thumbSlots = make(chan struct{}, 3)
	// thumbCacheDir is where generated thumbnails are kept; "" disables the
	// disk cache. Tests point it at a temp dir.
	thumbCacheDir = defaultThumbCacheDir()
	// pdftoppmPath is looked up once; "" means PDF thumbnails are off.
	pdftoppmPath     string
	pdftoppmLookOnce sync.Once
)

func defaultThumbCacheDir() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "repoview", "thumbs")
}

func pdftoppm() string {
	pdftoppmLookOnce.Do(func() {
		pdftoppmPath, _ = exec.LookPath("pdftoppm")
	})
	return pdftoppmPath
}

// thumbKind says how a file's thumbnail is made, or "" if it has none.
func thumbKind(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif":
		return "image"
	case ".pdf":
		if pdftoppm() != "" {
			return "pdf"
		}
	}
	return ""
}

// handleThumb serves a JPEG thumbnail of the file at ?path=, within the
// request's scope.
func handleThumb(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}
	sc := scopeOf(r)
	p, err := sc.resolve(rel)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	real, err := realPathInRoot(sc.root, p)
	if err != nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	kind := thumbKind(info.Name())
	if kind == "" || info.Size() > thumbMaxBytes {
		http.Error(w, errNoThumb.Error(), http.StatusNotFound)
		return
	}

	key := thumbKey(real, info)
	etag := `"` + key[:32] + `"`
	h := w.Header()
	h.Set("ETag", etag)
	// The URL carries the file's mtime (?v=), so a changed file gets a new
	// URL; "private" keeps share visitors' thumbnails out of shared caches.
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("X-Content-Type-Options", "nosniff")
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	data, err := cachedThumb(r.Context(), key, real, kind)
	if err != nil {
		http.Error(w, "cannot make thumbnail", http.StatusNotFound)
		return
	}
	h.Set("Content-Type", "image/jpeg")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}

func thumbKey(real string, info os.FileInfo) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%d\x00%d\x00%s",
		real, info.Size(), info.ModTime().UnixNano(), thumbSize, thumbVersion)))
	return hex.EncodeToString(sum[:])
}

// cachedThumb returns the thumbnail from the disk cache, making it if needed.
func cachedThumb(ctx context.Context, key, real, kind string) ([]byte, error) {
	var cached string
	if thumbCacheDir != "" {
		cached = filepath.Join(thumbCacheDir, key[:2], key+".jpg")
		if data, err := os.ReadFile(cached); err == nil {
			return data, nil
		}
	}
	select {
	case thumbSlots <- struct{}{}:
		defer func() { <-thumbSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var data []byte
	var err error
	switch kind {
	case "image":
		data, err = imageThumb(real)
	case "pdf":
		data, err = pdfThumb(ctx, real)
	default:
		err = errNoThumb
	}
	if err != nil {
		return nil, err
	}
	if cached != "" && os.MkdirAll(filepath.Dir(cached), 0o700) == nil {
		_ = writeFileAtomic(cached, data, 0o600) // best effort
	}
	return data, nil
}

// imageThumb decodes a JPEG, PNG or GIF and returns a scaled-down JPEG,
// turned upright according to its EXIF orientation.
func imageThumb(path string) ([]byte, error) {
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > thumbMaxPixels {
		return nil, errNoThumb
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var src image.Image
	orientation := 1
	switch format {
	case "jpeg":
		head := make([]byte, 128<<10)
		n, _ := io.ReadFull(f, head)
		orientation = exifOrientation(head[:n])
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		src, err = jpeg.Decode(f)
	case "png":
		src, err = png.Decode(f)
	case "gif":
		src, err = gif.Decode(f) // first frame
	default:
		return nil, errNoThumb
	}
	if err != nil {
		return nil, err
	}
	img := orient(scaleDown(src, thumbSize), orientation)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: thumbQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// pdfThumb renders the first page of a PDF with pdftoppm.
func pdfThumb(ctx context.Context, path string) ([]byte, error) {
	bin := pdftoppm()
	if bin == "" {
		return nil, errNoThumb
	}
	ctx, cancel := context.WithTimeout(ctx, pdfTimeout)
	defer cancel()
	// pdftoppm writes <root>.jpg; not every build can write to stdout.
	tmp, err := os.MkdirTemp("", "repoview-pdfthumb-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	root := filepath.Join(tmp, "page")
	// path is absolute, so it can't be mistaken for an option.
	cmd := exec.CommandContext(ctx, bin,
		"-f", "1", "-l", "1", "-singlefile",
		"-scale-to", strconv.Itoa(thumbSize),
		"-jpeg", "-jpegopt", "quality="+strconv.Itoa(thumbQuality),
		path, root)
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(root + ".jpg")
	if err != nil || len(data) == 0 {
		return nil, errNoThumb
	}
	return data, nil
}

// scaleDown returns src scaled so its longest side is at most max pixels,
// averaging a grid of up to 4x4 samples per output pixel. Images already
// small enough are copied as they are. Transparent areas become white.
func scaleDown(src image.Image, max int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	dw, dh := sw, sh
	if sw > max || sh > max {
		if sw >= sh {
			dw, dh = max, sh*max/sw
		} else {
			dw, dh = sw*max/sh, max
		}
	}
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	fx := float64(sw) / float64(dw)
	fy := float64(sh) / float64(dh)
	nx := clampInt(int(fx+0.999), 1, 4)
	ny := clampInt(int(fy+0.999), 1, 4)
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var r, g, bl, a uint32
			for j := 0; j < ny; j++ {
				sy := b.Min.Y + int((float64(y)+(float64(j)+0.5)/float64(ny))*fy)
				for i := 0; i < nx; i++ {
					sx := b.Min.X + int((float64(x)+(float64(i)+0.5)/float64(nx))*fx)
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r += cr
					g += cg
					bl += cb
					a += ca
				}
			}
			n := uint32(nx * ny)
			r, g, bl, a = r/n, g/n, bl/n, a/n
			// Composite premultiplied colour over white.
			wht := 0xffff - a
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((r + wht) >> 8), G: uint8((g + wht) >> 8),
				B: uint8((bl + wht) >> 8), A: 0xff,
			})
		}
	}
	return dst
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// orient applies an EXIF orientation (1-8) to img.
func orient(img *image.RGBA, o int) *image.RGBA {
	if o < 2 || o > 8 {
		return img
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var dx, dy int
			switch o {
			case 2: // mirrored horizontally
				dx, dy = w-1-x, y
			case 3: // rotated 180
				dx, dy = w-1-x, h-1-y
			case 4: // mirrored vertically
				dx, dy = x, h-1-y
			case 5: // transposed
				dx, dy = y, x
			case 6: // rotate 90 clockwise
				dx, dy = h-1-y, x
			case 7: // transversed
				dx, dy = h-1-y, w-1-x
			case 8: // rotate 90 counter-clockwise
				dx, dy = y, w-1-x
			}
			dst.SetRGBA(dx, dy, img.RGBAAt(x, y))
		}
	}
	return dst
}

// exifOrientation reads the EXIF orientation tag from the start of a JPEG,
// returning 1 (upright) when there is none or it can't be parsed.
func exifOrientation(b []byte) int {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 1
	}
	i := 2
	for i+4 <= len(b) {
		if b[i] != 0xFF {
			return 1
		}
		marker := b[i+1]
		if marker == 0xD8 || (marker >= 0xD0 && marker <= 0xD7) || marker == 0x01 {
			i += 2
			continue
		}
		if marker == 0xDA || marker == 0xD9 { // start of scan / end: no more headers
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(b[i+2:]))
		if segLen < 2 {
			return 1
		}
		start, end := i+4, i+2+segLen
		if end > len(b) {
			end = len(b)
		}
		if marker == 0xE1 && end-start > 6 && string(b[start:start+6]) == "Exif\x00\x00" {
			return tiffOrientation(b[start+6 : end])
		}
		i += 2 + segLen
	}
	return 1
}

func tiffOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	ifd := int(bo.Uint32(t[4:]))
	if ifd < 8 || ifd+2 > len(t) {
		return 1
	}
	n := int(bo.Uint16(t[ifd:]))
	for k := 0; k < n; k++ {
		e := ifd + 2 + k*12
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:]) == 0x0112 {
			v := int(bo.Uint16(t[e+8:]))
			if v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}
