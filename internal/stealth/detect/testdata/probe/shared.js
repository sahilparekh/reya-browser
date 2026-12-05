importScripts('collect.js');
self.onconnect = function (e) {
  var port = e.ports[0];
  probeCollect().then(function (r) { port.postMessage(r); }, function (err) { port.postMessage({ error: String(err) }); });
};
