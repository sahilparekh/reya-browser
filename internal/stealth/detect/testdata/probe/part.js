// Runs on the probe's own site, framed by another site: with storage
// partitioning on, it must not see what the top-level page stored.
(function () {
  var v = null;
  try { v = localStorage.getItem('probe-partition'); } catch (e) { v = 'error: ' + e; }
  top.postMessage({ probePartition: { seen: v } }, '*');
})();
