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
// blob page: file tree (lazy dirs, filter, hide toggle) + right panel (file outline <-> symbol view; ?sym=NAME reopens it; no inline scripts, CSP)
(() => {
  const grid = document.getElementById('blobgrid');
  if (!grid) return;
  const tree = document.getElementById('filetree'), tog = document.getElementById('ft-toggle');
  const mobile = matchMedia('(max-width:768px)');
  const hide = h => { grid.classList.toggle('ft-hidden', h); tog.setAttribute('aria-expanded', !h); };
  const pref = localStorage.getItem('gp-tree');
  hide(pref === '0' || (pref === null && mobile.matches));
  tog.addEventListener('click', () => { const h = !grid.classList.contains('ft-hidden'); hide(h); localStorage.setItem('gp-tree', h ? '0' : '1'); });
  tree.addEventListener('toggle', async e => {
    const d = e.target;
    if (!d.open || d.querySelector('ul') || !d.dataset.src) return;
    try { const r = await fetch(d.dataset.src); if (!r.ok) throw 0; d.insertAdjacentHTML('beforeend', await r.text()); }
    catch (_) { d.insertAdjacentHTML('beforeend', '<div class="f6 color-fg-danger px-3">Couldn’t load</div>'); d.open = false; }
  }, true);
  const ff = document.getElementById('ft-filter'); // filters the loaded entries only; a dir stays if a child matches
  ff.addEventListener('input', () => {
    const q = ff.value.trim().toLowerCase();
    tree.querySelectorAll('li').forEach(li => { li.hidden = false; });
    if (!q) return;
    const lis = [...tree.querySelectorAll('li')].reverse(); // children before parents
    lis.forEach(li => {
      const own = li.querySelector(':scope > a, :scope > summary, :scope > details > summary, :scope > span');
      const self = (own?.dataset.name || '').toLowerCase().includes(q);
      const kid = li.querySelector('li:not([hidden])');
      li.hidden = !(self || kid);
      const d = li.querySelector(':scope > details'); if (d && kid && !self) d.open = true;
    });
  });

  const wrap = grid, panel = document.getElementById('codenav');
  if (!wrap.dataset.nav || !panel) return;
  const outline = document.getElementById('cn-outline'), sym = document.getElementById('cn-sym');
  const cf = document.getElementById('cn-filter');
  if (cf) cf.addEventListener('input', () => {
    const q = cf.value.trim().toLowerCase();
    outline.querySelectorAll('li').forEach(li => { li.hidden = !!q && !li.dataset.name.toLowerCase().includes(q) && li.dataset.kind !== q; });
  });
  let cur = '', seq = 0, tries = 0, timer = 0, lastURL = '';
  const mark = name => document.querySelectorAll('a.sym').forEach(a => a.classList.toggle('sym-active', !!name && a.dataset.sym === name));
  const setURL = name => { const u = new URL(location); name ? u.searchParams.set('sym', name) : u.searchParams.delete('sym'); history.replaceState(null, '', u); };
  const fetchPanel = async (url, quiet) => {
    const me = ++seq; lastURL = url; clearTimeout(timer);
    if (!quiet) sym.innerHTML = '<div class="p-4 text-center"><span class="cn-spin" role="status" aria-label="Loading"></span></div>';
    let html;
    try { const r = await fetch(url); if (!r.ok) throw new Error(r.status); html = await r.text(); }
    catch (_) { html = '<div class="blankslate blankslate-spacious"><h3>Couldn’t load symbol info</h3><p><button type="button" class="btn" data-reload>Retry</button> <button type="button" class="btn-link" data-back>Back</button></p></div>'; }
    if (me !== seq) return; // a newer click superseded this response
    sym.innerHTML = html;
    const w = sym.querySelector('[data-retry]'); // still indexing: poll
    if (w && tries++ < 30) timer = setTimeout(() => fetchPanel(url, true), +w.dataset.retry);
  };
  const open = (name, line = '') => {
    cur = name; tries = 0; outline.hidden = true; sym.hidden = false; mark(name); setURL(name);
    if (mobile.matches) panel.scrollIntoView({block: 'start'});
    fetchPanel(wrap.dataset.nav + '?' + new URLSearchParams({ref: wrap.dataset.ref, name, path: wrap.dataset.path, line}));
  };
  const back = () => { seq++; clearTimeout(timer); cur = ''; sym.hidden = true; sym.innerHTML = ''; outline.hidden = false; mark(''); setURL(''); };
  wrap.addEventListener('click', async e => {
    const a = e.target.closest('a.sym');
    if (a && !panel.contains(a) && !tree.contains(a)) {
      if (e.ctrlKey || e.metaKey || e.shiftKey) return;
      e.preventDefault();
      const row = a.closest('tr[id]');
      return open(a.dataset.sym, row ? row.id.slice(1) : '');
    }
    if (!panel.contains(e.target)) return;
    const u = e.target.closest('[data-usages]'), g = e.target.closest('a[data-goto]'), m = e.target.closest('[data-more]');
    if (u) open(u.dataset.usages, u.dataset.line);
    else if (g && e.altKey) { e.preventDefault(); open(g.closest('li').dataset.name, g.dataset.goto); }
    else if (e.target.closest('[data-back]')) back();
    else if (e.target.closest('[data-reload]')) fetchPanel(lastURL);
    else if (m) {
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
  addEventListener('keydown', e => { if (e.key === 'Escape' && cur && !e.target.closest('input')) back(); });
  const q = new URLSearchParams(location.search).get('sym');
  if (q) open(q, (/^#L(\d+)/.exec(location.hash) || [])[1] || '');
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

// repositories rail: toggle (header button; >=1280px pref in localStorage gp-repos, narrower = session drawer), filter, blob-page Files|Repositories tabs (gp-leftpane)
(() => {
  const filter = (root, q) => {
    q = q.trim().toLowerCase(); let any = false;
    root.querySelectorAll('.rail-group').forEach(g => {
      let n = 0;
      g.querySelectorAll('.rail-row').forEach(a => { const m = !q || a.dataset.q.toLowerCase().includes(q); a.hidden = !m; n += m; });
      g.hidden = !n; any ||= !!n;
      if (q && n && g.tagName === 'DETAILS') g.open = true;
    });
    root.querySelector('.rail-empty').hidden = any;
  };
  document.querySelectorAll('.rail-filter').forEach(i => i.addEventListener('input', () => filter(i.closest('#reporail,#ft-repos'), i.value)));
  const grid = document.getElementById('railgrid'), tog = document.getElementById('rail-toggle');
  if (grid && tog) {
    const wide = matchMedia('(min-width:1280px)');
    const sync = () => tog.setAttribute('aria-expanded', wide.matches ? !grid.classList.contains('rail-off') : grid.classList.contains('rail-on'));
    if (localStorage.getItem('gp-repos') === '0') grid.classList.add('rail-off');
    sync(); wide.addEventListener('change', sync);
    tog.addEventListener('click', () => {
      if (wide.matches) localStorage.setItem('gp-repos', grid.classList.toggle('rail-off') ? '0' : '1');
      else grid.classList.toggle('rail-on');
      sync();
    });
  }
  const tabs = document.querySelectorAll('.ft-tab');
  const pick = p => tabs.forEach(t => {
    const on = t.dataset.pane === p; t.classList.toggle('selected', on); t.setAttribute('aria-selected', on);
    document.getElementById('ft-' + t.dataset.pane).hidden = !on;
  });
  tabs.forEach(t => t.addEventListener('click', () => { pick(t.dataset.pane); localStorage.setItem('gp-leftpane', t.dataset.pane); }));
  if (tabs.length) pick(localStorage.getItem('gp-leftpane') === 'repos' ? 'repos' : 'files');
})();
