// Collects what any script can read about the browser's identity. It runs in
// pages, frames, popups and workers; nothing here changes anything.
var probeCollect = async function () {
  var n = self.navigator, d = n.userAgentData, r = {};
  r.ua = n.userAgent;
  r.platform = n.platform;
  r.language = n.language;
  r.languages = Array.from(n.languages || []);
  r.hardwareConcurrency = n.hardwareConcurrency;
  r.deviceMemory = n.deviceMemory;
  r.webdriver = n.webdriver;
  var dtf = Intl.DateTimeFormat().resolvedOptions();
  r.tz = dtf.timeZone;
  r.locale = dtf.locale;
  r.numberLocale = new Intl.NumberFormat().resolvedOptions().locale;
  var jan = new Date(2026, 0, 15, 12), jul = new Date(2026, 6, 15, 12);
  r.offsetJan = jan.getTimezoneOffset();
  r.offsetJul = jul.getTimezoneOffset();
  r.intlOffsetJan = intlOffset(r.tz, jan);
  r.intlOffsetJul = intlOffset(r.tz, jul);
  if (d) {
    r.brands = d.brands.map(function (b) { return { brand: b.brand, version: b.version }; });
    r.mobile = d.mobile;
    r.uaPlatform = d.platform;
    try {
      var h = await d.getHighEntropyValues(['architecture', 'bitness', 'model', 'platformVersion', 'fullVersionList', 'uaFullVersion']);
      r.high = {
        architecture: h.architecture, bitness: h.bitness, model: h.model, platformVersion: h.platformVersion,
        uaFullVersion: h.uaFullVersion,
        fullVersionList: (h.fullVersionList || []).map(function (b) { return { brand: b.brand, version: b.version }; })
      };
    } catch (e) { r.highError = String(e); }
  }
  if (typeof window !== 'undefined' && self.screen) r.geo = await probeGeometryLaidOut();
  try {
    var res = await fetch('/probe/echo', { cache: 'no-store' });
    r.headers = await res.json();
  } catch (e) { r.fetchError = String(e); }
  return r;

  // intlOffset is what getTimezoneOffset should say for zone at date,
  // computed from the zone's own rules.
  function intlOffset(zone, date) {
    try {
      var parts = new Intl.DateTimeFormat('en-US', { timeZone: zone, timeZoneName: 'longOffset' }).formatToParts(date);
      for (var i = 0; i < parts.length; i++) {
        if (parts[i].type !== 'timeZoneName') continue;
        var m = /GMT(?:([+-])(\d{1,2}):?(\d{2})?)?/.exec(parts[i].value);
        if (!m || !m[1]) return 0;
        var mins = parseInt(m[2], 10) * 60 + parseInt(m[3] || '0', 10);
        return m[1] === '+' ? -mins : mins;
      }
    } catch (e) { return null; }
    return null;
  }
};

// probeMarkers lists what automation tools are known to leave in a
// document: well-known global names, attributes on the root element, and
// native functions with an empty name (what a protocol binding put on the
// window looks like).
var probeMarkers = function (win, doc) {
  var names = /cdc_|wdc_|selenium|webdriver|fxdriver|driver_evaluate|playwright|puppeteer|phantom|nightmare|watir|domautomation|__pw|_pwinit|__nightmare|\$chrome_asyncScriptInfo/i;
  var out = { globals: [], docProps: [], rootAttrs: [], bindings: [] };
  var toStr = Function.prototype.toString;
  var own = [];
  try { own = Object.getOwnPropertyNames(win); } catch (e) { out.error = String(e); }
  for (var i = 0; i < own.length; i++) {
    var k = own[i];
    if (names.test(k)) out.globals.push(k);
    var desc;
    try { desc = Object.getOwnPropertyDescriptor(win, k); } catch (e) { continue; }
    if (!desc || !('value' in desc) || typeof desc.value !== 'function') continue;
    var f = desc.value;
    if (f.name === '' && /\[native code\]\s*\}$/.test(toStr.call(f))) out.bindings.push(k);
  }
  if (doc) {
    var dk = Object.getOwnPropertyNames(doc);
    for (var j = 0; j < dk.length; j++) if (names.test(dk[j])) out.docProps.push(dk[j]);
    var attrs = doc.documentElement ? doc.documentElement.attributes : [];
    for (var a = 0; a < attrs.length; a++) {
      if (/^(webdriver|selenium|driver)$/i.test(attrs[a].name)) out.rootAttrs.push(attrs[a].name);
    }
  }
  return out;
};

// probeGeometry reads the screen and window the way fingerprinting scripts
// do, from every API that tells: screen, the window's place and sizes, the
// visual viewport, and the CSS media features that describe the display.
// They must all describe one display and one window on it.
var probeGeometry = function () {
  var s = screen, W = window, mm = function (q) { try { return W.matchMedia(q).matches; } catch (e) { return false; } };
  var g = {
    screen: [s.width, s.height, s.availWidth, s.availHeight, s.availLeft, s.availTop, s.colorDepth, s.pixelDepth],
    win: [W.outerWidth, W.outerHeight, W.innerWidth, W.innerHeight, W.screenX, W.screenY],
    dpr: W.devicePixelRatio,
    vv: W.visualViewport ? [W.visualViewport.width, W.visualViewport.height, W.visualViewport.scale] : null,
    media: {
      deviceWidth: mm('(device-width: ' + s.width + 'px)'), deviceHeight: mm('(device-height: ' + s.height + 'px)'),
      aspect: mm('(device-aspect-ratio: ' + s.width + '/' + s.height + ')'),
      resolution: mm('(resolution: ' + W.devicePixelRatio + 'dppx)'),
      color: [6, 8, 10, 12, 16].filter(function (c) { return mm('(color: ' + c + ')'); }),
      p3: mm('(color-gamut: p3)'), rec2020: mm('(color-gamut: rec2020)'), hdr: mm('(dynamic-range: high)'),
      landscape: mm('(orientation: landscape)')
    }
  };
  return g;
};

// probeGeometryLaidOut is probeGeometry once the window has its size: a
// frame in a renderer of its own (a cross-site frame) can run before its
// view size arrives and read 0 for every window metric, as in a real Chrome;
// that is a matter of timing, not something the browser shows for good.
// It gives up after three seconds and reports what it read (waited says how
// long it waited, in milliseconds).
var probeGeometryLaidOut = async function () {
  var start = Date.now(), g = probeGeometry();
  while ((g.win[0] <= 0 || g.win[2] <= 0) && Date.now() - start < 3000) {
    await new Promise(function (r) { setTimeout(r, 50); });
    g = probeGeometry();
  }
  g.waited = Date.now() - start;
  return g;
};
