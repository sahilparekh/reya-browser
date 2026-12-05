// The recording probe. It runs in the page's own world and looks for any sign that the page is
// being recorded: new globals, DOM changes the page did not make, messages, patched built-ins,
// extra requests and extra frames. Meanwhile it does what a recorder would want to watch or patch
// (a password field switched to text and back, a CSSOM rule, a shadow root, history changes). It
// writes what it saw into #rec as JSON, again and again.
(function () {
  'use strict';
  var before = new Set(Object.getOwnPropertyNames(window));
  var foreign = [];
  var messages = [];
  var out = null;
  var mo = new MutationObserver(function (list) {
    list.forEach(function (m) {
      var t = m.target;
      if (out && (t === out || out.contains(t))) return;
      if (t.id === 'live' || (t.parentNode && t.parentNode.id === 'live')) return;
      if (m.type === 'attributes' && m.attributeName === 'type' && (t.id === 'pw' || t.id === 'pw2')) return;
      if (m.type === 'childList' && t.id === 'host') return;
      var what = m.type + ':' + (m.attributeName || '');
      m.addedNodes.forEach(function (n) { what += ' +' + n.nodeName; });
      m.removedNodes.forEach(function (n) { what += ' -' + n.nodeName; });
      foreign.push(what);
    });
  });
  addEventListener('message', function (e) {
    var d = e.data;
    try { d = typeof d === 'string' ? d : JSON.stringify(d); } catch (_) { d = String(d); }
    messages.push(String(d).slice(0, 80));
  }, true);
  function native(o, p, kind) {
    var d = Object.getOwnPropertyDescriptor(o, p);
    if (!d) return 'missing';
    var f = kind === 'get' ? d.get : kind === 'set' ? d.set : d.value;
    return /\[native code\]/.test(Function.prototype.toString.call(f)) ? 'native' : 'patched';
  }
  var seq = 0;
  function report() {
    seq++;
    var added = Object.getOwnPropertyNames(window).filter(function (k) { return !before.has(k); });
    var d = {
      'HTMLInputElement.value.get': native(HTMLInputElement.prototype, 'value', 'get'),
      'HTMLInputElement.value.set': native(HTMLInputElement.prototype, 'value', 'set'),
      'CSSStyleSheet.insertRule': native(CSSStyleSheet.prototype, 'insertRule'),
      'Element.attachShadow': native(Element.prototype, 'attachShadow'),
      'Element.matches': native(Element.prototype, 'matches'),
      'Element.closest': native(Element.prototype, 'closest'),
      'EventTarget.addEventListener': native(EventTarget.prototype, 'addEventListener'),
      'Node.appendChild': native(Node.prototype, 'appendChild'),
      'History.pushState': native(History.prototype, 'pushState'),
      'MutationObserver': /\[native code\]/.test(Function.prototype.toString.call(MutationObserver)) ? 'native' : 'patched',
    };
    out.textContent = JSON.stringify({
      seq: seq,
      globals: added,
      foreign: foreign.slice(0, 20),
      foreignCount: foreign.length,
      messages: messages.slice(0, 20),
      patched: Object.keys(d).filter(function (k) { return d[k] !== 'native'; }),
      // Requests other than the page's own script.
      resources: performance.getEntriesByType('resource').map(function (e) { return e.name; })
        .filter(function (u) { return !/\/probe\/rec\.js$/.test(u); }),
      frames: document.querySelectorAll('iframe').length,
      rrAttrs: document.querySelectorAll('[data-rr-is-password],[__rrwebUntaintedMutationObserver],.rr-block').length,
    });
  }
  var n = 0;
  function poke() {
    n++;
    var pw = document.getElementById('pw');
    pw.type = pw.type === 'password' ? 'text' : 'password';
    var pw2 = document.getElementById('pw2');
    pw2.type = pw2.type === 'password' ? 'text' : 'password';
    var live = document.getElementById('live');
    live.textContent = 'tick ' + n;
    live.setAttribute('data-n', String(n));
    try { document.styleSheets[0].insertRule('.r' + n + '{color:red}', 0); } catch (_) {}
    var host = document.getElementById('host');
    if (!host.shadowRoot) host.attachShadow({ mode: 'open' }).textContent = 'shadow';
    history.replaceState({ n: n }, '', location.pathname + '?n=' + n);
  }
  document.addEventListener('DOMContentLoaded', function () {
    out = document.getElementById('rec');
    // From here on the parser is done: every change is the page's own or someone else's.
    mo.observe(document, { subtree: true, childList: true, attributes: true, characterData: true });
    setInterval(function () { poke(); report(); }, 150);
    report();
  });
})();
