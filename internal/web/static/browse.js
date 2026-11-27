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
