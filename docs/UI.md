# UI guide

Stack: server-rendered `html/template`, **Primer CSS 21.5.1** (`internal/web/static/primer.css`, vendored, MIT), **Octicons** (embedded SVG subset), `static/app.css` (small Gitpit overrides, loaded after Primer), htmx, `static/app.js`. No node at runtime; no inline scripts (CSP: `default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:`).
Light/dark follows the OS (`<html data-color-mode="auto" data-light-theme="light" data-dark-theme="dark">`). **Never hard-code colours**: use Primer variables (`var(--bgColor-default|muted)`, `--fgColor-default|muted|accent|success|danger|attention`, `--borderColor-default`, `--bgColor-success-muted`, ...) or Primer classes (`color-fg-muted`, `color-bg-subtle`, `border`, ...). Only Primer **21.x** has Box/Label/Flash/UnderlineNav/Dropdown; do not upgrade to 22 (removed them).

## Adding a page
1. `internal/web/templates/<name>.html` with `{{define "content"}}...{{end}}`; render with `s.Render(w, r, 200, "<name>", Page{Title: ..., Data: ...})`. The layout adds header, container, flash/error banners (`Page.Error` / `Page.Flash`).
2. Repo pages start with `{{template "repohead" $r}}{{template "repotabs" $r}}` (`$r` = `*repo.Repo`; the active tab comes from `repo.ActiveTab`, derived from the URL in `dispatch`; add new top-level repo paths to `activeTab` in `repo.go`). Browse pages use `{{template "browsenav" .Data}}`.
3. Forms: `<input type="hidden" name="csrf" value="{{.CSRF}}">` in every POST.

## Components (copy these patterns)
- Page title row: `<div class="Subhead"><h2 class="Subhead-heading">Title</h2><div class="Subhead-actions">buttons</div></div>`; section card: `<div class="Box"><div class="Box-header"><h3 class="Box-title">..</h3></div><div class="Box-row">..</div></div>`; list rows = several `Box-row`; muted Box = `Box Box--condensed`.
- Buttons: `btn` (default), `btn btn-primary`, `btn btn-danger`, `btn btn-sm`, `btn-invisible`, `btn-link`; icon + text: `<button class="btn">{{icon "plus"}} New</button>`.
- Labels/badges: `<span class="Label Label--secondary|success|danger|attention|accent|done">`, counters `<span class="Counter">3</span>`, issue labels keep the inline colour `<span class="IssueLabel" style="background:{{.Color}}">`.
- Tabs: `UnderlineNav` (see `repotabs`, selected = `.selected` + `aria-current="page"`), `tabnav`/`TabNav` for settings (`settingsnav`), `subnav` for filters/secondary nav.
- Flash: `<div class="flash flash-error|flash-success|flash-warn mb-3">`. Empty states: `<div class="blankslate">{{icon "repo" 24}}<h3>..</h3><p>..</p></div>`.
- Forms: `<div class="form-group"><div class="form-group-header"><label for="x">Name</label></div><div class="form-group-body"><input class="form-control" id="x" name="x"></div></div>`; selects `form-select`; checkboxes `form-checkbox`; actions `form-actions`.
- Avatars: initials circle `<span class="avatar-initial">{{initial .Username}}</span>` (app.css) in menus; images use `avatar avatar-user`.
- Dropdowns (no JS): `<details class="dropdown details-reset details-overlay"><summary class="btn">..<span class="dropdown-caret"></span></summary><div class="dropdown-menu dropdown-menu-sw"><a class="dropdown-item" href="..">..</a></div></details>`. A menu item that POSTs is a `<form method=post>` with `<button class="dropdown-item">`.
- Layout helpers: `d-flex flex-items-center flex-justify-between`, `mb-3`, `px-3`, `ml-auto`, `text-bold`, `f3`, `color-fg-muted`, `Link--secondary`, `container-md` for narrow pages.
- Legacy classes still in `app.css` for unconverted pages (`card`, `muted`, `badge`, `tabs`, `bar`, `secret`, `filters`, `flash error|ok`): replace them with Primer when you touch a page, then delete the rule from `app.css`.

