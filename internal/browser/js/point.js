// Called with {ref}. Scrolls the element into view and returns where to click it, in the
// top frame's CSS pixels, plus what it is and whether something else covers that point.
(function (a) {
  const st = window.__adf;
  const el = st && st.refs.get(a.ref);
  if (!el || !el.isConnected) return { error: 'ref ' + a.ref + ' is not on the page any more; take a new snapshot' };
  el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
  const r = el.getBoundingClientRect();
  let x = r.left + r.width / 2;
  let y = r.top + r.height / 2;
  let w = el.ownerDocument.defaultView;
  while (w && w.frameElement) {
    const fr = w.frameElement.getBoundingClientRect();
    x += fr.left;
    y += fr.top;
    w = w.parent;
  }
  let covered = '';
  if (el.ownerDocument === document && r.width > 0 && r.height > 0) {
    const hit = document.elementFromPoint(x, y);
    if (hit && hit !== el && !el.contains(hit) && !hit.contains(el) && !(el.labels && Array.from(el.labels).some((l) => l.contains(hit)))) {
      covered = hit.tagName.toLowerCase() + (hit.id ? '#' + hit.id : '') + (hit.className && typeof hit.className === 'string' ? '.' + hit.className.trim().split(/\s+/).slice(0, 2).join('.') : '');
    }
  }
  return {
    x: x, y: y, width: r.width, height: r.height,
    tag: el.tagName.toLowerCase(), type: (el.type || '').toLowerCase(),
    checked: el.checked === undefined ? null : !!el.checked,
    covered: covered,
  };
})
