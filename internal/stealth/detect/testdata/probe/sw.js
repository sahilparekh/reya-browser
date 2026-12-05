importScripts('collect.js');
self.addEventListener('install', function () { self.skipWaiting(); });
self.addEventListener('activate', function (e) { e.waitUntil(self.clients.claim()); });
self.addEventListener('message', function (e) {
  var port = e.ports[0];
  probeCollect().then(function (r) { port.postMessage(r); }, function (err) { port.postMessage({ error: String(err) }); });
});
