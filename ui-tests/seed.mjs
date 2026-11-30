// Seeds a throwaway Gitpit (scripts/ui-dev.sh) through its real web forms and git over HTTP. Idempotent-ish: safe to re-run.
import { request } from '@playwright/test';
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdtempSync, mkdirSync, readFileSync, writeFileSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';

export const BASE = process.env.UI_BASE || 'http://127.0.0.1:13001';
export const PASS = 'uitest-pass-123';
const LOG = process.env.UI_LOG || join(process.cwd(), '..', '.ui-data', 'server.log');
const host = new URL(BASE).host;

async function client() { return request.newContext({ baseURL: BASE }); }
async function csrf(c) { const t = await (await c.get('/new')).text(); const m = /name="csrf" value="([^"]+)"/.exec(t); if (!m) throw new Error('no csrf'); return m[1]; }
async function login(c, user) {
  const r = await c.post('/login', { form: { login: user, password: PASS }, maxRedirects: 0 });
  return r.status() === 303;
}
async function post(c, path, form) {
  const r = await c.post(path, { form: { csrf: await csrf(c), ...form } });
  if (r.status() >= 400 && r.status() !== 422) throw new Error(`${path}: ${r.status()}`);
  return r;
}
const git = (dir, ...a) => execFileSync('git', a, { cwd: dir, stdio: 'pipe',
  env: { ...process.env, GIT_AUTHOR_NAME: 'Ada Dev', GIT_AUTHOR_EMAIL: 'ada@example.com', GIT_COMMITTER_NAME: 'Ada Dev', GIT_COMMITTER_EMAIL: 'ada@example.com', GIT_TERMINAL_PROMPT: '0' } });

async function ensureUser(admin, name, email) {
  const c = await client();
  if (await login(c, name)) return c;
  const inv = await post(admin, '/admin/invites', { email });
  const link = /(https?:\/\/[^\s<]+\/invite\/[^\s<]+)/.exec(await inv.text())[1];
  const path = new URL(link).pathname;
  await c.post(path, { form: { username: name, email, password: PASS } });
  if (!(await login(c, name))) throw new Error('cannot create ' + name);
  return c;
}

async function repoExists(c, owner, name) { return (await c.get(`/${owner}/${name}`)).status() === 200; }
async function ensureRepo(c, owner, name, vis, extra = {}) {
  if (await repoExists(c, owner, name)) return false;
  await post(c, '/new', { name, visibility: vis, default_branch: 'main', description: `${name} (seeded)`, ...extra });
  return true;
}
function push(owner, name, user, dir, ...refs) {
  git(dir, 'push', '-q', '--force', `http://${user}:${PASS}@${host}/${owner}/${name}.git`, ...refs);
}
function write(dir, rel, body) { mkdirSync(dirname(join(dir, rel)), { recursive: true }); writeFileSync(join(dir, rel), body); }

