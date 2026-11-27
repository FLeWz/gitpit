// ref selector navigation + #L10-L20 line range highlight
document.querySelectorAll('select[data-nav]').forEach(s => s.onchange = () => { location.href = s.value; });
let anchor = 0;
function mark() {
  const m = /^#L(\d+)(?:-L?(\d+))?$/.exec(location.hash);
  document.querySelectorAll('tr.hl').forEach(e => e.classList.remove('hl'));
  if (!m) return;
  const a = +m[1], b = +(m[2] || m[1]);
  for (let i = Math.min(a, b); i <= Math.max(a, b); i++) {
    const row = document.getElementById('L' + i);
    if (row) row.classList.add('hl');
  }
  const first = document.getElementById('L' + Math.min(a, b));
  if (first) first.scrollIntoView({block: 'center'});
}
document.querySelectorAll('td.ln a[data-l]').forEach(a => a.addEventListener('click', e => {
  e.preventDefault();
  const n = +a.dataset.l;
  location.hash = e.shiftKey && anchor ? '#L' + Math.min(anchor, n) + '-L' + Math.max(anchor, n) : (anchor = n, '#L' + n);
}));
addEventListener('hashchange', mark);
mark();
// code navigation panel (GitHub-style): click a known symbol -> /codenav fragment; ?sym=NAME reopens it (no inline scripts, CSP)
(() => {
  const wrap = document.querySelector('.codewrap[data-nav]');
  const panel = document.getElementById('codenav');
  if (!wrap || !panel) return;
  let cur = '', seq = 0, tries = 0, timer = 0, lastURL = '';
  const mark = name => document.querySelectorAll('a.sym').forEach(a => a.classList.toggle('sym-active', !!name && a.dataset.sym === name));
  const setURL = name => { const u = new URL(location); name ? u.searchParams.set('sym', name) : u.searchParams.delete('sym'); history.replaceState(null, '', u); };
  const fetchPanel = async (url, quiet) => {
    const me = ++seq; lastURL = url; clearTimeout(timer);
    if (!quiet) panel.innerHTML = '<div class="p-4 text-center"><span class="cn-spin" role="status" aria-label="Loading"></span></div>';
    let html;
    try { const r = await fetch(url); if (!r.ok) throw new Error(r.status); html = await r.text(); }
    catch (_) { html = '<div class="blankslate blankslate-spacious"><h3>Couldn’t load symbol info</h3><p><button type="button" class="btn" data-reload>Retry</button></p></div>'; }
    if (me !== seq) return; // a newer click superseded this response
    panel.innerHTML = html;
    const w = panel.querySelector('[data-retry]'); // still indexing: poll
    if (w && tries++ < 30) timer = setTimeout(() => fetchPanel(url, true), +w.dataset.retry);
  };
  const open = (name, line = '') => {
    cur = name; tries = 0; panel.hidden = false; mark(name); setURL(name);
    fetchPanel(wrap.dataset.nav + '?' + new URLSearchParams({ref: wrap.dataset.ref, name, path: wrap.dataset.path, line}));
  };
  const close = () => { seq++; clearTimeout(timer); cur = ''; panel.hidden = true; mark(''); setURL(''); };
  wrap.addEventListener('click', async e => {
    const a = e.target.closest('a.sym');
    if (a && wrap.contains(a) && !panel.contains(a)) {
      if (e.ctrlKey || e.metaKey || e.shiftKey) return;
      e.preventDefault();
      const row = a.closest('tr[id]');
      return open(a.dataset.sym, row ? row.id.slice(1) : '');
    }
    if (!panel.contains(e.target)) return;
    const t = e.target.closest('[data-tab]'), m = e.target.closest('[data-more]');
    if (e.target.closest('[data-close]')) close();
    else if (e.target.closest('[data-reload]')) fetchPanel(lastURL);
    else if (t) {
      panel.querySelectorAll('[data-tab]').forEach(x => { x.classList.toggle('selected', x === t); x.setAttribute('aria-selected', x === t); });
      panel.querySelectorAll('[data-pane]').forEach(x => { x.hidden = x.dataset.pane !== t.dataset.tab; });
    } else if (m) {
      m.disabled = true; m.textContent = 'Loading…';
      try {
        const html = await (await fetch(m.dataset.more)).text(), host = m.parentNode;
        m.remove(); host.insertAdjacentHTML('beforeend', html);
        const seen = {}; // a file split across pages: merge into its first section
        host.querySelectorAll('details[data-path]').forEach(d => {
          const p = seen[d.dataset.path];
          if (!p) { seen[d.dataset.path] = d; return; }
          d.querySelectorAll('a.Box-row').forEach(r => p.append(r)); d.remove();
          p.querySelector('.Counter').textContent = p.querySelectorAll('a.Box-row').length;
        });
      } catch (_) { m.disabled = false; m.textContent = 'Load more (retry)'; }
    }
  });
  addEventListener('keydown', e => { if (e.key === 'Escape' && !panel.hidden) close(); });
  const sym = new URLSearchParams(location.search).get('sym');
  if (sym) open(sym, (/^#L(\d+)/.exec(location.hash) || [])[1] || '');
})();
// copy buttons: data-copy-val (literal) or data-copy-url (fetch raw file)
document.addEventListener('click', async e => {
  const b = e.target.closest('[data-copy-val],[data-copy-url]');
  if (!b) return;
  try {
    await navigator.clipboard.writeText(b.dataset.copyVal ?? await (await fetch(b.dataset.copyUrl)).text());
    b.classList.add('color-fg-success'); setTimeout(() => b.classList.remove('color-fg-success'), 1200);
  } catch (_) { /* clipboard unavailable (insecure context) */ }
});
// header search: "/" focuses, Esc blurs, scope chip ("This repository") only with JS on a repo page
(() => {
  const f = document.querySelector('.header-search'); if (!f) return;
  const input = f.elements.q, repo = f.elements.repo, chip = f.querySelector('.hs-chip');
  const scope = document.querySelector('[data-search-scope]');
  if (scope) { repo.value = scope.dataset.searchScope; repo.disabled = false; chip.hidden = false; }
  f.querySelector('.hs-clear').addEventListener('click', () => { repo.disabled = true; chip.hidden = true; input.focus(); });
  input.addEventListener('keydown', e => { if (e.key === 'Escape') input.blur(); if (e.key === 'Backspace' && !input.value && !chip.hidden) f.querySelector('.hs-clear').click(); });
  document.addEventListener('keydown', e => {
    if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey || e.target.closest('input,textarea,select,[contenteditable]')) return;
    e.preventDefault(); input.focus(); input.select();
  });
})();
