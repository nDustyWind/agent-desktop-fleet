// Called with {ref, values}. Selects the options of a <select> whose value or text matches
// each of values (exactly, then ignoring case, then by substring) and fires input and change.
(function (a) {
  const st = window.__adf;
  const el = st && st.refs.get(a.ref);
  if (!el || !el.isConnected) return { error: 'ref ' + a.ref + ' is not on the page any more; take a new snapshot' };
  if (el.tagName !== 'SELECT') return { error: 'ref ' + a.ref + ' is a ' + el.tagName.toLowerCase() + ', not a select; click it and pick the option instead' };
  const opts = Array.from(el.options);
  const norm = (s) => (s || '').replace(/\s+/g, ' ').trim().toLowerCase();
  const picked = [];
  for (const want of a.values) {
    const w = norm(want);
    const o = opts.find((o) => o.value === want || o.text.trim() === want) ||
      opts.find((o) => norm(o.value) === w || norm(o.text) === w) ||
      opts.find((o) => norm(o.text).includes(w));
    if (!o) return { error: 'no option matches ' + JSON.stringify(want) + '; options: ' + opts.slice(0, 20).map((o) => o.text.trim()).join(' | ') };
    picked.push(o);
  }
  if (!el.multiple && picked.length > 1) return { error: 'this select takes one value' };
  for (const o of opts) o.selected = picked.includes(o);
  el.dispatchEvent(new Event('input', { bubbles: true }));
  el.dispatchEvent(new Event('change', { bubbles: true }));
  return { selected: picked.map((o) => o.text.trim()) };
})
