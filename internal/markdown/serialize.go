package markdown

// SerializeScript is a JavaScript function expression that returns the
// rendered part of a document (or of one element) as HTML, for Convert.
// Run it in an isolated world, never the page's main world:
//
//	(SerializeScript)(el, maxChars)
//
// el is the element to serialize, or null for the whole document; maxChars
// caps the result (default 8,388,608 UTF-16 units; the HTML is cut there).
//
// Compared with outerHTML it:
//   - drops what the page does not show: elements whose computed display is
//     none or content-visibility hidden, the text of visibility:hidden
//     elements, and scripts, styles, templates, media and embedded objects;
//   - writes open shadow roots in place of their host's children, with slots
//     filled by their assigned nodes, and the documents of same-origin
//     iframes inside a <div data-frame>;
//   - writes link and image URLs absolute, and starts with <title> and a
//     <base href> holding the document's base URL;
//   - keeps only the attributes Convert uses, and never writes form values:
//     no value attribute except a button's caption, no textarea content, no
//     selected option. Values typed into fields are never read.
//
// Elements nested deeper than 400 levels are written as their shown text
// only, by the same rules.
//
// Closed shadow roots and cross-origin frames are out of reach of page
// scripts and are left out.
const SerializeScript = `(function (el, maxChars) {
  maxChars = maxChars > 0 ? maxChars : 8388608;
  var SKIP = {SCRIPT:1, STYLE:1, NOSCRIPT:1, TEMPLATE:1, CANVAS:1, OBJECT:1, EMBED:1, VIDEO:1, AUDIO:1,
    HEAD:1, LINK:1, META:1, BASE:1, DATALIST:1, SOURCE:1, TRACK:1, MAP:1, PARAM:1, FRAMESET:1, FRAME:1,
    APPLET:1, PORTAL:1, svg:1, SVG:1};
  var VOID = {AREA:1, BR:1, COL:1, HR:1, IMG:1, INPUT:1, WBR:1};
  var KEEP = ['href', 'src', 'alt', 'title', 'aria-label', 'aria-labelledby', 'aria-hidden', 'id', 'for', 'type',
    'name', 'placeholder', 'role', 'colspan', 'rowspan', 'start', 'reversed', 'class', 'lang', 'data-lang',
    'data-language', 'required', 'multiple', 'open', 'label', 'dir', 'alttext', 'autocomplete', 'hidden'];
  var BUTTON = {submit:1, button:1, reset:1, image:1};
  var out = [], len = 0, full = false;
  function esc(s) { return s.replace(/[&<>]/g, function (c) { return c === '&' ? '&amp;' : c === '<' ? '&lt;' : '&gt;'; }); }
  function escA(s) { return s.replace(/[&"<]/g, function (c) { return c === '&' ? '&amp;' : c === '"' ? '&quot;' : '&lt;'; }); }
  function push(s) {
    if (full) return;
    if (len + s.length > maxChars) { out.push(s.slice(0, maxChars - len)); full = true; return; }
    len += s.length; out.push(s);
  }
  function style(e) { try { return getComputedStyle(e); } catch (x) { return null; } }
  function attrs(e, tag) {
    var s = '';
    for (var i = 0; i < KEEP.length; i++) {
      var k = KEEP[i], v = e.getAttribute(k);
      if (v === null) continue;
      if (k === 'href' && (tag === 'A' || tag === 'AREA')) v = e.href || v;
      else if (k === 'src' && tag === 'IMG') v = e.currentSrc || e.src || v;
      if ((k === 'href' || k === 'src') && /^\s*data:/i.test(v)) v = 'data:';
      if (v.length > 4096) v = v.slice(0, 4096);
      s += ' ' + k + '="' + escA(v) + '"';
    }
    if (tag === 'INPUT') {
      var t = (e.getAttribute('type') || '').toLowerCase();
      if (BUTTON[t] && e.hasAttribute('value')) s += ' value="' + escA(e.getAttribute('value')) + '"';
    } else if (tag === 'LI' && e.hasAttribute('value')) {
      s += ' value="' + escA(e.getAttribute('value')) + '"';
    }
    return s;
  }
  function textHidden(t) {
    var p = t.parentNode;
    if (p && p.nodeType === 11) p = p.host;
    if (!p || p.nodeType !== 1) return false;
    var cs = style(p);
    return !!cs && cs.visibility !== 'visible';
  }
  // Below 400 levels only shown text is written, without elements, by a
  // loop rather than recursion; the same elements are left out.
  function deepText(root) {
    var stack = [root];
    while (stack.length && !full) {
      var n = stack.pop();
      if (n.nodeType === 3) { if (!textHidden(n)) push(esc(n.data)); continue; }
      if (n.nodeType !== 1 && n.nodeType !== 11) continue;
      if (n.nodeType === 1) {
        var tag = n.tagName.toUpperCase();
        if (SKIP[tag] || SKIP[n.tagName] || tag === 'IFRAME' || tag === 'TEXTAREA' || tag === 'SELECT' ||
            tag === 'INPUT' || n.getAttribute('aria-hidden') === 'true') continue;
        var cs = style(n);
        if (cs && (cs.display === 'none' || cs.contentVisibility === 'hidden')) continue;
        if (tag === 'SLOT') {
          var as = n.assignedNodes({flatten: true});
          if (as.length) { for (var i = as.length - 1; i >= 0; i--) stack.push(as[i]); continue; }
        }
        if (n.shadowRoot) n = n.shadowRoot;
      }
      push(' ');
      for (var c = n.lastChild; c; c = c.previousSibling) stack.push(c);
    }
  }
  function kids(n, depth) {
    for (var c = n.firstChild; c && !full; c = c.nextSibling) node(c, depth);
  }
  function node(n, depth) {
    if (n.nodeType === 3) { if (!textHidden(n)) push(esc(n.data)); return; }
    if (n.nodeType !== 1) return;
    var tag = n.tagName.toUpperCase();
    if (SKIP[tag] || SKIP[n.tagName]) return;
    if (depth > 400) { deepText(n); return; }
    var cs = style(n);
    if (cs && (cs.display === 'none' || cs.contentVisibility === 'hidden')) return;
    if (tag === 'IFRAME') {
      var d = null;
      try { d = n.contentDocument; } catch (x) {}
      if (d && d.body) { push('<div data-frame="1">'); kids(d.body, depth + 1); push('</div>'); }
      return;
    }
    if (tag === 'SLOT') {
      var as = n.assignedNodes({flatten: true});
      if (as.length) { for (var i = 0; i < as.length && !full; i++) node(as[i], depth + 1); }
      else kids(n, depth + 1);
      return;
    }
    if (VOID[tag] && cs && cs.visibility !== 'visible') return;
    var t = tag.toLowerCase();
    if (n.namespaceURI === 'http://www.w3.org/1998/Math/MathML') t = n.localName;
    push('<' + t + attrs(n, tag) + '>');
    if (VOID[tag]) return;
    if (tag !== 'TEXTAREA') kids(n.shadowRoot || n, depth + 1);
    push('</' + t + '>');
  }
  push('<!DOCTYPE html><html><head><title>' + esc(document.title || '') + '</title><base href="' +
    escA(document.baseURI || '') + '"></head><body>');
  if (el && el.nodeType === 1) node(el, 0);
  else if (document.body) kids(document.body.shadowRoot || document.body, 0);
  push('</body></html>');
  return out.join('');
})`
