importScripts('collect.js');
probeCollect().then(function (r) { postMessage(r); }, function (e) { postMessage({ error: String(e) }); });
