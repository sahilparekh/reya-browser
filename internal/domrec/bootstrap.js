// The DOM recorder's start-up script. It runs in the service's isolated world of each document of
// a recorded tab (never in the page's own world), records the top document with rrweb and hands
// batches of events to the service through a binding that exists only in that world. It adds
// nothing to the page: no global, attribute, node, message or request the page could see.
//
// The service puts the settings object in place of the marker below and the rrweb record bundle
// in place of the other one.
(() => {
  const C = /*CONFIG*/;
  const g = globalThis;
  const prev = g[C.ctl];
  if (prev) {
    // Installed again (recording resumed, or a document that sent a stale epoch): start over with
    // the new epoch. The same script run twice in one document (the immediate run of a new
    // start-up script and its run for a document that was being created meanwhile) leaves a
    // running recorder of that epoch alone: restarting it would take a second full snapshot for
    // nothing.
    prev.restart(C.epoch);
    return;
  }
  // Fields that may hold a secret are left out of the recording whole (rrweb records a blank box
  // of the same size), and so is everything inside an element the service marked (a field or an
  // editable area a secret goes into). C.block is a valid selector that matches nothing in the
  // page; our copy of matches and closest in this world (and only here) answers it for those
  // elements. Every same-origin frame needs the same copy, since its elements answer with its own
  // prototypes: it gets it from its own start-up script, or from the top document's the first time
  // the recorder looks at the frame element (a frame the script did not run in, such as one whose
  // document the page wrote itself). A frame that cannot get it is left out whole.
  const SENS = 'input[type=password i],input[autocomplete~="one-time-code" i],input[autocomplete~="current-password" i],' +
    'input[autocomplete~="new-password" i],input[autocomplete~="cc-number" i],input[autocomplete~="cc-csc" i]';
  const MARKS = C.ctl + 'm'; // marks made in this world before its control object existed
  function arm(w, extra) {
    const have = w[C.ctl];
    if (have) return have;
    const EP = w.Element.prototype;
    const om = EP.matches;
    const oc = EP.closest;
    const early = w[MARKS];
    const marked = early || new WeakSet();
    let anyMarked = !!early;
    const topCtl = () => {
      try {
        return w.top === w ? null : w.top[C.ctl] || null;
      } catch (e) {
        return null;
      }
    };
    const textSecurity = (el) => {
      if (el.tagName !== 'INPUT' && el.tagName !== 'TEXTAREA') return false;
      try {
        const v = w.getComputedStyle(el).getPropertyValue('-webkit-text-security');
        return !!v && v !== 'none';
      } catch (e) {
        return false;
      }
    };
    const up = (e) => e.parentElement || (e.parentNode && e.parentNode.host) || null;
    // within: the element or one holding it was marked (in this document's control or the top's).
    const within = (el) => {
      const t = topCtl();
      if (!anyMarked && !(t && t.anyMarked())) return false;
      for (let e = el; e; e = up(e)) if (marked.has(e) || (t && t.isMarked(e))) return true;
      return false;
    };
    const sensitive = (el) => within(el) || om.call(el, SENS) || textSecurity(el);
    const frameReady = (el) => {
      let fw = null;
      try {
        fw = el.contentWindow;
        if (!fw) return true;
        void fw.document;
      } catch (e) {
        return true; // another origin: not recorded
      }
      try {
        arm(fw, {});
        return true;
      } catch (e) {
        return false;
      }
    };
    EP.matches = function (s) {
      if (s !== C.block) return om.call(this, s);
      if (sensitive(this)) return true;
      const tag = this.tagName;
      return (tag === 'IFRAME' || tag === 'FRAME') && !frameReady(this);
    };
    EP.closest = function (s) {
      if (s !== C.block) return oc.call(this, s);
      for (let e = this; e; e = e.parentElement) if (sensitive(e)) return e;
      return null;
    };
    const ctl = Object.assign(
      {
        restart() {},
        stop() {},
        snap() {},
        flush() {},
        mark(el) {
          if (el && el.nodeType === 1) {
            marked.add(el);
            anyMarked = true;
          }
        },
        isMarked: (el) => marked.has(el),
        anyMarked: () => anyMarked,
      },
      extra,
    );
    Object.defineProperty(w, C.ctl, { value: ctl, configurable: true });
    return ctl;
  }

  let epoch = C.epoch;
  let stopRec = null;
  let queue = [];
  let pending = [];
  let pendingBytes = 0;
  let lost = 0;
  let seq = 0;
  let timer = 0;
  let tokens = C.burst;
  let last = Date.now();
  let needSnap = false;
  let lastSnap = 0;
  let snapping = false;
  // A snapshot dropped over the rate is taken again after backoff, doubled at each such drop. A
  // snapshot larger than the largest batch never fits: the recorder stops, says so once, and this
  // document is not recorded again (the next document starts afresh).
  let backoff = C.resnapMS;
  let snapSize = 0;
  let tooBig = false;
  // run counts the recorders started and stopped in this document. A recorder that was stopped
  // may still hand over an event (one it had under way, or a snapshot it takes on its own
  // schedule); only the running one is listened to.
  let run = 0;
  const doc = Math.random().toString(36).slice(2, 12);
  const isTop = window === window.top;
  arm(
    window,
    isTop
      ? {
          restart(ep) {
            if (ep === epoch && stopRec) return;
            halt();
            epoch = ep;
            if (!tooBig) start();
          },
          stop: () => halt(),
          snap: () => askSnap(),
          flush: () => flush(),
        }
      : {},
  );
  if (!isTop) return; // same-origin frames are recorded by the top document's recorder

  const exports = {};
  const module = { exports };
  /*RRWEB*/
  const rr = module.exports;

  function halt() {
    run++;
    clearTimeout(timer);
    timer = 0;
    if (stopRec) {
      try {
        stopRec();
      } catch (e) {}
    }
    stopRec = null;
    queue = [];
    pending = [];
    pendingBytes = 0;
    lost = 0;
    needSnap = false;
  }

  function start() {
    if (stopRec || tooBig) return;
    const mine = ++run;
    try {
      stopRec = rr.record({
        emit(e) {
          if (mine !== run) return;
          queue.push(e);
          if (snapping) return;
          if (queue.length >= C.maxEvents) flush();
          else if (!timer) timer = setTimeout(flush, C.flushMS);
        },
        checkoutEveryNms: C.checkoutMS,
        blockSelector: C.block,
        maskInputOptions: C.mask,
        maskInputFn: (t) => (t ? '********' : ''),
        slimDOMOptions: 'all',
        inlineStylesheet: true,
        inlineImages: false,
        collectFonts: false,
        recordCanvas: false,
        recordCrossOriginIframes: false,
        recordAfter: 'DOMContentLoaded',
        sampling: { mousemove: C.mouseMS, scroll: 150, media: 800, input: 'last' },
        errorHandler: () => true,
      }) || null;
    } catch (e) {
      stopRec = null;
    }
  }

  // askSnap is the service asking for a snapshot: taken now unless one is held back.
  function askSnap() {
    if (!stopRec || tooBig) return;
    if (canSnap()) {
      snap();
      return;
    }
    needSnap = true;
    if (!timer) timer = setTimeout(flush, C.retryMS);
  }

  function canSnap() {
    return !snapping && !tooBig && Date.now() - lastSnap > backoff && tokens >= Math.min(C.burst, Math.max(C.burst / 2, snapSize));
  }

  // fullSize is the size of the full snapshots of a batch.
  function fullSize(evs) {
    let n = 0;
    for (const e of evs) {
      if (e && e.type === 2) {
        try {
          n += JSON.stringify(e).length;
        } catch (x) {
          n += C.maxBatch + 1;
        }
      }
    }
    return n;
  }

  // giveUp stops recording this document: its snapshot alone is over the largest batch.
  function giveUp(n) {
    if (tooBig) return;
    tooBig = true;
    run++;
    needSnap = false;
    clearTimeout(timer);
    timer = 0;
    if (stopRec) {
      try {
        stopRec();
      } catch (e) {}
    }
    stopRec = null;
    queue = [];
    pending.push('{"e":' + epoch + ',"q":' + ++seq + ',"d":"' + doc + '","l":' + (lost + n) + ',"z":true,"v":[]}');
    lost = 0;
  }

  function snap() {
    if (!stopRec || tooBig) return;
    lastSnap = Date.now();
    needSnap = false;
    snapping = true;
    try {
      rr.record.takeFullSnapshot(true);
    } catch (e) {}
    snapping = false;
    flush();
  }

  function flush() {
    clearTimeout(timer);
    timer = 0;
    if (queue.length) {
      const evs = queue;
      queue = [];
      let body = '';
      try {
        body = JSON.stringify(evs);
      } catch (e) {
        lost += evs.length;
        needSnap = true;
      }
      if (body) {
        const now = Date.now();
        tokens = Math.min(C.burst, tokens + ((now - last) * C.rate) / 1000);
        last = now;
        if (body.length > tokens || body.length > C.maxBatch || pendingBytes + body.length > C.maxPending) {
          // Over the rate or too large: dropped here, before it costs the browser anything more.
          const fs = body.length > C.maxBatch ? fullSize(evs) : 0;
          if (fs > C.maxBatch) {
            giveUp(evs.length);
            send();
            if (pending.length) timer = setTimeout(flush, C.retryMS);
            return;
          }
          if (evs.some((e) => e && e.type === 2)) {
            snapSize = Math.max(snapSize, fs || body.length);
            backoff = Math.min(backoff * 2, C.resnapMS * 64);
          }
          lost += evs.length;
          needSnap = true;
        } else {
          if (evs.some((e) => e && e.type === 2)) {
            backoff = C.resnapMS;
            snapSize = 0;
          }
          tokens -= body.length;
          pending.push('{"e":' + epoch + ',"q":' + ++seq + ',"d":"' + doc + '","l":' + lost + ',"v":' + body + '}');
          pendingBytes += body.length;
          lost = 0;
        }
      }
    }
    send();
    if (needSnap && canSnap()) snap();
    if (pending.length || needSnap) timer = setTimeout(flush, C.retryMS);
  }

  function send() {
    const b = g[C.bind];
    if (typeof b !== 'function') return; // not installed in this document yet: kept, bounded
    while (pending.length) {
      const p = pending[0];
      try {
        b(p);
      } catch (e) {
        return;
      }
      pending.shift();
      pendingBytes -= p.length;
    }
  }

  addEventListener('pagehide', () => flush(), { capture: true, passive: true });
  addEventListener(
    'pageshow',
    (e) => {
      if (e.persisted) snap();
    },
    { capture: true, passive: true },
  );
  start();
})();
