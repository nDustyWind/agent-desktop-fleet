// Called with {ref, value, mode}. mode "check" returns the element's value; "set" sets it
// the way a framework sees typing (the native setter, then input and change events);
// "click" clicks it from script, for elements with no size to click.
(function (a) {
  const st = window.__adf;
  const el = st && st.refs.get(a.ref);
  if (!el || !el.isConnected) return { error: 'ref ' + a.ref + ' is not on the page any more; take a new snapshot' };
  if (a.mode === 'click') {
    el.click();
    return { ok: true };
  }
  if (a.mode === 'set') {
    if (el.isContentEditable) {
      el.textContent = a.value;
    } else {
      const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
      const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
      setter.call(el, a.value);
    }
    el.dispatchEvent(new Event('input', { bubbles: true }));
    el.dispatchEvent(new Event('change', { bubbles: true }));
  }
  return { value: el.isContentEditable ? el.innerText : el.value };
})
