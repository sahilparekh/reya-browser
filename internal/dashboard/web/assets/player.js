// Reya Browser replay player. It runs in a sandboxed frame of the dashboard whose policy allows no
// connection: the dashboard posts it the rrweb events of one tab, and the vendored rrweb replayer
// rebuilds the pages in an inner frame where nothing runs.
'use strict';
(() => {
  const stage = document.getElementById('stage');
  const bPlay = document.getElementById('play');
  const seek = document.getElementById('seek');
  const speed = document.getElementById('speed');
  const time = document.getElementById('time');
  let rep = null;
  let total = 0;
  let start = 0;
  let playing = false;
  let size = { width: 0, height: 0 };

  function fmt(ms) {
    const s = Math.max(0, Math.floor(ms / 1000));
    return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
  }
  function fit() {
    if (!rep || !size.width) return;
    const k = Math.min(1, stage.clientWidth / size.width);
    rep.wrapper.style.transform = 'scale(' + k + ')';
    stage.style.height = Math.ceil(size.height * k) + 'px';
  }
  function tick() {
    if (!rep) return;
    const t = Math.min(rep.getCurrentTime(), total);
    seek.value = String(Math.round(t));
    time.textContent = fmt(t) + ' / ' + fmt(total);
  }
  function setPlaying(p) {
    playing = p;
    bPlay.textContent = p ? 'Pause' : 'Play';
  }
  function clear(msg) {
    if (rep) {
      try { rep.pause(); rep.destroy(); } catch (_) { /* ignore */ }
    }
    rep = null;
    stage.replaceChildren();
    stage.style.height = '';
    bPlay.disabled = seek.disabled = true;
    setPlaying(false);
    time.textContent = msg;
  }
  // What a browser fetches by itself whatever the policy says: resource hints and meta http-equiv.
  // Recordings are stored without them; this takes them out of recordings stored before.
  const HINTS = ['preconnect', 'dns-prefetch', 'prefetch', 'preload', 'modulepreload', 'prerender', 'subresource', 'next', 'compression-dictionary'];
  const HINT_ATTRS = ['rel', 'href', 'imagesrcset', 'imagesizes'];
  const isHint = rel => typeof rel === 'string' && rel.toLowerCase().split(/\s+/).some(t => HINTS.includes(t));
  const keyOf = (attrs, name) => Object.keys(attrs).find(k => k.toLowerCase() === name);
  function scrub(evs) {
    const hints = new Set();
    const metas = new Set();
    const node = (n) => {
      if (!n || typeof n !== 'object') return;
      if (n.type === 2 && n.attributes && typeof n.attributes === 'object') {
        const tag = String(n.tagName || '').toLowerCase();
        const a = n.attributes;
        if (tag === 'link') {
          const k = keyOf(a, 'rel');
          if (k !== undefined && isHint(a[k])) {
            hints.add(n.id);
            for (const h of HINT_ATTRS) { const x = keyOf(a, h); if (x !== undefined) delete a[x]; }
          }
        } else if (tag === 'meta') {
          metas.add(n.id);
          const k = keyOf(a, 'http-equiv');
          if (k !== undefined) {
            delete a[k];
            const c = keyOf(a, 'content');
            if (c !== undefined) delete a[c];
          }
        }
      }
      if (Array.isArray(n.childNodes)) n.childNodes.forEach(node);
    };
    for (const e of evs) {
      const d = e.data;
      if (!d || typeof d !== 'object') continue;
      if (e.type === 2) node(d.node);
      else if (e.type === 3 && d.source === 0) {
        if (Array.isArray(d.adds)) d.adds.forEach(a => a && node(a.node));
        if (Array.isArray(d.attributes)) {
          for (const m of d.attributes) {
            const a = m && m.attributes;
            if (!a || typeof a !== 'object') continue;
            const he = keyOf(a, 'http-equiv');
            if (he !== undefined || metas.has(m.id)) {
              if (he !== undefined) a[he] = null;
              const c = keyOf(a, 'content');
              if (c !== undefined) a[c] = null;
              continue;
            }
            const r = keyOf(a, 'rel');
            if (hints.has(m.id) || (r !== undefined && isHint(a[r]))) {
              hints.add(m.id);
              for (const h of HINT_ATTRS) a[keyOf(a, h) ?? h] = null;
            }
          }
        }
      }
    }
    return evs;
  }

  function load(events) {
    clear('');
    const evs = scrub(Array.isArray(events) ? events.filter(e => e && typeof e === 'object' && typeof e.type === 'number' && typeof e.timestamp === 'number') : []);
    if (!evs.some(e => e.type === 2)) {
      time.textContent = 'Nothing to replay yet for this tab.';
      return;
    }
    rep = new rrwebReplay.Replayer(evs, {
      root: stage, UNSAFE_replayCanvas: false, mouseTail: false, triggerFocus: false, showWarning: false,
      showDebug: false, skipInactive: true, speed: Number(speed.value) || 1, insertStyleRules: [],
    });
    rep.on('resize', d => { size = d; fit(); });
    rep.on('finish', () => { setPlaying(false); tick(); });
    const meta = rep.getMetaData();
    total = meta.totalTime;
    start = meta.startTime;
    seek.max = String(Math.round(total));
    bPlay.disabled = seek.disabled = false;
    rep.pause(0);
    tick();
  }

  bPlay.addEventListener('click', () => {
    if (!rep) return;
    if (playing) { rep.pause(); setPlaying(false); return; }
    let t = rep.getCurrentTime();
    if (t >= total) t = 0;
    rep.play(t);
    setPlaying(true);
  });
  seek.addEventListener('input', () => {
    if (!rep) return;
    let t = Number(seek.value);
    if (t >= total) t = total + 1;
    if (playing) rep.play(t); else rep.pause(t);
    tick();
  });
  speed.addEventListener('change', () => { if (rep) rep.setConfig({ speed: Number(speed.value) || 1 }); });
  window.addEventListener('resize', fit);
  setInterval(() => { if (playing) tick(); }, 250);

  window.addEventListener('message', e => {
    if (e.source !== window.parent || e.origin !== location.origin) return;
    const m = e.data;
    if (!m || typeof m !== 'object') return;
    if (m.type === 'load') load(m.events);
    else if (m.type === 'clear') clear(typeof m.text === 'string' ? m.text : '');
    else if (m.type === 'seek' && rep && typeof m.ts === 'number') {
      // The replayer applies the events strictly before the time it is given: one past the mark.
      rep.pause(Math.max(0, Math.min(total + 1, m.ts - start + 1)));
      setPlaying(false);
      tick();
    }
  });
  window.parent.postMessage({ type: 'ready' }, location.origin);
})();
