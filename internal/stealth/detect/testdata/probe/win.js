// The window's geometry as its document's first script sees it, and a
// moment later. The buttons open the same page in a new tab, on this site
// and on the other one.
(function () {
  'use strict';
  function geo() { return [outerWidth, outerHeight, screenX, screenY, innerWidth, innerHeight]; }
  var out = { first: geo(), later: null, opener: !!window.opener };
  setTimeout(function () {
    out.later = geo();
    document.getElementById('result').textContent = JSON.stringify(out);
  }, 50);
  var other = new URLSearchParams(location.search).get('other') || '';
  var n = 0;
  document.addEventListener('click', function (e) {
    var id = e.target && e.target.id;
    if (id === 'open') window.open('/probe/win.html?via=open&n=' + (n++), '_blank');
    if (id === 'open-x' && other) window.open(other + '/probe/win.html?via=xopen&n=' + (n++), '_blank');
  });
})();
