# Pages

A repository admin publishes files (HTML, CSS, JS, images ...) from a branch/folder of a repo to a **public** URL, like GitHub Pages. Files are served live from git: push and the site is updated, there is no build step.

> **Published files are PUBLIC to everyone on the internet even though the repository is private. Do not publish secrets.** Settings asks for a confirmation the first time Pages is enabled on a private repo.

## Turn it on
1. Instance admin: *Admin → Instance settings → Pages* (`pages_enabled`, default **off**). While off, `/pages/...` and the pages domain answer 404 and the repo's Pages settings page says so.
2. Repo admin (archived repos too): *Repo → Settings → Pages*: tick *Publish*, pick the source **branch** (default `gh-pages` if it exists, else the default branch), **folder** (`/` or a relative directory such as `/docs`), **index file** (`index.html`) and an optional **404 file** (`404.html`). The page shows the live URL (copy button) and the last deployed commit.

## URLs
| Mode | URL | When |
|---|---|---|
| path | `<GITPIT_BASE_URL>/pages/<owner>/<repo>/<path>` | always, once the feature is on |
| host | `https://<owner>.<GITPIT_PAGES_DOMAIN>/<repo>/<path>` | when `GITPIT_PAGES_DOMAIN=pages.example.com` is set |

Settings and the About sidebar show the host URL when a domain is configured, else the path URL. The scheme and port of the host URL come from `GITPIT_BASE_URL`. The domain must differ from the `GITPIT_BASE_URL` host; every request whose `Host` is the domain or a subdomain of it is handled by Pages only and never reaches the app.

**Host mode needs** wildcard DNS (`*.pages.example.com`), a wildcard TLS certificate, and (behind Nginx Proxy Manager) one extra proxy host `*.pages.example.com` forwarding to the same Gitpit address with the Host header preserved (see [DEPLOY.md](DEPLOY.md)). Gitpit does not manage DNS, certificates or the proxy.

## What is served
- Path → file at `<folder>/<path>`. A directory URL serves its index file; `/x` for a directory redirects (301) to `/x/`; `/about` tries `about.html` (then `about/index.html` through the directory rule). Missing → the configured 404 file with status 404, else a plain 404.
- `Content-Type` by extension (html, css, js, json, svg, png, jpg, gif, webp, ico, woff2, txt, xml, wasm, mp4 ...; unknown = `application/octet-stream`, never sniffed), `ETag` = blob sha (`If-None-Match` → 304), `Last-Modified` = commit date, `Cache-Control: public, max-age=60`, HEAD works. Max 100 MiB per file. No Range support.
- Never served: anything outside the folder, `..` / backslash / control characters, symlinks and submodules, any path segment starting with `.` (`.git`, `.env` ...) except `.well-known/`.
- No login, no cookies: pages responses carry no `Set-Cookie` and the Gitpit session is never looked at. Anonymous requests are rate limited per client IP (50/s, burst 200; needs `GITPIT_TRUSTED_PROXIES` behind a proxy).
- Disabling (repo or instance switch) is effective on the next request. Pushes need no cache invalidation (caches are keyed by commit sha).

## Security notes
Published HTML/JS is user-controlled.
- **Path mode** shares the app's origin. Every response therefore carries `Content-Security-Policy: sandbox allow-scripts allow-forms allow-popups allow-modals allow-downloads` (no `allow-same-origin`): the page runs in an opaque origin, cannot read the session cookie and its requests to the app are cross-site (SameSite=Lax cookies are not sent, CSRF tokens are not readable). Also `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Cross-Origin-Resource-Policy: cross-origin`, `Access-Control-Allow-Origin: *`. **Residual risk:** this relies on the browser honouring the sandbox; sites cannot use cookies or localStorage; a user who opens a pages URL still sees attacker-controlled content under the Gitpit hostname (phishing). Use path mode for trusted authors only.
- **Host mode (recommended)** puts each owner on its own origin; the app's session cookie is host-only (no `Domain`, asserted by a test) so pages hosts never receive it. The sandbox header is omitted so sites can use localStorage. Prefer a pages domain under a *different registrable domain* than the app (like `github.io`); under the same parent (`pages.example.com` vs `git.example.com`) the hosts are same-site, so SameSite cookies of the app are still sent on requests from pages to the app (writes are still stopped by CSRF tokens).
- The app's own CSP is unchanged. `/raw` keeps serving HTML as an attachment.
- Usernames may contain `_`, which strict DNS hostnames do not; host mode for such owners depends on the browser and certificate accepting it.

## Not included
No build step (Jekyll etc.), no custom domains/CNAME, no per-PR previews, no analytics, no certificate handling.
