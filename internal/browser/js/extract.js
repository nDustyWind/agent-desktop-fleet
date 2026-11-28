// Called with {format, selector, fields, maxChars}. Returns {data} or {error}.
//   text      the visible text of the page, or of the elements matching selector
//   markdown  the same as Markdown, keeping headings, links, lists, tables and code
//   html      outer HTML
//   links     [{text, href}] with absolute URLs
//   fields    one record per element matching selector; fields maps a name to a selector
//             inside it, optionally ending in @attribute (such as "a@href"), or "" for the
//             element itself. Without @, a field is the element's text.
(function (a) {
  const maxChars = a.maxChars || 100000;
  const cut = (s) => (s.length > maxChars ? s.slice(0, maxChars) + '\n…(truncated)' : s);
  const roots = a.selector ? Array.from(document.querySelectorAll(a.selector)) : [document.body];
  if (a.selector && roots.length === 0 && a.format !== 'fields') return { error: 'no element matches ' + a.selector };
  const abs = (u) => {
    try { return new URL(u, document.baseURI).href; } catch (e) { return u || ''; }
  };
  const clean = (s) => (s || '').replace(/[ \t\f\v ]+/g, ' ').replace(/\n\s*\n\s*\n+/g, '\n\n').trim();

  switch (a.format || 'text') {
    case 'text':
      return { data: cut(roots.map((r) => clean(r.innerText)).join('\n\n')) };
    case 'html':
      return { data: cut(roots.map((r) => r.outerHTML).join('\n')) };
    case 'links': {
      const seen = new Set();
      const out = [];
      for (const r of roots) {
        for (const l of r.querySelectorAll('a[href]')) {
          const href = abs(l.getAttribute('href'));
          if (!href || href.startsWith('javascript:') || seen.has(href)) continue;
          seen.add(href);
          out.push({ text: clean(l.innerText || l.getAttribute('aria-label') || l.title).slice(0, 200), href: href });
          if (out.length >= 2000) break;
        }
      }
      return { data: out };
    }
    case 'fields': {
      if (!a.fields || !Object.keys(a.fields).length) return { error: 'fields needs at least one field' };
      const items = a.selector ? roots : [document.documentElement];
      const pick = (el, spec) => {
        let sel = spec, attr = '';
        const at = spec.lastIndexOf('@');
        if (at >= 0) {
          sel = spec.slice(0, at).trim();
          attr = spec.slice(at + 1).trim();
        }
        const target = sel ? el.querySelector(sel) : el;
        if (!target) return null;
        if (!attr) return clean(target.innerText || target.textContent);
        const v = target.getAttribute(attr);
        if (v === null) return null;
        return attr === 'href' || attr === 'src' || attr === 'action' ? abs(v) : v;
      };
      const out = items.slice(0, 5000).map((el) => {
        const rec = {};
        for (const [k, spec] of Object.entries(a.fields)) {
          try { rec[k] = pick(el, spec); } catch (e) { return { error: 'field ' + k + ': ' + e.message }; }
        }
        return rec;
      });
      return { data: out };
    }
    case 'markdown':
      return { data: cut(roots.map(markdown).join('\n\n').replace(/\n{3,}/g, '\n\n').trim()) };
  }
  return { error: 'unknown format ' + a.format + ' (want text, markdown, html, links or fields)' };

  function markdown(root) {
    const skip = new Set(['SCRIPT', 'STYLE', 'NOSCRIPT', 'TEMPLATE', 'SVG', 'svg', 'HEAD', 'IFRAME', 'CANVAS', 'BUTTON', 'SELECT', 'OPTION']);
    const hidden = (el) => {
      const cs = getComputedStyle(el);
      return cs.display === 'none' || cs.visibility === 'hidden' || el.getAttribute('aria-hidden') === 'true';
    };
    const inline = (node) => {
      let s = '';
      for (let c = node.firstChild; c; c = c.nextSibling) s += one(c);
      return s;
    };
    // one renders a single node inline.
    const one = (c) => {
      if (c.nodeType === 3) return c.textContent.replace(/\s+/g, ' ');
      if (c.nodeType !== 1 || skip.has(c.tagName) || hidden(c)) return '';
      const t = c.tagName;
      if (t === 'A' && c.getAttribute('href')) {
        const text = inline(c).replace(/\s+/g, ' ').trim();
        return text ? '[' + text + '](' + abs(c.getAttribute('href')) + ')' : '';
      }
      if (t === 'STRONG' || t === 'B') {
        const x = inline(c).trim();
        return x ? '**' + x + '**' : '';
      }
      if (t === 'EM' || t === 'I') {
        const x = inline(c).trim();
        return x ? '*' + x + '*' : '';
      }
      if (t === 'CODE') return '`' + c.textContent + '`';
      if (t === 'IMG') {
        const alt = c.getAttribute('alt');
        return alt ? '![' + alt + '](' + abs(c.getAttribute('src')) + ')' : '';
      }
      if (t === 'BR') return '\n';
      if (block.has(t)) return '\n' + blockOf(c) + '\n';
      return inline(c);
    };
    const block = new Set(['P', 'DIV', 'SECTION', 'ARTICLE', 'MAIN', 'HEADER', 'FOOTER', 'NAV', 'ASIDE', 'H1', 'H2', 'H3',
      'H4', 'H5', 'H6', 'UL', 'OL', 'LI', 'PRE', 'BLOCKQUOTE', 'TABLE', 'FORM', 'FIGURE', 'DL', 'DT', 'DD', 'HR', 'DETAILS', 'SUMMARY']);
    const blockOf = (el) => {
      const t = el.tagName;
      if (/^H[1-6]$/.test(t)) return '\n' + '#'.repeat(+t[1]) + ' ' + inline(el).replace(/\s+/g, ' ').trim() + '\n';
      if (t === 'PRE') return '\n```\n' + el.innerText.replace(/\n$/, '') + '\n```\n';
      if (t === 'HR') return '\n---\n';
      if (t === 'BLOCKQUOTE') return children(el).split('\n').map((l) => '> ' + l).join('\n');
      if (t === 'UL' || t === 'OL') {
        let i = 0;
        const items = [];
        for (const li of el.children) {
          if (li.tagName !== 'LI' || hidden(li)) continue;
          i++;
          const body = children(li).trim().replace(/\n/g, '\n   ');
          if (body) items.push((t === 'OL' ? i + '. ' : '- ') + body);
        }
        return '\n' + items.join('\n') + '\n';
      }
      if (t === 'TABLE') {
        const rows = Array.from(el.rows).filter((r) => !hidden(r)).slice(0, 500).map((r) =>
          Array.from(r.cells).map((c) => inline(c).replace(/\s+/g, ' ').replace(/\|/g, '\\|').trim()));
        if (!rows.length) return '';
        const n = Math.max(...rows.map((r) => r.length));
        const line = (r) => '| ' + Array.from({ length: n }, (_, i) => r[i] || '').join(' | ') + ' |';
        return '\n' + [line(rows[0]), line(Array(n).fill('---')), ...rows.slice(1).map(line)].join('\n') + '\n';
      }
      return children(el);
    };
    const children = (el) => {
      let out = '';
      let run = '';
      const flush = () => {
        const x = run.replace(/[ \t]+/g, ' ').replace(/ *\n */g, '\n').trim();
        if (x) out += '\n' + x + '\n';
        run = '';
      };
      for (let c = el.firstChild; c; c = c.nextSibling) {
        if (c.nodeType === 3) { run += c.textContent.replace(/\s+/g, ' '); continue; }
        if (c.nodeType !== 1 || skip.has(c.tagName) || hidden(c)) continue;
        if (block.has(c.tagName)) {
          flush();
          out += '\n' + blockOf(c) + '\n';
        } else {
          run += one(c);
        }
      }
      flush();
      return out.replace(/\n{3,}/g, '\n\n');
    };
    return children(root).trim();
  }
})
