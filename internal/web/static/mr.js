// Inline review comments: "+" next to a diff line opens one comment form under that line.
document.addEventListener('click', e => {
  const b = e.target.closest('button.cmt');
  if (!b) return;
  const old = document.getElementById('inline-row');
  if (old) old.remove();
  const form = document.getElementById('inline-form').content.firstElementChild.cloneNode(true);
  form.elements.path.value = b.dataset.path;
  form.elements.line.value = b.dataset.line;
  form.elements.side.value = b.dataset.side;
  const row = document.createElement('tr');
  row.id = 'inline-row';
  const td = row.appendChild(document.createElement('td'));
  td.colSpan = 3;
  td.appendChild(form);
  b.closest('tr').after(row);
  form.elements.body.focus();
});
