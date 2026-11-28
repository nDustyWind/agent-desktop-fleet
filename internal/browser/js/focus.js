// Called with {ref, select}. Focuses the element and, when select is set, selects its
// content so typing replaces it.
(function (a) {
  const st = window.__adf;
  const el = st && st.refs.get(a.ref);
  if (!el || !el.isConnected) return { error: 'ref ' + a.ref + ' is not on the page any more; take a new snapshot' };
  el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
  el.focus();
  if (a.select) {
    if (typeof el.select === 'function' && el.tagName !== 'SELECT') {
      el.select();
    } else if (el.isContentEditable) {
      const range = el.ownerDocument.createRange();
      range.selectNodeContents(el);
      const s = el.ownerDocument.getSelection();
      s.removeAllRanges();
      s.addRange(range);
    }
  }
  const active = el.ownerDocument.activeElement;
  return { focused: active === el || el.contains(active), editable: el.isContentEditable || 'value' in el };
})