async function main() {
  // 1. first admin from the setup URL in the server log
  const admin = await client();
  if (!(await login(admin, 'ui_admin'))) {
    const log = existsSync(LOG) ? readFileSync(LOG, 'utf8') : '';
    const tok = /setup\?token=([A-Za-z0-9_\-]+)/.exec(log)?.[1];
    if (!tok) throw new Error('no setup token in ' + LOG + ' (fresh DB needed)');
    await admin.post('/setup', { form: { token: tok, username: 'ui_admin', email: 'admin@example.com', password: PASS } });
    if (!(await login(admin, 'ui_admin'))) throw new Error('admin setup failed');
  }
  const bob = await ensureUser(admin, 'ui_bob', 'bob@example.com');

  // 2. main demo repo (public): nested dirs, spaces/unicode names, many commits, branch with a slash, tag
  if (await ensureRepo(admin, 'ui_admin', 'demo', 'public')) {
    const d = mkdtempSync(join(tmpdir(), 'ui-demo-'));
    git(d, 'init', '-q', '-b', 'main');
    write(d, 'README.md', '# Demo project\n\nA **seeded** repository with _markdown_.\n\n## Features\n\n- nested directories\n- `inline code`\n- [a link](https://example.com)\n\n| Name | Value |\n|------|-------|\n| a    | 1     |\n| b    | 2     |\n\n```go\nfunc main() { println("hi") }\n```\n');
    write(d, 'LICENSE', 'MIT\n');
    write(d, 'src/main.go', 'package main\n\nfunc main() { println("hello") }\n');
    write(d, 'src/util/strings.go', 'package util\n\nfunc Up(s string) string { return s }\n');
    write(d, 'docs/guide/intro.md', '# Intro\n');
    write(d, 'docs/guide/advanced/deep.md', '# Deep\n');
    write(d, 'dir with spaces/file with spaces.txt', 'spaces\n');
    write(d, 'ünï/日本語 ファイル.txt', 'unicode\n');
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'Initial commit');
    for (let i = 1; i <= 14; i++) { write(d, 'src/main.go', `package main\n\nfunc main() { println(${i}) }\n`); git(d, 'commit', '-qam', `Change number ${i}`); }
    git(d, 'tag', 'v1.0.0');
    git(d, 'checkout', '-qb', 'feature/x-y');
    write(d, 'src/util/feature.go', 'package util\n\nfunc Feature() {}\n');
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'Add feature');
    push('ui_admin', 'demo', 'ui_admin', d, 'main', 'feature/x-y', 'v1.0.0');
    // labels, issue + comments, merge request
    await post(admin, '/ui_admin/demo/labels', { name: 'bug', color: '#d73a4a' });
    await post(admin, '/ui_admin/demo/labels', { name: 'enhancement', color: '#0e8a16' });
    const lp = await (await admin.get('/ui_admin/demo/labels')).text();
    const ids = [...lp.matchAll(/\/labels\/(\d+)\/delete/g)].map(m => m[1]);
    await post(admin, '/ui_admin/demo/issues', { title: 'Something is broken', body: 'Steps to reproduce:\n\n1. open page\n2. click\n\n```\nstack trace\n```' });
    for (const id of ids) await post(admin, '/ui_admin/demo/issues/1/labels', { label: id });
    await post(admin, '/ui_admin/demo/issues/1/comments', { body: 'I can reproduce this.' });
    await post(bob, '/ui_admin/demo/issues/1/comments', { body: 'Same here, **bold** claim.' });
    await post(admin, '/ui_admin/demo/merge_requests', { source: 'feature/x-y', target: 'main', title: 'Add the feature', body: 'Please review.' });
  }
  // 3. private repo, empty repo (no pipeline, no commits), bob's repos
  if (await ensureRepo(admin, 'ui_admin', 'secret', 'private', { readme: 'on' })) {}
  await ensureRepo(admin, 'ui_admin', 'empty', 'public');
  await ensureRepo(bob, 'ui_bob', 'bobs-public', 'public', { readme: 'on', gitignore: 'on' });
  await ensureRepo(bob, 'ui_bob', 'bobs-private', 'private', { readme: 'on' });
  // 4. long commit message + long file name (single-line ellipsis checks)
  if (await ensureRepo(admin, 'ui_admin', 'longmsg', 'public')) {
    const d = mkdtempSync(join(tmpdir(), 'ui-long-'));
    git(d, 'init', '-q', '-b', 'main');
    write(d, 'a-very-long-file-name-that-should-be-ellipsized-and-not-push-the-layout-around-at-all-ever-1234567890.txt', 'x\n');
    write(d, 'short.txt', 'x\n');
    git(d, 'add', '.');
    git(d, 'commit', '-qm', 'This is a very long commit subject that goes on and on ' + 'and on and on and on '.repeat(12) + 'until the end', '-m', 'Body paragraph of the long commit.');
    push('ui_admin', 'longmsg', 'ui_admin', d, 'main');
  }
  // 4. code navigation / symbol search repo: multi-file Go + Python, several defs and refs (35 refs of LoadConfig for pagination)
  if (await ensureRepo(admin, 'ui_admin', 'symbols', 'public')) {
    const d = mkdtempSync(join(tmpdir(), 'ui-sym-'));
    git(d, 'init', '-q', '-b', 'main');
    write(d, 'main.go', 'package main\n\nfunc main() {\n\tcfg := LoadConfig()\n\tServe(cfg)\n\tsrv := NewServer(cfg)\n\tsrv.Run()\n}\n');
    write(d, 'config.go', 'package main\n\ntype Config struct{ Addr string }\n\n// LoadConfig reads the configuration.\nfunc LoadConfig() Config { return Config{Addr: ":8080"} }\n\nfunc Serve(c Config) { println(c.Addr) }\n');
    write(d, 'server/server.go', 'package server\n\ntype Server struct{ Name string }\n\nfunc NewServer(name string) *Server { return &Server{Name: name} }\n\nfunc (s *Server) Run() { Serve(s.Name) }\n\nfunc Serve(name string) { println(name) }\n');
    let bulk = 'package main\n\n';
    for (let i = 1; i <= 35; i++) bulk += `func bulk${i}() { LoadConfig() }\n`;
    write(d, 'bulk.go', bulk);
    write(d, 'app/models.py', 'class User:\n    def __init__(self, name):\n        self.name = name\n\n\ndef load_user(name):\n    return User(name)\n');
    write(d, 'app/views.py', 'from app.models import load_user\n\n\ndef show(name):\n    user = load_user(name)\n    return user.name\n\n\ndef other():\n    return load_user("x")\n');
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'Symbols fixture');
    push('ui_admin', 'symbols', 'ui_admin', d, 'main');
  }
  // 5. blob-page layout repo: nested dirs, Go + Python with several defs, a deeply nested long path referencing part_doc
  if (await ensureRepo(admin, 'ui_admin', 'codeview', 'public')) {
    const d = mkdtempSync(join(tmpdir(), 'ui-cv-'));
    git(d, 'init', '-q', '-b', 'main');
    write(d, 'README.md', '# codeview\n');
    write(d, 'cmd/app/main.go', 'package main\n\nimport "fmt"\n\nconst Version = "1.0"\n\nvar counter int\n\ntype Greeter struct{ Name string }\n\nfunc (g Greeter) Hello() string { return fmt.Sprint("hi ", g.Name) }\n\nfunc helper() int { return counter }\n\nfunc main() {\n\tg := Greeter{Name: "x"}\n\tfmt.Println(g.Hello(), helper())\n}\n');
    write(d, 'backend/app/models/docx_hf.py', 'LIMIT = 10\n\n\nclass Doc:\n    def __init__(self, name):\n        self.name = name\n\n    def render(self):\n        return self.name\n\n\ndef part_doc(data, path):\n    return Doc(path).render()\n\n\ndef other_fn():\n    return LIMIT\n');
    write(d, 'backend/app/routers/documents/handlers/part_document_router.py', 'from backend.app.models import docx_hf\n\n\ndef handle(data, path):\n    doc, warn = docx_hf.part_doc(data, path)\n    return doc\n');
    write(d, 'backend/tests/test_docx_hf.py', 'from backend.app.models import docx_hf\n\n\ndef test_part():\n    d, warn = docx_hf.part_doc(1, "p")\n');
    write(d, 'docs/a/b/c/d/deep.txt', 'deep\n');
    write(d, 'notes.txt', 'plain text, no symbols\n');
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'codeview fixture');
    push('ui_admin', 'codeview', 'ui_admin', d, 'main');
  }
  // 6. container registry: a repo with images pushed over the real /v2/ API (no docker needed), and an empty one
  await ensureRepo(admin, 'ui_admin', 'images', 'public');
  await ensureRepo(admin, 'ui_admin', 'emptyimg', 'public');
  const reg = async (method, p, body, headers = {}) => fetch(BASE + p, { method, body,
    headers: { authorization: 'Basic ' + Buffer.from('ui_admin:' + PASS).toString('base64'), ...headers } });
  const sha = b => 'sha256:' + createHash('sha256').update(b).digest('hex');
  const pushImage = async (name, tag, layerText) => {
    const cfg = Buffer.from(JSON.stringify({ architecture: 'arm64', os: 'linux', rootfs: { type: 'layers', diff_ids: [] } }));
    const layer = Buffer.from(layerText);
    for (const b of [cfg, layer]) {
      const r = await reg('POST', `/v2/${name}/blobs/uploads/?digest=${sha(b)}`, b);
      if (r.status !== 201) throw new Error('seed blob: ' + r.status + ' ' + await r.text());
    }
    const mt = 'application/vnd.oci.image.manifest.v1+json';
    const m = JSON.stringify({ schemaVersion: 2, mediaType: mt, config: { mediaType: 'application/vnd.oci.image.config.v1+json', size: cfg.length, digest: sha(cfg) },
      layers: [{ mediaType: 'application/vnd.oci.image.layer.v1.tar+gzip', size: layer.length, digest: sha(layer) }] });
    const r = await reg('PUT', `/v2/${name}/manifests/${tag}`, m, { 'content-type': mt });
    if (r.status !== 201) throw new Error('seed manifest: ' + r.status + ' ' + await r.text());
  };
  await pushImage('ui_admin/images', 'v1', 'layer one '.repeat(100));
  await pushImage('ui_admin/images', 'old', 'layer one '.repeat(100));
  await pushImage('ui_admin/images', 'latest', 'layer two '.repeat(200));
  await pushImage('ui_admin/images/tools/cli', '1.0', 'cli layer '.repeat(50));
  // 7. About sidebar repo: several languages, a real MIT licence, two authors, website + topics through the settings form, one release
  if (await ensureRepo(admin, 'ui_admin', 'about', 'public')) {
    const d = mkdtempSync(join(tmpdir(), 'ui-about-'));
    git(d, 'init', '-q', '-b', 'main');
    const mit = 'MIT License\n\nCopyright (c) 2026 Ada Dev\n\nPermission is hereby granted, free of charge, to any person obtaining a copy\nof this software and associated documentation files (the "Software"), to deal\nin the Software without restriction, including without limitation the rights\nto use, copy, modify, merge, publish, distribute, sublicense, and/or sell\ncopies of the Software, and to permit persons to whom the Software is\nfurnished to do so, subject to the following conditions:\n\nThe above copyright notice and this permission notice shall be included in all\ncopies or substantial portions of the Software.\n\nTHE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR\nIMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,\nFITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE\nAUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER\nLIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,\nOUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE\nSOFTWARE.\n';
    write(d, 'LICENSE', mit);
    write(d, 'README.md', '# about\n\nSidebar fixture.\n');
    write(d, 'main.go', 'package main\n\n' + 'func main() { println("hello") }\n'.repeat(30));
    write(d, 'tools/report.py', 'def report():\n    return "x"\n\n'.repeat(25));
    write(d, 'web/app.ts', 'export const answer: number = 42;\n'.repeat(15));
    write(d, 'Makefile', 'all:\n\tgo build ./...\n');
    write(d, 'vendor/lib/skipped.go', 'package lib\n'.repeat(500));
    write(d, 'data.json', '{"a": 1}\n'.repeat(500));
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'Initial commit');
    write(d, 'web/app.ts', 'export const answer: number = 43;\n'.repeat(15));
    execFileSync('git', ['commit', '-qam', 'Second author', '--author', 'Grace Hopper <grace@example.org>'], { cwd: d, env: { ...process.env, GIT_COMMITTER_NAME: 'Ada Dev', GIT_COMMITTER_EMAIL: 'ada@example.com' } });
    push('ui_admin', 'about', 'ui_admin', d, 'main');
    await post(admin, '/ui_admin/about/settings', { description: 'Sidebar fixture repository', default_branch: 'main', visibility: 'public',
      merge_requests: 'on', issues: 'on', merge_strategy: 'merge', website: 'https://example.com/about', topics: 'go sidebar ui-test' });
    await post(admin, '/ui_admin/about/releases', { tag: 'v1.2.0', target: 'main', title: 'First sidebar release', body: 'notes' });
  }
  // 8. Pages fixture: private repo, default branch main (README), published site on gh-pages (index, css, js, sub page, 404)
  if (await ensureRepo(admin, 'ui_admin', 'site', 'private')) {
    const d = mkdtempSync(join(tmpdir(), 'ui-pages-'));
    git(d, 'init', '-q', '-b', 'main');
    write(d, 'README.md', '# site\n\nPages fixture.\n');
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'Initial commit');
    git(d, 'checkout', '-q', '--orphan', 'gh-pages');
    git(d, 'rm', '-rfq', '.');
    write(d, 'index.html', '<!doctype html><html><head><title>Pages home</title><link rel="stylesheet" href="style.css"><script src="app.js"></script></head><body><h1>Hello Pages</h1><a href="blog/">Blog</a></body></html>\n');
    write(d, 'style.css', 'h1 { color: rgb(200, 30, 30); }\n');
    write(d, 'app.js', "try { void document.cookie; window.__cookie = 'readable'; } catch (e) { window.__cookie = 'blocked'; }\n");
    write(d, 'blog/index.html', '<!doctype html><title>Blog</title><h1>Blog index</h1>\n');
    write(d, '404.html', '<!doctype html><title>Gone</title><h1>Custom not found</h1>\n');
    git(d, 'add', '.'); git(d, 'commit', '-qm', 'Publish site');
    push('ui_admin', 'site', 'ui_admin', d, 'main', 'gh-pages');
  }
  console.log('seed ok: ui_admin / ui_bob, password ' + PASS);
}
main().catch(e => { console.error(e); process.exit(1); });