## Icons
`{{icon "repo"}}` / `{{icon "repo" 20}}` → inline `<svg class="octicon octicon-repo" fill="currentColor" aria-hidden="true">`. Subset lives in `internal/web/icons/<name>.svg` (16px set); add one by copying `node_modules/@primer/octicons/build/svg/<name>-16.svg` (`npm pack @primer/octicons` in a scratch dir). Unknown names render nothing and log once. Icons are decorative (`aria-hidden`): keep a text label or `aria-label` on the control.

## Running and testing the UI
- `make ui-dev` : builds and runs a throwaway server on `http://127.0.0.1:13001` (DB `gitpit_ui` in container `gitpit-test-pg`, data in `.ui-data/`, SSH + builtin runner off). `make ui-seed` (second terminal) creates `ui_admin` / `ui_bob` (password `uitest-pass-123`) and repos (`demo` with nested dirs, spaces/unicode names, 15 commits, branch `feature/x-y`, tag, issue + comments + labels, MR; `secret`, `empty`; bob's repos) via the real forms and `git push` over HTTP.
- `make ui-test` : fresh DB + data, start, seed, run `ui-tests/tests/*.spec.ts` (Playwright, Chromium), stop. Extra args: `scripts/ui-dev.sh test -g breadcrumb`.
- The browser profile is `.playwright-profile/` (persistent, gitignored; `fixtures.ts`), browsers come from `~/.cache/ms-playwright` (`npx playwright install chromium` in `ui-tests/`). Screenshots for your own eyes go to `ui-tests/screens/` (gitignored, viewport only).
- Smoke tests assert: no console errors, no CSP violations (`securitypolicyviolation`), every breadcrumb/ref-selector link is 200, dark mode contrast, menus open without scripts. Add a spec per new page type and reuse `errors` + `login()` from `fixtures.ts`.
- NEVER point tests at the live instance (git.pecnik.dev / 192.168.1.100:3000) or touch other containers.

## Blob page (code view)
`/<o>/<r>/blob/<ref>/<path>` is the only full-width page (`Page.Wide` → `<main class="blobpage">`, `body.wide`). Grid `.blob-grid`: **left** file tree `#filetree` (280px, sticky; server-rendered with the current file's parents open, other dirs lazy-load `GET /<o>/<r>/tree-fragment/<ref>/<dir>` = one `<ul>`, dirs first; filter box; `#ft-toggle` hides it, pref in localStorage `gp-tree`, closed by default <=768px), **centre** `.blob-main` (header, toolbar, code), **right** `#codenav` (380px, sticky). The right panel's default is `#cn-outline` "Symbols in this file" (definitions from `codenav.Extract`, source order, filter, click = `#L<n>` jump; search-icon button or Alt-click = usages). Selecting a symbol (click in code, usages button, `?sym=NAME`) fills `#cn-sym` from `/codenav`: header with back button, **Definitions** section, then **References** section (no tabs); Esc/back returns to the outline. <=768px: grid collapses to a column (tree drawer above, panel stacked below the code).
Paths in definitions/references use `{{template "pathlabel"}}` (`.cn-path`: rtl box + ltr `<bdi>`) so a too-long path is elided at the START and the file name stays visible; full path in `title`.

## Repo home sidebar
`browse_tree.html` wraps the file table + README in `.repo-grid` > `.repo-main` and adds `<aside class="repo-side">` (template `reposide`, data `bctx.sidebar` in `web/about.go`) only when `Data.Side` is set: repo home and the root of `/tree/<ref>`; other dirs and pages are unchanged. Sections are `.repo-side-sec` (h2 + content, empty states in `color-fg-muted f6` with one action link). Topics `.topic-tag`, languages `.lang-bar` (flex row of `<span style="width:N%;background:#hex">`, colours come only from the built-in table in `codenav/languages.go`) + `.lang-legend`. Contributors are `.avatar-initial`; never render emails. Data languages (JSON, YAML, Markdown, ...) are deliberately absent from the language table.
