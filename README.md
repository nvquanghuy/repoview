# RepoView

A lightweight, single-binary local folder viewer that replicates the GitHub UI for browsing files, rendering Markdown, and viewing CSV data.

![repoview-demo](https://github.com/user-attachments/assets/940a295f-bbc4-4949-b1a1-770f39781b2c)

## Why

I noticed my marketing team, when working with Claude Code and lots of markdown files, pushing commits to GitHub just to read them with a nice UI. That seemed backwards — why should you need to commit and push just to preview your docs? RepoView gives you that same GitHub reading experience locally, instantly.

## Features

- **GitHub-style UI** — familiar layout with resizable sidebar, breadcrumb navigation, and file tree
- **Markdown rendering** — GitHub-Flavored Markdown via goldmark (tables, task lists, code blocks)
- **CSV rendering** — automatic conversion to styled HTML tables
- **Search** — press `t` or `/` (or tap the search icon) for one search box. File and folder names match as you type (fuzzy), and notes whose contents match are listed below them with the matching lines; all words must match, `"quoted phrases"` match exactly, and opening a note scrolls to the first hit
- **Recent files** — the sidebar lists the files changed most recently anywhere in the folder (including new, uncommitted ones), so a file an agent just wrote is one click away. Search shows them before you type, so `t` then `Enter` opens the newest
- **Grid view** — press `v` (or use the switch in the listing header) to see a folder as thumbnails: images, PDF first pages (with poppler installed), live HTML previews and the start of each note. See [docs/design/folder-grid-view.md](docs/design/folder-grid-view.md)
- **Backlinks** — markdown notes list the notes that link to them (`[[wiki links]]`, `![[embeds]]`, and relative `[text](note.md)` links), most recently edited first; tap one to jump to the link
- **Live reload** — WebSocket-based file watching with fsnotify; changes appear instantly
- **Single binary** — all HTML/CSS/JS embedded via `go:embed`, no external dependencies at runtime
- **Lazy-loading tree** — sidebar fetches directory contents on demand for fast startup on large repos
- **Auto-update** — checks for updates daily and can self-update with `repoview update`

## Install

### One-liner (macOS / Linux)

```bash
curl -fsSL https://raw.githubusercontent.com/nvquanghuy/repoview/master/install.sh | bash
```

Downloads the latest release binary for your OS/architecture to `~/.local/bin`.

### One-liner (Windows PowerShell)

```powershell
irm https://raw.githubusercontent.com/nvquanghuy/repoview/master/install.ps1 | iex
```

Downloads the latest release binary to `%LOCALAPPDATA%\Programs\repoview`.

### From source

```bash
go install github.com/nvquanghuy/repoview@latest
```

Or build locally:

```bash
go build -o repoview .
```

## Usage

```bash
cd ~/projects/myrepo && repoview
```

This starts a local server at http://localhost:7777 and opens your browser to browse the repo with a GitHub-style UI.

### Options

```bash
repoview                    # serve current directory on http://localhost:7777
repoview /path/to/dir       # serve a specific directory
repoview --port 3000        # use a custom port
repoview --host 0.0.0.0     # expose to the network (default: 127.0.0.1)
repoview --no-browser       # don't auto-open the browser
repoview --allowed-hosts notes.example.com  # answer to this name without a password
repoview --version          # print version and exit
repoview update             # download and install the latest version
repoview update --check     # check for updates without installing
```

### Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--host` | `127.0.0.1` | Host/IP to bind to |
| `--port` | `7777` | Port to serve on |
| `--no-browser` | `false` | Don't auto-open the browser on startup |
| `--client-ip-header` | `Cf-Connecting-IP` | With a password, the header a proxy on this machine puts the visitor's address in (for the per-IP login limit). Set it empty (`--client-ip-header=`) behind a proxy that doesn't overwrite it, such as `tailscale serve` |
| `--allowed-hosts` | | Without a password, extra host names to answer to, comma-separated (`.example.com` allows its subdomains). IP addresses, `localhost` and single-word names like `myserver` always work |
| `--version` | | Print version and exit |

### Updating

RepoView checks for updates automatically once per day on startup. If a new version is available, you'll see a notification in the terminal.

To manually update:

```bash
repoview update           # download and install the latest version
repoview update --check   # check for updates without installing
```

The update command downloads the latest release from GitHub, shows release notes, and replaces the current binary.

### Using on your phone (Add to Home Screen)

RepoView can be installed as a home-screen web app (PWA), so a server on another machine becomes a notes viewer on your phone. Nothing is synced or stored on the device. Without a password RepoView has no authentication, so either keep it on a private network or turn on [password login](#public-access-and-sharing). [Tailscale](https://tailscale.com) works well:

```bash
# on the server (e.g. a VPS syncing your notes from Dropbox)
repoview --host "$(tailscale ip -4)" --no-browser ~/Dropbox/notes
```

On the iPhone (with Tailscale connected), open `http://<tailscale-ip>:7777` (or the machine's short name, `http://myserver:7777`) in Safari, then tap **Share → Add to Home Screen**. It launches full-screen with its own icon, named after the folder.

Without a password RepoView answers only to IP addresses, `localhost`, single-word names and this machine's hostname, so a web page can't reach it by pointing a domain of its own at your machine (DNS rebinding). To use a full name such as `myserver.tail1234.ts.net`, add `--allowed-hosts myserver.tail1234.ts.net` (or `.tail1234.ts.net` for every machine on the tailnet).

### Public access and sharing

To put RepoView on the internet, set an owner password and put it behind an HTTPS proxy such as [Cloudflare Tunnel](https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/):

```bash
REPOVIEW_PASSWORD='a long passphrase' repoview --no-browser ~/notes
cloudflared tunnel --url http://localhost:7777   # or a named tunnel with your hostname
```

- You sign in at `/login`; the session lasts 30 days. Use `REPOVIEW_PASSWORD_HASH` with a bcrypt hash instead of a plaintext password if you prefer (`htpasswd -nbBC 12 "" 'pw' | cut -d: -f2`). Changing the password signs every session out.
- **Share** (on any file or folder, including the root) creates a link like `/s/quarterly-report-k3J9xQ…` with an optional password (a random one is suggested) and an expiry (1 hour to 30 days, a custom number of hours/days, or never). Copy the password when you create the share; it's stored hashed and can't be shown again. For password shares the dialog also gives a **one-click link** (`/s/…#k=<password>`) that opens without typing; browsers never send the part after `#` to the server, and the page removes it from the address bar. Anyone with that link can view, so for sensitive shares use **Copy link + password** or send them separately.
- People with the link see the normal viewer, limited to the shared file or folder: tree, search, backlinks, raw files and live reload all stay inside it, and dotfiles (`.env`, `.git/`) and symlinks pointing outside are hidden (a single file you share is shown even if its name starts with a dot). "Open in editor" and share management are owner-only.
- **AI agents and scripts** can read share links too. A request without browser headers (curl, an agent's fetch tool) gets the content as text from the same URL: a file's raw contents, or a markdown list of a folder's files with links to each. For a password share they send `Authorization: Bearer <password>` on each request; a locked link tells them so, and that an agent handed a one-click link can take the password from its `#k=` part. Agents that drive a real browser use the normal viewer.
- The shared-links button in the header lists your links and revokes them; revoking or expiry cuts off access immediately.
- Five password attempts from one IP (an IPv6 /64 counts as one) without a success lock that IP out of that login (owner, or a given share) for 15 minutes. Each login also accepts at most 50 attempts per 15 minutes from all IPs together; attempts refused by the per-IP limit don't count toward it, so one IP can't use it up. Browsers that have signed in (or unlocked that share) before are exempt from that cap, so an attack can only block sign-ins from new browsers; existing sessions keep working.
- Signing out clears the cookie on that device. To end every session (e.g. a lost laptop), change the password.
- RepoView trusts `Cf-Connecting-IP` and `X-Forwarded-Proto` only from a proxy on the same machine (cloudflared), and ignores `X-Forwarded-For`. Don't put a proxy on another machine in front of it. Behind a local proxy that doesn't overwrite `Cf-Connecting-IP` (`tailscale serve`, a plain nginx), start RepoView with `--client-ip-header=` (or the header that proxy sets), or clients can choose their own address for the login limit.

State lives in `~/.config/repoview/` (`$REPOVIEW_CONFIG_DIR` overrides it; it must be outside the served folder, or RepoView refuses to start): `secret` (the session signing key) and `shares/<id>.json` (one file per served folder). Several RepoView instances can run at once: each serves on its own port and keeps its own shares and cookies, and instances serving the same folder share its links safely.

Raw HTML in Obsidian notes is reduced to safe formatting (no scripts, styles or forms; embeds only from YouTube and Vimeo), and symlinks that lead out of the served folder aren't followed. The design, security model and a deployment checklist are in [docs/design/public-access-and-sharing.md](docs/design/public-access-and-sharing.md); read the checklist before going public.

## API

| Endpoint | Description |
|----------|-------------|
| `GET /api/tree?path=` | Returns immediate children of a directory as JSON |
| `GET /api/file?path=` | Returns rendered file content as JSON (`content`, `name`, `path`, `isMarkdown`, `isCSV`) |
| `GET /api/files` | Returns a flat list of all file paths (uses `git ls-files` when available) |
| `GET /api/search?q=&limit=` | Case-insensitive full-text search over text files (≤2 MB). Every term must appear in the file's contents or path; `"quoted phrases"` are matched exactly. Returns ranked results with up to 3 matching lines each |
| `GET /api/recent?limit=` | The most recently modified files (default 20, max 100), newest first, leaving out dot-folders such as `.obsidian/`: `[{path, modTime, size}]` |
| `GET /api/manifest.webmanifest` | Web app manifest (enables "Add to Home Screen") |
| `GET /api/backlinks?path=` | Markdown notes linking to `path`, most recently modified first, with up to 3 linking lines each. Counts wiki links (in Obsidian vaults) and relative/root-relative markdown links; ignores code blocks |
| `WS /ws` | WebSocket for file change notifications |
| `GET/POST /login`, `POST /logout` | Owner sign-in and sign-out (when a password is set) |
| `GET /api/shares` | Owner: list share links |
| `POST /api/shares` | Owner: create a share, JSON `{"path", "password", "expiresIn"}` (`expiresIn` in seconds, 0 = never) |
| `DELETE /api/shares?id=` | Owner: revoke a share |
| `/s/<slug>-<id>/…` | A share: password prompt, then the viewer and `api/*`/`ws` limited to the shared item |

## Development

```bash
# Run locally
go run . /path/to/dir

# Run tests
go test -v ./...

# Build
go build -o repoview .
```

### Releasing

```bash
./release.sh          # bump patch: v0.1.0 → v0.1.1
./release.sh minor    # bump minor: v0.1.0 → v0.2.0
./release.sh major    # bump major: v0.1.0 → v1.0.0
./release.sh 2.0.0    # explicit version
```

This updates `CHANGELOG.md`, commits, tags, and pushes. GitHub Actions builds the release binaries.

### Project Structure

```
main.go              # Server, API handlers, WebSocket hub, file watchers
scope.go             # Per-request path scope (owner root or shared item)
auth.go              # Login/sharing core: tokens, credentials, rate limiter, share ids
gate.go, pages.go    # Routing, sessions, shares API, login and share-password pages
agent.go             # Text view of share links for AI agents and scripts
sharestore.go        # Share and secret persistence
static/index.html    # Single-page frontend (embedded at build time)
main_test.go         # Backend unit and integration tests
testdata/            # Sample files used by tests
```

## License

MIT
