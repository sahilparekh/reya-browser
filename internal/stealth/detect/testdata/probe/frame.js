// A frame of the probe page, on the same site or another one. It reports
// what it sees to the page that embeds it.
(async function () {
  var q = new URLSearchParams(location.search), tag = q.get('tag') || 'frame';
  var out = { tag: tag };
  try {
    out.data = await probeCollect();
    out.data.nav = JSON.parse(document.documentElement.dataset.nav || '{}');
    out.data.markers = probeMarkers(window, document);
    out.data.chrome = typeof window.chrome;
  } catch (e) { out.error = String(e); }
  parent.postMessage({ probeFrame: out }, '*');
  if (q.get('nest') === '1') {
    // Frames the probe's own site again, below this other site.
    var f = document.createElement('iframe');
    f.src = q.get('back') + '/probe/part.html';
    document.body.appendChild(f);
  }
})();
