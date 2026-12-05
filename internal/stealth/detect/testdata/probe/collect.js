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
