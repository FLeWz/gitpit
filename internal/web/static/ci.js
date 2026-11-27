// Live job log: EventSource on data-stream; server sends escaped HTML lines, section markers become <details>.
(() => {
  const box = document.getElementById('log');
  if (!box || !window.EventSource) return;
  let cur = box;
  const stack = [];
  function add(html) {
    const t = document.createElement('template');
    t.innerHTML = html;
    const follow = innerHeight + scrollY >= document.body.scrollHeight - 40;
    for (const el of Array.from(t.content.children)) {
      if (el.classList.contains('secend')) {
        if (stack.length) cur = stack.pop();
      } else if (el.classList.contains('sec')) {
        const d = document.createElement('details');
        d.open = !el.classList.contains('col');
        const s = document.createElement('summary');
        s.innerHTML = el.innerHTML;
        d.append(s);
        cur.append(d);
        stack.push(cur);
        cur = d;
      } else {
        cur.append(el);
      }
    }
    if (follow) scrollTo(0, document.body.scrollHeight);
  }
  const es = new EventSource(box.dataset.stream);
  es.addEventListener('log', e => add(e.data));
  es.addEventListener('done', () => {
    es.close();
    if (box.dataset.live === '1') location.reload(); // show the final status
  });
})();
