# Changelog

## [Unreleased]


## [v0.31.2] - 2026-12-29

- [security] Opening an untrusted folder could run script with your session and read files outside it: a cloned repository that ships an `.obsidian` folder counted as an Obsidian vault, where raw HTML in notes (such as `<img onerror=…>` in the README) was shown as-is. HTML in notes is now reduced to safe formatting: text markup, colors, tables, `<details>`, pictures, audio, video, and YouTube or Vimeo embeds. Scripts, `<style>`, `<svg>`, forms, custom classes and other iframes are dropped
- [security] Symlinks that lead out of the served folder are no longer followed in the owner's view either (they already weren't in shares and raw files), and search leaves them out. If you relied on such a link, serve the folder it points to instead


## [v0.31.1] - 2026-12-24

- [changed] Searching notes is 3–4× faster and allocates 4–7× less memory per search: files are read into reused buffers, binaries are dropped after their first 512 bytes, plain-ASCII queries no longer lowercase every note with full Unicode rules, and the file list is reused for 3 seconds instead of being rebuilt on every keystroke (sooner when a watched folder changes)


## [v0.31.0] - 2026-12-15

- [security] Opening a Word file (`.docx`) could run script with your session: a `.docx` can carry its own style map that turns its text into any HTML, such as `<img onerror=…>`, and a planted document could, for example, create a passwordless share of everything. Embedded style maps are now ignored and the converted document is reduced to plain document markup (headings, text formatting, lists, tables, links, inline pictures) before it's shown
- [security] Built with Go 1.26.12, which fixes five vulnerabilities in `net/http` and `mime/multipart` (excess CPU and memory on crafted requests)
- [security] A note's headings and ids can no longer take over the viewer's own controls: a heading such as `# Share password` silently changed the Share dialog's password and expiry. Ids in rendered notes and Word files now start with `user-content-` (as on GitHub); `#section` links work as before
- [security] Share links are served only under their canonical address: a link with a different or crafted name before the id redirects to the real one, so a crafted link can't point the share page's requests elsewhere
- [security] A planted `.git` folder could still make RepoView run commands: in a partial clone whose files are missing locally, `git ls-files` fetched them using the repository's own `core.sshCommand`. RepoView now forbids git from fetching or using any transport, and gives it 10 seconds before falling back to a plain folder walk (a named pipe as `.gitignore` used to hang it)
- [security] RepoView refuses to start if its config folder (`REPOVIEW_CONFIG_DIR`, made absolute) is inside the served folder, where the signing secret and share store would be served and could be used to open other password shares
- [security] Updates: the download must come from this repository's GitHub releases, redirects must stay on HTTPS, and downloads are size-capped. The update-check file is kept in the config folder and never in a shared temp folder. Release builds pin their GitHub Actions to exact commits
- [security] A named pipe (FIFO) in a shared folder let a visitor hang requests until the server crashed, and a symlink to `/dev/zero` in a served folder could exhaust memory. Only regular files are opened now
- [security] In a share, a symlink to a dotfile or dot-folder inside the share (`env -> .env`) exposed what dotfile hiding hides. Such links are now hidden too
- [security] Share visitors can no longer keep the machine busy or block the owner: full file lists take one of the 4 heavy-work slots (and are much cheaper), search queries are cut to 32 terms, live-reload connections from share visitors are capped (16 per address, 192 in all, the rest kept for the owner), silent connections are dropped after a minute, and file watches are released when nobody watches the file any more
- [security] Listing a huge folder in a share could exhaust the server's memory when a visitor asked for it many times at once. Share folder listings are now much cheaper and take one of the heavy-work slots
- [security] In the text listing that AI agents get from a share link, file names with line breaks could add lines that looked like RepoView's own instructions. Line breaks, control characters and direction overrides in names are now replaced
- [security] Small planted files could crash RepoView when opened: deeply nested JSON, YAML or JSONL (re-indenting 100 KB produced gigabytes), a markdown table thousands of columns wide, and very large or wide CSVs. Such files are now shown as plain text, CSV tables stop at 10,000 rows, and highlighting stops after 2 seconds (some files kept a CPU core busy for minutes). Rendering runs in at most two slots, each file version is rendered once and cached, and a slow render shows plain text while it finishes
- [security] Thumbnails are made only for images up to ~42 megapixels (decoding a 121-megapixel JPEG used 1.8 GB)
- [fixed] Backlinks in a vault with many same-named notes no longer scan them all for every link, and a note or folder named `constructor` no longer breaks wiki links or the folder tree
- [fixed] Each "Open in editor" left a defunct process behind until RepoView exited
- [added] `--client-ip-header`: which header a proxy on the same machine puts the visitor's address in (default `Cf-Connecting-IP`, for cloudflared). Behind `tailscale serve` or another proxy that passes that header through, set it empty (`--client-ip-header=`) so a client can't pick its own rate-limit address
- [changed] Browsers that have unlocked a password share before can still unlock it while someone floods it with wrong guesses (as with the owner login), and an agent's correct `Authorization: Bearer` password is checked once and remembered for 10 minutes instead of on every request

