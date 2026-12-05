// The probe page's first script. It runs before anything else on the page
// and:
//   - records the window's own properties as they were at the start;
//   - hooks DOM functions in the page's own world, so a script that is not
//     the page's (an automation tool evaluating in this world) is counted,
//     with its stack;
//   - checks again and again whether console arguments are being serialized
//     for a protocol client (what enabling the Runtime domain does);
//   - records every input event with what a detection script looks at.
// It writes what it found into #live a few times a second. The page's own
// code never calls the hooked functions; it keeps the originals.
var probe = (function () {
  'use strict';
  var W = window, D = document;
  var defineProperty = Object.defineProperty, ownNames = Object.getOwnPropertyNames;
  var hasOwn = Object.prototype.hasOwnProperty, stringify = JSON.stringify;
  var consoleDebug = console.debug;
  var gid = Document.prototype.getElementById;
  var st = {
    baseline: ownNames(W),
    earlyMarkers: probeMarkers(W, D),
    early: {
      ua: navigator.userAgent, webdriver: navigator.webdriver,
      brands: navigator.userAgentData ? navigator.userAgentData.brands.map(function (b) { return b.brand + '/' + b.version; }) : null
    },
    hookCalls: {}, stacks: [], rt: { checks: 0, hits: 0, first: null, last: null }, events: [], seq: 0
  };

  // Main-world execution: calls of these from anywhere but the page.
  var hooked = [];
  function hook(proto, owner, name) {
    var orig = proto[name];
    if (typeof orig !== 'function') return;
    var label = owner + '.' + name;
    hooked.push(label);
    proto[name] = function () {
      st.hookCalls[label] = (st.hookCalls[label] || 0) + 1;
      if (st.stacks.length < 20) st.stacks.push(String(new Error('probe').stack));
      return orig.apply(this, arguments);
    };
  }
  ['querySelector', 'querySelectorAll', 'getElementById', 'getElementsByClassName', 'getElementsByTagName',
    'getElementsByName', 'evaluate', 'createTreeWalker', 'elementFromPoint', 'elementsFromPoint'].forEach(function (n) {
    hook(Document.prototype, 'Document', n);
  });
  ['querySelector', 'querySelectorAll', 'getElementsByClassName', 'getElementsByTagName', 'getBoundingClientRect',
    'getClientRects', 'closest', 'matches', 'getAttribute', 'scrollIntoView'].forEach(function (n) {
    hook(Element.prototype, 'Element', n);
  });
  hook(HTMLElement.prototype, 'HTMLElement', 'click');
  hook(HTMLElement.prototype, 'HTMLElement', 'focus');

  // Console serialization: with the Runtime domain on, Chrome turns every
  // console argument into a remote object, which formats an error's stack
  // (running Error.prepareStackTrace, and older versions' stack getters)
  // and reads its name once more than a plain console call does.
  function rtCheck() {
    var r = { stackGetter: 0, nameReads: 0, prepare: 0 };
    var e1 = new Error('probe');
    defineProperty(e1, 'stack', { configurable: true, get: function () { r.stackGetter++; return ''; } });
    var e2 = new Error('probe');
    defineProperty(e2, 'name', { configurable: true, get: function () { r.nameReads++; return 'Error'; } });
    var had = hasOwn.call(Error, 'prepareStackTrace'), prev = Error.prepareStackTrace;
    Error.prepareStackTrace = function () { r.prepare++; return 'Error: probe'; };
    var e3 = new Error('probe');
    try {
      consoleDebug.call(console, e1);
      consoleDebug.call(console, e2);
      consoleDebug.call(console, e3);
    } finally {
      if (had) Error.prepareStackTrace = prev; else delete Error.prepareStackTrace;
    }
    return r;
  }

  // Input events, as a behavioural script records them.
  var types = ['pointerover', 'pointerdown', 'pointermove', 'pointerup', 'mouseover', 'mousemove', 'mousedown', 'mouseup',
    'click', 'dblclick', 'contextmenu', 'keydown', 'keypress', 'keyup', 'input', 'wheel'];
  function rec(e) {
    if (st.events.length >= 4000) return;
    st.events.push({
      t: e.type, tr: e.isTrusted, ts: Math.round(e.timeStamp * 1000) / 1000,
      x: e.clientX, y: e.clientY, sx: e.screenX, sy: e.screenY, mx: e.movementX, my: e.movementY,
      b: e.button, bs: e.buttons, d: e.detail, pt: e.pointerType, pid: e.pointerId, pr: e.pressure,
      k: e.key, c: e.code, kc: e.keyCode, rep: e.repeat, tg: (e.target && e.target.id) || ''
    });
  }
  types.forEach(function (t) { W.addEventListener(t, rec, true); });

  var lastEvents = -1;
  function tick() {
    st.seq++;
    var r = rtCheck();
    st.rt.checks++;
    if (r.stackGetter || r.prepare || r.nameReads > 1) {
      st.rt.hits++;
      if (!st.rt.first) st.rt.first = r;
    }
    st.rt.last = r;
    var now = ownNames(W), base = {}, added = [];
    for (var i = 0; i < st.baseline.length; i++) base[st.baseline[i]] = true;
    for (var j = 0; j < now.length; j++) if (!base[now[j]] && !/^\d+$/.test(now[j])) added.push(now[j]);
    var live = gid.call(D, 'live');
    if (live) {
      live.textContent = stringify({
        seq: st.seq, rt: st.rt, hookCalls: st.hookCalls, hooked: hooked, stacks: st.stacks, added: added,
        markers: probeMarkers(W, D), earlyMarkers: st.earlyMarkers, early: st.early, events: st.events.length,
        win: [W.outerWidth, W.outerHeight, W.screenX, W.screenY, W.innerWidth, W.innerHeight]
      });
    }
    var ev = gid.call(D, 'events');
    if (ev && st.events.length !== lastEvents) {
      lastEvents = st.events.length;
      ev.textContent = stringify(st.events);
    }
  }
  setInterval(tick, 200);
  W.addEventListener('DOMContentLoaded', tick);

  return { state: st, hooked: hooked, gid: gid };
})();
