# Folder grid view (thumbnails)

The folder listing has two views: the list (name, size, modified) and a grid
of cards that preview each file, so a folder of scans, photos and notes can
be skimmed without opening every file. A two-button switch at the right of
the listing header toggles them, and `v` does the same whenever a folder
listing is on screen (not while typing in an input). The choice is kept in
`localStorage` (`dirView`); sorting (`dirSort`) applies to both views.

## Decisions

- **Folders are compact tiles, files are cards.** Folders have nothing to
  preview, so they get one-line tiles in their own grid above the files;
  the space goes to the previews.
- **Thumbnails are made on the server.** A folder of phone photos is tens of
  MB each; sending those to the browser to shrink would make the grid
  unusable on a phone. `/api/thumb` returns a ~480px JPEG instead.
- **Only what we can encode ourselves.** The endpoint decodes JPEG, PNG and
  GIF with the Go standard library and renders the first page of a PDF with
  `pdftoppm` (poppler) when it is on `PATH`. The output is always a JPEG we
  encoded, never the file's own bytes, so nothing in a file can run as
  script. No new Go dependencies; no cgo.
- **The browser does the rest.** Each card picks the cheapest preview that
  works:

  | File | Preview |
  |---|---|
  | `thumb: true` in `/api/tree` (JPEG/PNG/GIF, PDF with poppler) | `<img>` from `/api/thumb?path=…&v=<mtime>` |
  | SVG, WebP, AVIF, BMP, ICO, or an image the server couldn't decode, ≤ 5 MB | `<img>` from `/_raw/` |
  | HTML ≤ 1 MB | the same sandboxed iframe as the file view (`sandbox="allow-scripts"`, `previewURL` from `/api/tree`), drawn at 4× and scaled to 25%, no pointer events, not focusable |
  | Text and code (md, txt, csv, json, yaml, go, py, …) | the first 2 KB from `/_raw/` with a `Range` header, Markdown frontmatter dropped, loaded when the card scrolls near the viewport |
  | Anything else | the file-type icon, large |

- **EXIF orientation is applied**, since phone JPEGs are usually stored
  sideways. The parser reads only IFD0's orientation tag from the first
  128 KB.

## `/api/thumb`

- Registered in `apiHandler()`, so share visitors get thumbnails of files in
  their share. It resolves through `scopeOf(r).resolve` and then
  `realPathInRoot`, like `/_raw/`: traversal is 400, files outside the scope
  (including through symlinks) are 404.
- 404 for folders, unsupported types, undecodable files, files over 200 MB
  and images over ~125 megapixels. The grid falls back as in the table.
- Caching: thumbnails are written to `<user cache dir>/repoview/thumbs/`,
  keyed by SHA-256 of (real path, size, mtime, size setting, version). An
  edited file gets a new key and a new `?v=` URL. Responses carry an ETag and
  `Cache-Control: private, max-age=86400`. The cache is never pruned;
  entries are ~20–60 KB each.
- At most 3 thumbnails are generated at once (`thumbSlots`): decoding a
  phone photo takes ~50 MB, and each PDF is a `pdftoppm` process (15 s
  timeout, killed with the request).

`/api/tree` gains two fields per file: `thumb` (the server can make a
thumbnail) and `previewURL` (HTML files only: the URL the preview iframe
loads, a capability URL when login is on; see
[public-access-and-sharing.md](public-access-and-sharing.md#html-previews-capability-urls)).

## Known limitations

- No HEIC or WebP thumbnails on the server. WebP shows from the raw file
  when small; HEIC shows an icon.
- PDF thumbnails need poppler-utils installed on the machine running
  repoview.
- Each HTML card is a live page with its scripts running. Folders with many
  heavy pages may be slow; the 1 MB cap and `loading="lazy"` limit this.

## Tests

- `thumb_test.go`: scaling and colours, no upscaling, EXIF orientation (all
  8 values and the parser), cache and ETag/304, invalidation on change, PDF
  (skipped without poppler), rejected types and paths, corrupt images, the
  tree's `thumb`/`previewURL` fields, and share scoping (including a share's
  HTML preview URL working without cookies).
- `tests/repoview.spec.ts` › "Directory grid view": the toggle and its
  persistence, each kind of preview, the fallback from a failed thumbnail to
  the raw image, cards navigating, `v` (and not while typing), sorting in
  the grid, and PDF thumbnails loading.
