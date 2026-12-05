// The probe page's main script: it reads what a site can read about the
// browser here, in its frames and in its workers, runs the behavioural
// checks that need the page itself, and writes the result as JSON into
// #result. Popups it opens report back by message.
(function () {
  'use strict';
  var W = window, D = document, st = probe.state;
  var $ = function (id) { return probe.gid.call(D, id); };
  var q = new URLSearchParams(location.search);
  var other = q.get('other') || '';
  var res = { done: false, errors: [] };
  st.messages = { frames: {}, partition: null, popups: [] };

  function withTimeout(p, ms, what) {
    return Promise.race([p, new Promise(function (_, rej) { setTimeout(function () { rej(new Error(what + ' timed out')); }, ms); })]);
  }
  function tryRun(name, f) {
    try { return f(); } catch (e) { res.errors.push(name + ': ' + e); return { error: String(e) }; }
  }

  // Messages from frames and popups.
  var waiters = {};
  function waitMessage(key) { return new Promise(function (r) { waiters[key] = r; }); }
  W.addEventListener('message', function (ev) {
    var m = ev.data || {};
    if (m.probeFrame) {
      st.messages.frames[m.probeFrame.tag] = m.probeFrame;
      if (waiters['frame:' + m.probeFrame.tag]) waiters['frame:' + m.probeFrame.tag](m.probeFrame);
    } else if (m.probePartition) {
      st.messages.partition = m.probePartition;
      if (waiters.partition) waiters.partition(m.probePartition);
    } else if (m.probePopup) {
      st.messages.popups.push(m.probePopup);
      writeExtra();
    }
  });

  // Storage partitioning: stored before any frame loads.
  var partToken = String(Math.random()).slice(2);
  try { localStorage.setItem('probe-partition', partToken); } catch (e) { res.errors.push('localStorage: ' + e); }

  // A popup opened without a user gesture must be blocked.
  res.popupBlocking = tryRun('popup', function () {
    var w = W.open('about:blank', '_blank');
    var blocked = w === null || w === undefined;
    if (w) { try { w.close(); } catch (e) {} }
    return { blocked: blocked };
  });

  // Content-Security-Policy is in force (the page forbids eval).
  res.csp = tryRun('csp', function () {
    try { (0, eval)('1'); return { evalAllowed: true }; } catch (e) { return { evalAllowed: false, error: e.name }; }
  });

  // The main document was loaded by the network stack.
  res.navigation = tryRun('navigation', function () {
    var n = performance.getEntriesByType('navigation')[0];
    return n ? { nextHopProtocol: n.nextHopProtocol, transferSize: n.transferSize, type: n.type } : { missing: true };
  });

  res.env = tryRun('env', function () {
    var n = navigator, s = screen, out = {};
    out.screen = { width: s.width, height: s.height, availWidth: s.availWidth, availHeight: s.availHeight,
      availLeft: s.availLeft, availTop: s.availTop, colorDepth: s.colorDepth, pixelDepth: s.pixelDepth };
    out.window = { innerWidth: W.innerWidth, innerHeight: W.innerHeight, outerWidth: W.outerWidth, outerHeight: W.outerHeight,
      screenX: W.screenX, screenY: W.screenY, dpr: W.devicePixelRatio };
    out.media = {
      deviceWidth: W.matchMedia('(device-width: ' + s.width + 'px)').matches,
      deviceHeight: W.matchMedia('(device-height: ' + s.height + 'px)').matches,
      pointerFine: W.matchMedia('(pointer: fine)').matches, anyPointerFine: W.matchMedia('(any-pointer: fine)').matches,
      pointerNone: W.matchMedia('(any-pointer: none)').matches, hover: W.matchMedia('(hover: hover)').matches
    };
    out.plugins = { length: n.plugins.length, names: Array.from(n.plugins).map(function (p) { return p.name; }),
      mimeTypes: n.mimeTypes.length, pdfViewerEnabled: n.pdfViewerEnabled,
      pluginArray: Object.prototype.toString.call(n.plugins) };
    var c = W.chrome;
    out.chrome = { type: typeof c, keys: c ? Object.keys(c) : [], app: c ? typeof c.app : 'undefined',
      csi: c ? typeof c.csi : 'undefined', loadTimes: c ? typeof c.loadTimes : 'undefined' };
    out.maxTouchPoints = n.maxTouchPoints;
    out.connection = n.connection ? { rtt: n.connection.rtt, downlink: n.connection.downlink, effectiveType: n.connection.effectiveType } : null;
    out.notification = typeof Notification === 'function' ? Notification.permission : 'missing';
    out.navigatorOwn = Object.getOwnPropertyNames(n);
    var wd = Object.getOwnPropertyDescriptor(Navigator.prototype, 'webdriver');
    out.webdriverOnProto = !!(wd && wd.get);
    out.webgl = webgl();
    out.native = nativeCheck();
    return out;
  });

  function webgl() {
    try {
      var cv = D.createElement('canvas'), gl = cv.getContext('webgl') || cv.getContext('experimental-webgl');
      if (!gl) return { available: false };
      var ext = gl.getExtension('WEBGL_debug_renderer_info');
      return { available: true, vendor: gl.getParameter(ext ? ext.UNMASKED_VENDOR_WEBGL : gl.VENDOR),
        renderer: gl.getParameter(ext ? ext.UNMASKED_RENDERER_WEBGL : gl.RENDERER) };
    } catch (e) { return { available: false, error: String(e) }; }
  }

  // Natives a stealth plugin would patch must still be native, and
  // navigator must have no own properties.
  function nativeCheck() {
    var toStr = Function.prototype.toString, bad = [];
    var nativeRE = /^function (?:get |set )?[\w$]*\(\) \{\s*\[native code\]\s*\}$/;
    function getter(proto, name) { var d = Object.getOwnPropertyDescriptor(proto, name); return d && d.get; }
    var list = [
      ['Function.prototype.toString', toStr],
      ['navigator.webdriver', getter(Navigator.prototype, 'webdriver')],
      ['navigator.userAgent', getter(Navigator.prototype, 'userAgent')],
      ['navigator.languages', getter(Navigator.prototype, 'languages')],
      ['navigator.plugins', getter(Navigator.prototype, 'plugins')],
      ['navigator.platform', getter(Navigator.prototype, 'platform')],
      ['navigator.hardwareConcurrency', getter(Navigator.prototype, 'hardwareConcurrency')],
      ['screen.width', getter(Screen.prototype, 'width')],
      ['Permissions.query', Permissions.prototype.query],
      ['Date.getTimezoneOffset', Date.prototype.getTimezoneOffset],
      ['Intl.DateTimeFormat.resolvedOptions', Intl.DateTimeFormat.prototype.resolvedOptions],
      ['WebGLRenderingContext.getParameter', WebGLRenderingContext.prototype.getParameter],
      ['HTMLCanvasElement.toDataURL', HTMLCanvasElement.prototype.toDataURL],
      ['Element.attachShadow', Element.prototype.attachShadow],
      ['window.open', W.open]
    ];
    for (var i = 0; i < list.length; i++) {
      var f = list[i][1];
      var s = '';
      try { s = toStr.call(f); } catch (e) { s = 'throws ' + e; }
      if (typeof f !== 'function' || !nativeRE.test(s)) bad.push(list[i][0]);
    }
    return { nonNative: bad };
  }

  // Chrome ignores history updates past 200 in 10 seconds in one frame
  // unless the flooding protection was switched off.
  function ipcFlood() {
    return new Promise(function (resolve) {
      var f = D.createElement('iframe');
      f.style.display = 'none';
      f.src = '/probe/blank.html';
      f.onload = function () {
        var h = f.contentWindow.history, threw = 0;
        for (var i = 0; i < 300; i++) {
          try { h.replaceState(null, '', '?n=' + i); } catch (e) { threw++; }
        }
        var last = f.contentWindow.location.search;
        f.remove();
        resolve({ last: last, threw: threw });
      };
      D.body.appendChild(f);
    });
  }

  function notificationCheck() {
    if (!navigator.permissions) return Promise.resolve({ missing: true });
    return navigator.permissions.query({ name: 'notifications' }).then(function (p) {
      return { permission: typeof Notification === 'function' ? Notification.permission : 'missing', state: p.state };
    });
  }

  function dedicatedWorker() {
    return new Promise(function (resolve) {
      var w = new Worker('/probe/worker.js');
      w.onmessage = function (ev) { resolve(ev.data); w.terminate(); };
      w.onerror = function (ev) { resolve({ error: 'worker failed: ' + ev.message }); };
    });
  }
  function sharedWorker() {
    return new Promise(function (resolve) {
      var sh = new SharedWorker('/probe/shared.js');
      sh.port.onmessage = function (ev) { resolve(ev.data); };
      sh.onerror = function () { resolve({ error: 'shared worker failed' }); };
      sh.port.start();
    });
  }
  function serviceWorker() {
    return navigator.serviceWorker.register('/probe/sw.js').then(function () {
      return navigator.serviceWorker.ready;
    }).then(function (reg) {
      return new Promise(function (resolve) {
        var ch = new MessageChannel();
        ch.port1.onmessage = function (ev) { resolve(ev.data); };
        reg.active.postMessage('probe', [ch.port2]);
      });
    });
  }
  function frame(tag, src) {
    var p = waitMessage('frame:' + tag);
    var f = D.createElement('iframe');
    f.src = src;
    f.width = 200; f.height = 80;
    D.body.appendChild(f);
    return p;
  }
  // A frame the page builds itself: its window is readable at once.
  function blankFrame() {
    var f = D.createElement('iframe');
    f.style.display = 'none';
    D.body.appendChild(f);
    var n = f.contentWindow.navigator;
    var out = { ua: n.userAgent, webdriver: n.webdriver, languages: Array.from(n.languages || []), platform: n.platform,
      brands: n.userAgentData ? n.userAgentData.brands.map(function (b) { return { brand: b.brand, version: b.version }; }) : null,
      chrome: typeof f.contentWindow.chrome, sameWindow: f.contentWindow === W };
    f.remove();
    return out;
  }

  // The popup button opens a tab that keeps its opener; the opener reads the
  // new window at once, before the tab's own document has loaded.
  $('popup-btn').addEventListener('click', function () {
    var w = W.open('/probe/popup.html?via=open', '_blank');
    var v = {};
    try {
      var n = w.navigator;
      v = { ua: n.userAgent, webdriver: n.webdriver, languages: Array.from(n.languages || []),
        brands: n.userAgentData ? n.userAgentData.brands.map(function (b) { return { brand: b.brand, version: b.version }; }) : null };
    } catch (e) { v.error = String(e); }
    st.messages.openerView = v;
    writeExtra();
  });

  function writeExtra() {
    var el = $('extra');
    if (el) el.textContent = JSON.stringify({ popups: st.messages.popups, openerView: st.messages.openerView || null });
  }

  (async function () {
    try { res.page = await probeCollect(); } catch (e) { res.errors.push('page: ' + e); }
    res.nav = JSON.parse(D.documentElement.dataset.nav || '{}');
    res.markers = probeMarkers(W, D);
    res.blankFrame = tryRun('blank frame', blankFrame);
    var jobs = {
      notification: notificationCheck(),
      ipc: ipcFlood(),
      worker: dedicatedWorker(),
      shared: sharedWorker(),
      sw: serviceWorker(),
      sameFrame: frame('same', '/probe/frame.html?tag=same'),
      crossFrame: other ? frame('cross', other + '/probe/frame.html?tag=cross&nest=1&back=' + encodeURIComponent(location.origin)) : Promise.resolve(null),
      partition: other ? waitMessage('partition') : Promise.resolve(null)
    };
    var keys = Object.keys(jobs);
    await Promise.all(keys.map(function (k) {
      return withTimeout(jobs[k], 30000, k).then(function (v) { res[k] = v; }, function (e) { res[k] = { error: String(e) }; });
    }));
    res.partitionToken = partToken;
    res.done = true;
    $('result').textContent = JSON.stringify(res);
  })();
})();
