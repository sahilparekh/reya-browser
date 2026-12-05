// A tab opened from the probe page (window.open with an opener, or a
// target=_blank link without one). Its first script records the identity
// before anything else could have changed it, then collects the rest.
(function () {
  'use strict';
  var n = navigator;
  var first = { ua: n.userAgent, webdriver: n.webdriver, languages: Array.from(n.languages || []),
    brands: n.userAgentData ? n.userAgentData.brands.map(function (b) { return { brand: b.brand, version: b.version }; }) : null,
    tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
    win: [outerWidth, outerHeight, screenX, screenY, innerWidth, innerHeight] };
  var via = new URLSearchParams(location.search).get('via') || '';
  probeCollect().then(function (r) {
    var out = { via: via, first: first, data: r, hasOpener: !!window.opener, markers: probeMarkers(window, document) };
    document.getElementById('result').textContent = JSON.stringify(out);
    if (window.opener) { try { window.opener.postMessage({ probePopup: out }, '*'); } catch (e) {} }
  }, function (e) {
    document.getElementById('result').textContent = JSON.stringify({ via: via, first: first, error: String(e) });
  });
})();
