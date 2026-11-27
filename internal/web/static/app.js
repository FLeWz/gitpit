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
// code navigation panel: click a known symbol, load /codenav fragment (no inline scripts, CSP)
(() => {
  const wrap = document.querySelector('.codewrap[data-nav]');
  const panel = document.getElementById('codenav');
  if (!wrap || !panel) return;
  const load = async url => { panel.hidden = false; panel.innerHTML = '<p class="muted">Loading…</p>'; panel.innerHTML = await (await fetch(url)).text(); };
  wrap.addEventListener('click', e => {
    const a = e.target.closest('a.sym');
    if (!a) return;
    e.preventDefault();
    const row = a.closest('tr[id]');
    const q = new URLSearchParams({ref: wrap.dataset.ref, name: a.dataset.sym, path: wrap.dataset.path, line: row ? row.id.slice(1) : ''});
    load(wrap.dataset.nav + '?' + q);
  });
  panel.addEventListener('click', e => {
    const m = e.target.closest('a[data-more]');
    if (m) { e.preventDefault(); load(m.href); }
    if (e.target.closest('a[data-close]')) { e.preventDefault(); panel.hidden = true; }
  });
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
