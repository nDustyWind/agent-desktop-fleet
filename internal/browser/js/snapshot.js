// Called as a function with one options argument: {maxChars, interactiveOnly, root}.
// Returns {text, refs, truncated}. Elements that can be acted on get a ref such as e12, kept
// for the element's lifetime in this document so a ref read once stays valid across snapshots.
(function (opts) {
  opts = opts || {};
  const maxChars = opts.maxChars || 24000;
  const interactiveOnly = !!opts.interactiveOnly;
  const st = window.__adf || (window.__adf = { seq: 0, refs: new Map(), ids: new WeakMap() });

  function refFor(el) {
    let r = st.ids.get(el);
    if (!r) {
      r = 'e' + (++st.seq);
      st.ids.set(el, r);
    }
    st.refs.set(r, el);
    return r;
  }

  const clean = (s, n) => {
    s = (s || '').replace(/\s+/g, ' ').trim();
    n = n || 100;
    return s.length > n ? s.slice(0, n - 1) + '…' : s;
  };
  const q = (s) => JSON.stringify(s);

  function hidden(el) {
    const cs = getComputedStyle(el);
    if (cs.display === 'none') return true;
    if (cs.display === 'contents') return false;
    return cs.visibility === 'hidden' || cs.visibility === 'collapse' || parseFloat(cs.opacity) === 0;
  }

  // A div or span that acts as a button without saying so.
  function clickable(el) {
    if (el.closest('a,button,label,summary')) return false;
    if (el.querySelector('a,button,input,select,textarea,[role],[onclick]')) return false;
    const t = el.innerText;
    if (!t || t.length > 80) return false;
    if (el.hasAttribute('onclick') || Number(el.getAttribute('tabindex')) >= 0 && el.hasAttribute('tabindex')) return true;
    const p = el.parentElement;
    return getComputedStyle(el).cursor === 'pointer' && (!p || getComputedStyle(p).cursor !== 'pointer');
  }

  const textTypes = new Set(['text', 'search', 'email', 'url', 'tel', 'password', 'number', '']);
  function role(el) {
    const explicit = (el.getAttribute('role') || '').split(' ')[0];
    if (explicit && explicit !== 'presentation' && explicit !== 'none' && explicit !== 'generic') return explicit;
    const t = el.tagName;
    switch (t) {
      case 'A': return el.hasAttribute('href') ? 'link' : '';
      case 'BUTTON': case 'SUMMARY': return 'button';
      case 'SELECT': return el.multiple ? 'listbox' : 'combobox';
      case 'TEXTAREA': return 'textbox';
      case 'IMG': return el.getAttribute('alt') ? 'img' : '';
      case 'H1': case 'H2': case 'H3': case 'H4': case 'H5': case 'H6': return 'heading';
      case 'NAV': return 'navigation';
      case 'MAIN': return 'main';
      case 'HEADER': return el.closest('article,section') ? '' : 'banner';
      case 'FOOTER': return el.closest('article,section') ? '' : 'contentinfo';
      case 'ASIDE': return 'complementary';
      case 'FORM': return 'form';
      case 'DIALOG': return 'dialog';
      case 'UL': case 'OL': return 'list';
      case 'LI': return 'listitem';
      case 'TABLE': return 'table';
      case 'TR': return 'row';
      case 'TH': return 'columnheader';
      case 'TD': return 'cell';
      case 'IFRAME': case 'FRAME': return 'iframe';
      case 'INPUT': {
        const ty = (el.getAttribute('type') || '').toLowerCase();
        if (ty === 'hidden') return '';
        if (ty === 'checkbox') return 'checkbox';
        if (ty === 'radio') return 'radio';
        if (ty === 'range') return 'slider';
        if (ty === 'button' || ty === 'submit' || ty === 'reset' || ty === 'image') return 'button';
        if (ty === 'file') return 'button';
        if (textTypes.has(ty)) return el.list ? 'combobox' : 'textbox';
        return 'textbox';
      }
    }
    if (el.isContentEditable && el.getAttribute('contenteditable') !== null) return 'textbox';
    return '';
  }

  const interactiveRoles = new Set(['link', 'button', 'textbox', 'combobox', 'listbox', 'checkbox', 'radio',
    'slider', 'switch', 'tab', 'menuitem', 'menuitemcheckbox', 'menuitemradio', 'option', 'searchbox',
    'spinbutton', 'treeitem']);
  const containerRoles = new Set(['navigation', 'main', 'banner', 'contentinfo', 'complementary', 'form',
    'dialog', 'alertdialog', 'list', 'table', 'row', 'menu', 'menubar', 'tablist', 'tree', 'grid', 'region',
    'search', 'toolbar', 'group', 'radiogroup', 'listbox']);

  function labelText(el) {
    const by = el.getAttribute('aria-labelledby');
    if (by) {
      const t = by.split(/\s+/).map((id) => {
        const n = el.ownerDocument.getElementById(id);
        return n ? n.innerText || n.textContent : '';
      }).join(' ');
      if (t.trim()) return t;
    }
    const a = el.getAttribute('aria-label');
    if (a) return a;
    if (el.labels && el.labels.length) return Array.from(el.labels).map((l) => l.innerText).join(' ');
    return '';
  }

  function name(el, r) {
    let n = labelText(el);
    if (!n && (r === 'textbox' || r === 'combobox' || r === 'searchbox' || r === 'spinbutton'))
      n = el.getAttribute('placeholder') || '';
    if (!n && el.tagName === 'INPUT' && /^(button|submit|reset)$/i.test(el.type)) n = el.value || el.type;
    if (!n && el.tagName === 'INPUT' && el.type === 'image') n = el.alt || '';
    if (!n && r === 'img') n = el.getAttribute('alt') || '';
    if (!n && r !== 'textbox' && r !== 'combobox' && r !== 'list' && r !== 'table' && r !== 'form' &&
      !containerRoles.has(r)) n = el.innerText || '';
    if (!n) n = el.getAttribute('title') || '';
    if (!n && r === 'link') {
      const img = el.querySelector('img[alt]');
      if (img) n = img.alt;
    }
    return clean(n, r === 'heading' ? 160 : 100);
  }

  const lines = [];
  let chars = 0;
  let truncated = false;
  let refs = 0;
  function emit(depth, s) {
    if (truncated) return;
    const line = '  '.repeat(depth) + '- ' + s;
    if (chars + line.length + 1 > maxChars) {
      truncated = true;
      return;
    }
    lines.push(line);
    chars += line.length + 1;
  }

  const skip = new Set(['SCRIPT', 'STYLE', 'NOSCRIPT', 'TEMPLATE', 'SVG', 'svg', 'HEAD', 'META', 'LINK']);

  function describe(el, r) {
    let s = r;
    const n = name(el, r);
    if (n) s += ' ' + q(n);
    if (r === 'heading') s += ' [level=' + (el.tagName.match(/H(\d)/) ? el.tagName[1] : el.getAttribute('aria-level') || 2) + ']';
    if (interactiveRoles.has(r) || el.tabIndex >= 0 && el.hasAttribute('onclick')) {
      s += ' [ref=' + refFor(el) + ']';
      refs++;
    }
    if (el.disabled || el.getAttribute('aria-disabled') === 'true') s += ' [disabled]';
    if (r === 'checkbox' || r === 'radio' || r === 'switch' || el.hasAttribute('aria-checked')) {
      const c = el.checked !== undefined ? el.checked : el.getAttribute('aria-checked') === 'true';
      s += c ? ' [checked]' : ' [unchecked]';
    }
    if (el.getAttribute('aria-expanded')) s += ' [expanded=' + el.getAttribute('aria-expanded') + ']';
    if (el.getAttribute('aria-selected') === 'true') s += ' [selected]';
    if ((r === 'textbox' || r === 'combobox' || r === 'searchbox' || r === 'spinbutton' || r === 'slider') &&
      el.tagName !== 'SELECT') {
      const v = el.isContentEditable ? el.innerText : el.value;
      if (el.type === 'password') s += v ? ' value="••••"' : '';
      else if (v) s += ' value=' + q(clean(v, 120));
    }
    if (el.tagName === 'SELECT') {
      const sel = Array.from(el.selectedOptions || []).map((o) => clean(o.text, 40));
      if (sel.length) s += ' value=' + q(sel.join(', '));
      const opts = Array.from(el.options).slice(0, 12).map((o) => clean(o.text, 30));
      s += ' options=' + q(opts.join(' | ') + (el.options.length > 12 ? ' | …' + el.options.length : ''));
    }
    if (r === 'link') {
      const href = el.getAttribute('href') || '';
      if (href && !href.startsWith('javascript:')) s += ' -> ' + clean(href, 120);
    }
    return s;
  }

  function walk(node, depth) {
    if (truncated) return;
    for (let child = node.firstChild; child; child = child.nextSibling) {
      if (truncated) return;
      if (child.nodeType === 3) {
        if (interactiveOnly) continue;
        const t = clean(child.textContent, 300);
        if (t && child.parentElement && !textOwnedBy(child.parentElement)) emit(depth, 'text: ' + q(t));
        continue;
      }
      if (child.nodeType !== 1) continue;
      visit(child, depth);
    }
  }

  // An element whose text is already shown as its name; its text nodes are not repeated.
  function textOwnedBy(el) {
    for (let e = el; e && e !== document.body; e = e.parentElement) {
      if (e.__adfNamed) return true;
    }
    return false;
  }

  function visit(el, depth) {
    if (skip.has(el.tagName)) return;
    if (el.getAttribute('aria-hidden') === 'true') return;
    if (hidden(el)) return;
    const r = role(el);
    let childDepth = depth;
    if (r) {
      const interactive = interactiveRoles.has(r);
      const container = containerRoles.has(r);
      if (!interactiveOnly || interactive) {
        if (container) {
          if (r !== 'row' && r !== 'list' && r !== 'group' || el.children.length) {
            emit(depth, describe(el, r) + ':');
            childDepth = depth + 1;
          }
        } else {
          emit(depth, describe(el, r));
          if (interactive || r === 'heading' || r === 'img' || r === 'cell' || r === 'columnheader' || r === 'listitem' && el.children.length === 0) {
            el.__adfNamed = true;
          }
        }
      }
      if (r === 'iframe') {
        let doc = null;
        try { doc = el.contentDocument; } catch (e) { doc = null; }
        if (doc && doc.body) {
          walk(doc.body, depth + 1);
        } else {
          emit(depth + 1, 'text: "(cross-origin frame ' + clean(el.src, 80) + ')"');
        }
        return;
      }
      if (interactive && r !== 'listbox' && r !== 'combobox') {
        // Interactive elements are leaves, except menus and lists of options.
        if (el.shadowRoot) walk(el.shadowRoot, childDepth);
        return;
      }
    } else if (clickable(el)) {
      // A clickable div or span without a role.
      emit(depth, 'clickable ' + q(clean(el.innerText, 80)) + ' [ref=' + refFor(el) + ']');
      refs++;
      el.__adfNamed = true;
      return;
    }
    if (el.shadowRoot) walk(el.shadowRoot, childDepth);
    walk(el, childDepth);
  }

  for (const [k, e] of st.refs) if (!e.isConnected) st.refs.delete(k);
  const root = opts.root ? document.querySelector(opts.root) : document.body;
  if (!root) return { text: '', refs: 0, truncated: false, error: 'no element matches ' + opts.root };
  try {
    visit(root, 0);
  } finally {
    // Clear the marks so the page is left as it was.
    const clear = (n) => {
      for (const e of n.querySelectorAll('*')) {
        if (e.__adfNamed) delete e.__adfNamed;
        if (e.shadowRoot) clear(e.shadowRoot);
      }
    };
    clear(document);
  }
  if (truncated) lines.push('- text: "(snapshot truncated; pass a root selector or interactive_only to see the rest)"');
  return { text: lines.join('\n'), refs: refs, truncated: truncated };
})