## [v0.30.0] - 2026-12-03

- [security] An HTML preview's link now opens only that page's own folder and below, without dotfiles. A malicious page could send its preview link elsewhere, and the link used to open every file in the served folder, `.env` and `.git/` included, for 12 hours
- [security] Without a password, RepoView answers only to IP addresses, `localhost`, single-word host names and this machine's name, so a web page can't read your files by pointing its own domain at your machine (DNS rebinding). Use `--allowed-hosts` for other names, e.g. a full Tailscale name
- [fixed] One IP sending wrong passwords could use up a login's 50-attempts budget and lock everyone else out for 15 minutes; attempts refused by the per-IP limit no longer count toward it
- [fixed] Sharing a single file whose name starts with a dot (`.plan.md`) made a link that showed nothing
- [fixed] Live reload of a path spelled with `./` or `//`, a live-reload connection cap that could be exceeded by simultaneous connections, files and folders missing from raw view and shares when serving `/`, and file names that aren't UTF-8 appearing in listings but failing to open (they're now left out)


## [v0.29.1] - 2026-12-03

- [changed] Text files up to 5 MB are now previewed (was 2 MB), so large single-file HTML pages and logs open in the viewer instead of offering only a download


## [v0.29.0] - 2026-12-02

- [added] AI agents and scripts can read share links. Fetched without a browser (curl, an agent's fetch tool), a share link returns its content as text: a file's raw contents, or a markdown list of a folder's files with a link to each. Password shares accept the password as `Authorization: Bearer <password>`, and a locked link tells the agent how to send it, including taking it from a one-click link's `#k=` part. `robots.txt` now allows `/s/` so fetchers that check it follow share links


## [v0.28.0] - 2026-12-01

- [added] Grid view for folders: thumbnails of images and PDF first pages, live previews of HTML pages, and the start of notes and text files, so you can see what's in a folder at a glance. Switch with the list/grid buttons at the right of the listing header or press `v`; the choice is remembered. PDF thumbnails need poppler (`pdftoppm`) installed


## [v0.27.0] - 2026-11-26

- [added] Folder listings can be sorted: click the Name, Size or Modified column header to sort by it, and click again to switch between ascending and descending. Folders stay above files, and the choice is remembered across reloads


## [v0.26.0] - 2026-11-24

- [added] Recent files: a "Recent" section at the top of the sidebar lists the files changed most recently anywhere in the folder, with how long ago, so a file an agent just wrote is one click away. App state in dot-folders (`.obsidian/`, `.claude/`) is left out. It refreshes on its own while the tab is open, and can be collapsed (remembered across reloads)
- [changed] Search is one box: file names and note contents are searched together, with name matches first and notes whose contents match below them. The Files/Contents tabs are gone; `t`, `/` and the search icon all open the same search, which lists recent files before you type, so `t` then `Enter` opens the newest one
- [fixed] In a git repository, search and wiki links now find new files that aren't committed yet (ignored files stay hidden)


## [v0.25.0] - 2026-11-22

- [added] HTML files: an "Open original" button opens the page on its own in a new tab, scripts running, instead of inside the preview frame. It is still sandboxed to an opaque origin, so pages that use cookies, `localStorage` or `fetch` behave as they do in the preview


## [v0.24.2] - 2026-11-19

- [fixed] Obsidian wiki links in Markdown frontmatter values now open the linked file or heading.

## [v0.24.1] - 2026-11-16

- [fixed] Images, video and audio over 2 MB preview again instead of showing "Too large to preview"; the 2 MB limit now applies only to text files, which the server renders


## [v0.24.0] - 2026-11-16

- [added] Share dialog: a one-click link for password shares (the password rides after `#k=` in the link, which browsers never send to the server, and is removed from the address bar once used), plus a "Copy link + password" button that copies both in one message


## [v0.23.1] - 2026-11-16

- [fixed] With password login on, HTML previews load their relative images and stylesheets again, for the owner and in password-protected shares (the sandboxed preview can't send the login cookie, so it now loads from a short-lived signed URL)


## [v0.23.0] - 2026-11-16

- [added] Password login for running RepoView on the internet: set `REPOVIEW_PASSWORD` (or `REPOVIEW_PASSWORD_HASH`) and sign in at `/login`. Sessions last 30 days, and repeated wrong passwords lock that IP out for 15 minutes
- [added] Share links: share any file or folder as `/s/<name>-<id>` with an optional password and an expiry. Visitors see the viewer limited to that item, and the shared-links button in the header lists and revokes them
- [security] Raw HTML/SVG files are served sandboxed, and the live-reload websocket only accepts connections from RepoView's own pages
- [security] Fixed script injection through mermaid diagrams (on theme change) and `<javascript:…>` autolinks in markdown; mermaid and mammoth are pinned with integrity hashes
- [security] Built with Go 1.26.11 and goldmark 1.7.17, which fix known vulnerabilities
- [security] Listing files never runs commands configured in a repository's `.git/config`
- [changed] Files over 2 MB are no longer previewed; you get a download link instead

## [v0.22.1] - 2026-11-16

- [fixed] HTML files can load their own relative assets (images, stylesheets, scripts, CSS `url()`) and link to each other. Raw files are now served from a path-based route, `/_raw/<path>`, so relative URLs resolve against the file's own folder, the same way a browser or Obsidian reads them. The file itself is not modified. Scripts in a previewed page still can't `fetch()` files, because the preview is sandboxed
- [fixed] `index.html` files no longer get redirected to their folder (and a 404) when previewed
- [changed] Unknown `/api/...` URLs return 404 instead of the RepoView page, so broken asset URLs fail visibly. Files in a repo folder named `api/` still open normally. `/api/raw?path=` keeps working
- [changed] Raw file routes no longer serve symlinks that point outside the root folder

## [v0.22.0] - 2026-11-16

- [added] Word documents (`.docx`) render in the browser (headings, formatting, lists, tables, images) using mammoth.js, loaded from a CDN only when you open one; they also get their own file icon. Legacy `.doc` files are not supported yet


## [v0.21.0] - 2026-11-16

- [added] Collapse the sidebar on desktop with the ☰ button or Cmd/Ctrl+\; the state is remembered across reloads

## [v0.20.1] - 2026-11-15

- [added] HTML files (`.html`, `.htm`) get their own file icon in the tree and search results

## [v0.20.0] - 2026-11-15

- [added] Files search (`t`) now finds folders too: they appear in the results with a folder icon and a trailing `/`, and opening one shows the folder view
- [changed] Files search ranks contiguous matches far above scattered letters, especially when the match is in the file or folder's own name, and highlights the whole matched run. A query like `sadora` no longer puts `concepts/Anxiety Disorder.md` near the top
- [fixed] Files with non-ASCII names (e.g. Vietnamese) in git repos showed up in search as octal-escaped, quoted paths like `"T\341\273\255 vi/…"` and couldn't be opened; they now show and open normally

## [v0.19.0] - 2026-11-14

- [added] Installable as a home-screen web app (PWA): web app manifest, app icons, and iOS standalone meta tags, so RepoView on a remote server can be used as a phone notes viewer via "Add to Home Screen"
- [added] Mobile layout respects notch / home-indicator safe areas, and the browser theme color follows the light/dark toggle
- [added] Full-text search across note contents: press `/` or tap the new search icon in the top bar. All words must match (in contents or path), `"quoted phrases"` match exactly, results show matching lines with highlights, and opening a result scrolls to the first hit. `Tab` switches between Files and Contents modes. Backed by a new `GET /api/search` endpoint
- [added] Backlinks: markdown notes show a "Backlinks" section listing notes that link to them via `[[wiki links]]`, `![[embeds]]`, or relative/root-relative markdown links (code blocks ignored), most recently modified first. Clicking one opens it and highlights the link. Backed by a new `GET /api/backlinks` endpoint
- [fixed] Closing the search modal with Escape no longer leaves focus in the hidden input, so `t` works again immediately

## [v0.18.0] - 2026-11-11

- [fixed] `repoview update` no longer fails with "context deadline exceeded" on slow connections: the download no longer has a 60s cap on total time, and instead aborts only if no data arrives for 30s
- [added] `repoview update` shows a live download progress line (`3.1 / 7.4 MB (42%)  65 KB/s`) when run in a terminal; piped or logged output is unchanged

## [v0.17.0] - 2026-05-25

- [fixed] Relative links in folder README.md files now resolve correctly; directory URLs are normalized with a trailing slash so `[./file.md]` resolves to the correct path within the folder instead of the parent

## [v0.16.0] - 2026-05-20

- [added] HTML file rendering: `.html`/`.htm` files now show a rendered Preview (sandboxed iframe) with a Preview/Code toggle, mirroring Markdown/SVG behavior.
- [added] Obsidian wiki-link image embeds: `[[image.png]]`, `[[image.png|300]]` (width), `[[image.png|300x200]]` (width×height), and `[[image.png|alt text]]` now render as inline images resolved via the same fuzzy filename index as wiki links.

## [v0.15.0] - 2026-04-30

- [added] Dark mode toggle with eye-easing warm dark theme (Catppuccin-inspired), persisted via localStorage with OS preference detection as fallback
- [added] Sun/moon toggle button in breadcrumb bar for switching themes
- [changed] Refactored all CSS colors to use CSS custom properties for theme support

## [v0.14.0] - 2026-04-30

- [fixed] Obsidian wiki links inside markdown tables: `[[path\|alias]]` (backslash-escaped pipe, the form Obsidian uses to disambiguate from the table column separator) now parses correctly instead of producing a target with a trailing backslash.

## [v0.13.0] - 2026-04-29

- [added] Page title includes root folder name for easy tab identification

## [v0.12.0] - 2026-04-20

- [added] JSONL (JSON Lines) file viewer with server-side pagination for large files, three view modes (List, Compact, Raw), configurable page size, and malformed JSON error handling
- [added] JSONL pagination controls at both top and bottom of content for easier navigation
- [added] JSONL Compact view: expand/collapse buttons to show full JSON for each row, and "View in List" buttons that jump to specific records in List view with highlighting

## [v0.11.0] - 2026-04-05

- [added] Mobile-friendly responsive design: collapsible sidebar with hamburger menu, touch-optimized layout, full-width panels on small screens
- [added] Resizable outline panel (right sidebar) - drag the left edge to resize
- [fixed] Outline close button now clickable (resize handle no longer overlaps header)
- [fixed] Wiki links with heading anchors now correctly navigate to headings (mixed-case anchors are slugified to match heading IDs)

## [v0.10.0] - 2026-04-05

- [added] Obsidian wiki link support: when serving an Obsidian vault (directory containing `.obsidian/`), `[[wiki links]]` in markdown are converted to clickable links with frontend resolution.

## [v0.9.0] - 2026-04-05

- [added] Mermaid diagram rendering in markdown code blocks (flowcharts, sequence diagrams, class diagrams, etc.)

## [v0.8.0] - 2026-04-05

- [added] Folder listing now displays file size and last modified date

## [v0.7.0] - 2026-04-05

- [added] Inline PDF viewing using the browser's native PDF viewer

## [v0.6.0] - 2026-03-28

- [added] Markdown hard wraps: single newlines are now rendered as `<br>` tags, making line breaks visible in the preview.
- [fixed] Local images in markdown files now render correctly (image src rewritten to use /api/raw endpoint)
- [added] Windows support: release pipeline now builds Windows binaries (amd64/arm64) as .zip archives
- [added] PowerShell install script (`install.ps1`) for Windows one-liner installation
- [fixed] Path separators normalized to forward slashes in all API responses, fixing frontend on Windows
- [fixed] WebSocket file-change notifications now work correctly on Windows (path matching uses forward slashes)
- [fixed] Markdown frontmatter parsing now handles CRLF line endings (common on Windows)
- [fixed] Self-update uses pure Go archive extraction instead of shelling out to `sh`/`tar`, enabling updates on Windows
- [changed] VS Code editor setup URL now links to generic CLI docs instead of macOS-specific page

## [v0.5.1] - 2026-03-15

- [changed] Default port changed from 8080 to 7777 (less commonly used by other services)

## [v0.5.0] - 2026-03-06

- [added] Add "Edit" button with editor selection, open local computer code editors.

## [v0.4.0] - 2026-03-01

- [fixed] Live reload now works when files are added/removed in expanded folders. Fixed two issues: (1) backend now notifies clients watching parent directories, not just exact paths; (2) frontend now re-fetches all expanded directories during refresh so they stay expanded.
- [changed] Improved error messages: "Connection lost" banner now only shows for actual network failures. HTTP errors (e.g., file not found) show specific inline messages instead of the misleading connection error.
- [added] Outline sidebar for markdown files: click "Outline" button (next to Preview/Code toggle) to open a right sidebar with document headings. State persists in localStorage.
- [added] Clickable anchor links on markdown headings: hover over any heading to see the link icon, click to copy the URL with hash. Outline links also update the URL hash.

## [v0.3.1] - 2026-03-01

- [changed] Release script now includes changelog in git tag messages, making them visible on GitHub's tags page

## [v0.3.0] - 2026-03-01

- [added] Add update command and auto-update check
  - `repoview update` command to download and install the latest version
  - `repoview update --check` to check for updates without installing
  - Background update check on startup (at most once per day) with notification when update available
  - Update command shows release notes and link to GitHub release page

## [v0.2.0] - 2026-03-01
- [changed] Folder click behavior: clicking a non-selected folder navigates to it; clicking an already-selected folder toggles expand/collapse. Caret always toggles.
- [added] Active folder highlighting in sidebar when viewing a directory
- [added] Automatically find another port if default port is not available.
- [added] Add connection error banner when API fails

## [v0.1.0] - 2026-03-01

- [changed] Treeview: Clicking on folder icon also trigger collapse/expand of items. This allows easier toggle (wider surface click area).
- [added] CSV row-to-record navigation: click the arrow icon (→) in any table row to jump directly to that record in Records view. The URL updates to `?view=records&r=N` for easy sharing.
- [added] CSV Records view mode: toggle between Table and Records views for CSV files. Records view displays data as vertical cards, making wide CSV files easier to read. URL supports `?view=records` and `?view=records&r=N` for direct linking to specific records.
- [changed] Moved view toggle (Preview/Code, Table/Records) from breadcrumb bar to a new file header bar below the breadcrumb, following GitHub's layout. The file header bar also displays file metadata like size and MIME type for binary files.

## [v0.0.1] - 2026-02-28

- [added] README.md is rendered below directory listings (like GitHub) when present in a directory
- [fixed] Sidebar now scrolls to the active file when using "Go to file" search or navigating to deeply nested files
- [added] SVG files now have a Preview/Code toggle like markdown: preview renders the image inline, code view shows syntax-highlighted SVG source
- [added] Binary file handling: images display inline with preview, non-image binaries show metadata panel with file size, MIME type, and download link
- [added] `/api/raw` endpoint for serving raw file bytes (used for inline `<img>`, `<video>`, `<audio>` tags and downloads)
- [added] Binary detection via `net/http.DetectContentType` — prevents browser hang when opening large binary files
- [changed] Moved "Go to file" button from breadcrumb bar to sidebar, above the file tree, where it's closer to the files it searches
- [added] Markdown raw/preview toggle: switch between rendered preview and syntax-highlighted source code, like GitHub's "Code" / "Preview" tabs
- [added] View state persists in URL via `?view=code` query param (shareable and survives refresh)
- [fixed] Clicking the chevron icon on an expanded folder now collapses it (chevron toggles open/closed, clicking the folder name still navigates)
- [fixed] Fuzzy search now treats spaces as term separators (like GitHub/VSCode): typing "nes agg" matches "nested_aggregation.go" by matching each term independently
- [added] `--host` flag to control bind address (default `127.0.0.1` instead of `0.0.0.0` for safer localhost-only access)
- [fixed] Browser now opens `http://localhost:<port>` instead of `http://0.0.0.0:<port>` which isn't browsable on all OSes
- [added] GitHub Actions release workflow: cross-compiles for macOS and Linux (amd64/arm64) on `v*` tags and uploads tarballs to GitHub Releases
- [added] One-liner install script (`install.sh`) for teammates: detects OS/arch, downloads the right binary, installs to `~/.local/bin`
- [added] Tag-based versioning with ldflags injection and `release.sh` script
- [changed] Show dotfiles and dotfolders (e.g. `.github`, `.gitignore`) in the sidebar file tree
- [added] Pretty-print support for JSON and YAML files: minified/compact files are automatically formatted with proper indentation before syntax highlighting. Gracefully falls back to raw content if parsing fails.
- [added] Dynamic page title: shows `filename - RepoView` when viewing a file, `dirname - RepoView` for subdirectories, and `RepoView` at root
- [added] Playwright browser test suite (`tests/`) with 10 end-to-end tests covering sidebar tree, file viewing (markdown, CSV, code), frontmatter rendering, directory listing, parent navigation, fuzzy search, anchor links, and URL routing
- [added] Single-binary Go server with embedded static files (`go:embed`)
- [added] GitHub-style UI with resizable sidebar and breadcrumb navigation
- [added] Lazy-loading file tree via `/api/tree` endpoint
- [added] Markdown rendering with GitHub-Flavored Markdown (goldmark + GFM extensions)
- [added] CSV rendering to styled HTML tables
- [added] Fuzzy file search modal (press `t`) with custom fuzzysort implementation
- [added] WebSocket-based live reload with fsnotify file watching
- [added] Smart watcher: only watches expanded directories and the currently viewed file
- [added] Flat file listing via `/api/files` (uses `git ls-files` when available)
- [added] Auto-open browser on startup (`-no-browser` flag to disable)
- [fixed] `/api/file` endpoint now returns JSON (`content`, `name`, `path`, `isMarkdown`, `isCSV`) instead of raw HTML, matching the frontend's expected API contract
- [tests] Comprehensive backend test suite (`main_test.go`) with 14 tests covering tree, file, files, safePath, WebSocket, and static file serving
- [tests] Frontend test harness (`static/index_test.html`) covering `esc()`, `escAttr()`, `fuzzysort()`, JSON parsing, keyboard shortcuts, and live API calls
- [tests] Test data files (`testdata/`) for markdown, CSV, plain text, and nested directory scenarios
