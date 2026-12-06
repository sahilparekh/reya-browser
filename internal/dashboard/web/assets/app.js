// Reya Browser dashboard. Plain JavaScript, no dependencies, no requests to other hosts.
// Every text from the service (page titles, addresses, agents' words) is put in the page with
// textContent, never as HTML.
'use strict';
(() => {
  const main = document.getElementById('main');
  const isMac = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent);
  let cleanup = [];
  let signedOut = false;

  // ---- helpers ----
  function el(tag, attrs, ...kids) {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v === null || v === undefined || v === false) continue;
      if (k === 'class') e.className = v;
      else if (k === 'text') e.textContent = v;
      else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
      else e.setAttribute(k, v === true ? '' : String(v));
    }
    for (const c of kids.flat()) {
      if (c === null || c === undefined || c === false) continue;
      e.append(c instanceof Node ? c : document.createTextNode(String(c)));
    }
    return e;
  }
  function toast(msg, bad) {
    const t = document.getElementById('toast');
    t.textContent = msg;
    t.className = 'toast' + (bad ? ' bad' : '');
    t.hidden = false;
    clearTimeout(toast.timer);
    toast.timer = setTimeout(() => { t.hidden = true; }, bad ? 7000 : 3000);
  }
  function errText(e) { return e.hint ? e.message + ' ' + e.hint : e.message; }
  function ago(ts) {
    const s = Math.max(0, Math.round((Date.now() - new Date(ts).getTime()) / 1000));
    if (s < 60) return s + 's';
    if (s < 3600) return Math.round(s / 60) + 'm';
    if (s < 86400) return Math.round(s / 3600) + 'h';
    return Math.round(s / 86400) + 'd';
  }
  function every(ms, fn) {
    fn();
    const id = setInterval(() => { if (!document.hidden) fn(); }, ms);
    cleanup.push(() => clearInterval(id));
  }

  async function api(method, path, body) {
    const opt = { method, headers: { 'X-Reya-UI': '1' }, credentials: 'same-origin', cache: 'no-store' };
    if (body !== undefined) {
      opt.headers['Content-Type'] = 'application/json';
      opt.body = JSON.stringify(body);
    }
    const r = await fetch('/ui/api' + path, opt);
    let j;
    try { j = await r.json(); } catch (_) { j = { ok: false, error: { code: 'BAD_ANSWER', message: 'The service answered ' + r.status + '.' } }; }
    if (r.status === 401) showSignedOut();
    if (!j.ok) {
      const e = new Error(j.error.message);
      e.code = j.error.code;
      e.hint = j.error.hint;
      throw e;
    }
    return j.data;
  }

  function showSignedOut() {
    if (signedOut) return;
    signedOut = true;
    runCleanup();
    main.replaceChildren(el('div', { class: 'signed-out' },
      el('h1', { text: 'Signed out' }),
      el('p', {}, 'Run ', el('code', { text: 'reya-browser dashboard' }), ' on this machine and open the link it gives.')));
  }

  function runCleanup() {
    for (const f of cleanup.splice(0)) { try { f(); } catch (_) { /* ignore */ } }
  }

  // A field for a secret value: a password field the browser does not remember, cleared on
  // submit, on failure, when the page is hidden and when the view changes.
  function secretField(placeholder) {
    const f = el('input', { type: 'password', autocomplete: 'new-password', spellcheck: 'false', 'data-1p-ignore': true,
      'data-lpignore': 'true', placeholder: placeholder || 'value' });
    const wipe = () => { f.value = ''; };
    const onHide = () => { if (document.visibilityState === 'hidden') wipe(); };
    document.addEventListener('visibilitychange', onHide);
    cleanup.push(() => { wipe(); document.removeEventListener('visibilitychange', onHide); });
    f.wipe = wipe;
    return f;
  }

  function statePill(s) {
    if (s.paused) {
      const p = s.paused;
      return el('span', { class: 'pill paused', title: p.reason || '' }, 'paused · ' + p.kind + ' · ' + (p.by === 'operator' ? 'you' : p.by) + ' · ' + ago(p.since) +
        (p.person === 'away' ? ' · nobody in control' : p.person === 'in_control' ? ' · a person in control' : ''));
    }
    const cls = s.state === 'ready' ? 'running' : ['crashed', 'closed'].includes(s.state) ? s.state : 'other';
    return el('span', { class: 'pill ' + cls }, s.state);
  }

  function leaseText(s) {
    if (!s.lease) return el('span', { class: 'muted', text: 'none' });
    return el('span', { class: 'mono small', title: 'via ' + s.lease.via }, s.lease.owner + (s.lease.owner_alive ? '' : ' (gone)'));
  }

  async function refreshBadge() {
    try {
      const d = await api('GET', '/secret-requests');
      const b = document.getElementById('req-badge');
      b.textContent = String(d.requests.length);
      b.hidden = d.requests.length === 0;
      document.title = (d.requests.length ? '(' + d.requests.length + ') ' : '') + 'Reya Browser';
    } catch (_) { /* shown elsewhere */ }
  }

  // ---- sessions ----
  function sessionsPage() {
    const inbox = el('div');
    const body = el('tbody');
    const onNodes = el('div');
    main.replaceChildren(el('h1', { text: 'Sessions' }), inbox,
      el('table', {}, el('thead', {}, el('tr', {}, ['', 'Session', 'State', 'Profile', 'Engine', 'Proxy', 'Lease', 'Tabs', ''].map(h => el('th', { text: h })))), body),
      onNodes);
    let thumbAt = 0;
    every(3000, async () => {
      let d;
      try { d = await api('GET', '/sessions'); } catch (e) { if (e.code !== 'SIGNED_OUT') toast(errText(e), true); return; }
      nodeSessions(onNodes, d.node_sessions);
      const now = Date.now();
      const fresh = now - thumbAt > 10000;
      if (fresh) thumbAt = now;
      const waiting = d.sessions.filter(s => s.paused);
      inbox.replaceChildren();
      if (waiting.length || d.secret_requests) {
        const c = el('div', { class: 'card' }, el('strong', { text: 'Waiting for you' }));
        for (const s of waiting) {
          c.append(el('div', { class: 'row' }, el('a', { href: '#/s/' + encodeURIComponent(s.id), text: s.name }),
            el('span', { class: 'muted', text: (s.paused.reason || s.paused.kind) + ' (' + ago(s.paused.since) + ')' })));
        }
        if (d.secret_requests) c.append(el('div', {}, el('a', { href: '#/requests', text: d.secret_requests + ' secret request(s) open' })));
        inbox.append(c);
      }
      if (!d.sessions.length) {
        body.replaceChildren(el('tr', {}, el('td', { colspan: 9, class: 'muted', text: 'No sessions. Agents open them; they show here.' })));
        return;
      }
      const old = new Map([...body.querySelectorAll('img.thumb')].map(i => [i.dataset.id, i]));
      body.replaceChildren(...d.sessions.map(s => {
        let img = null;
        if (s.state === 'ready') {
          img = old.get(s.id);
          if (!img || fresh) {
            const src = '/ui/api/sessions/' + encodeURIComponent(s.id) + '/thumb?t=' + now;
            const next = el('img', { class: 'thumb', alt: '', src, loading: 'lazy' });
            next.dataset.id = s.id;
            next.addEventListener('error', () => { next.hidden = true; });
            img = next;
          }
        }
        const act = s.paused
          ? el('button', { type: 'button', onclick: () => act2(() => api('POST', '/sessions/' + encodeURIComponent(s.id) + '/resume', {}), 'Resumed.') }, 'Resume')
          : el('button', { type: 'button', disabled: s.state !== 'ready', onclick: () => act2(() => api('POST', '/sessions/' + encodeURIComponent(s.id) + '/pause', {}), 'Paused.') }, 'Pause');
        return el('tr', {},
          el('td', {}, el('a', { href: '#/s/' + encodeURIComponent(s.id) }, img || '')),
          el('td', {}, el('a', { href: '#/s/' + encodeURIComponent(s.id), text: s.name }), el('div', { class: 'muted small mono', text: s.id }),
            el('div', { class: 'muted small clip', title: s.url || '', text: s.url || '' })),
          el('td', {}, statePill(s), s.paused && s.paused.reason ? el('div', { class: 'small muted', text: s.paused.reason }) : null),
          el('td', { text: s.profile || (s.ephemeral ? 'ephemeral' : '') }),
          el('td', { text: s.engine + (s.headless ? ' (headless)' : '') }),
          el('td', { class: 'clip', text: s.proxy || '' }),
          el('td', {}, leaseText(s)),
          el('td', { text: String(s.tabs) }),
          el('td', {}, el('div', { class: 'row' }, el('a', { class: 'btn', href: '#/s/' + encodeURIComponent(s.id) }, 'Open'), act)));
      }));
    });
  }

  // Sessions a front runs on its nodes: shown here, managed on each node's own dashboard.
  function nodeSessions(box, list) {
    if (!list) { box.replaceChildren(); return; }
    const web = (u) => { try { return ['http:', 'https:'].includes(new URL(u).protocol); } catch (e) { return false; } };
    const link = (u, text) => web(u) ? el('a', { href: u, target: '_blank', rel: 'noopener noreferrer', text }) : el('span', { text });
    const rows = list.length ? list.map(s => el('tr', {},
      el('td', {}, el('span', { text: s.name }), el('div', { class: 'muted small mono', text: s.id })),
      el('td', {}, link(s.dashboard_url, s.node)),
      el('td', { text: s.state + (s.paused ? ' (paused: ' + s.paused + ')' : '') + (s.waiting_secret ? ' (waits for a secret)' : '') }),
      el('td', { class: 'mono small', text: s.tenant })))
      : [el('tr', {}, el('td', { colspan: 4, class: 'muted', text: 'No sessions on the nodes.' }))];
    box.replaceChildren(el('h2', { text: 'On nodes' }),
      el('p', { class: 'muted small', text: 'These run on other services; open a node to watch, pause or answer them.' }),
      el('table', {}, el('thead', {}, el('tr', {}, ['Session', 'Node', 'State', 'Tenant'].map(h => el('th', { text: h })))), el('tbody', {}, ...rows)));
  }

  async function act2(fn, done) {
    try { await fn(); if (done) toast(done); } catch (e) { toast(errText(e), true); }
  }

  // ---- secret requests ----
  function requestCard(q, after) {
    const value = secretField('secret value');
    // Only the sites the service found to be exactly the page's https origin are filled in; any
    // other site the agent named must be typed by the person.
    const own = q.own_sites || [];
    const sites = el('input', { type: 'text', value: own.join(', '), placeholder: 'app.example.com', spellcheck: 'false' });
    const submit = el('button', { type: 'submit', class: 'primary' }, 'Provide');
    const form = el('form', { class: 'card', autocomplete: 'off' },
      el('div', {}, el('strong', { text: q.name }), ' ', el('span', { class: 'muted', text: 'for session ' + q.session })),
      el('div', { class: 'small' }, el('span', { class: 'muted', text: 'Written by the agent, unverified: ' }), q.purpose || ''),
      el('div', { class: 'small' }, el('span', { class: 'muted', text: 'Sites asked for: ' }), (q.sites || []).join(', ') || 'none'),
      el('div', { class: 'small' }, el('span', { class: 'muted', text: 'The page was on (when the request was made): ' }), q.page_origin || q.page_site || 'unknown'),
      q.page_moved ? el('div', { class: 'small banner', text: 'The session\'s page has moved since, to ' + (q.current_origin || 'no web page') + '. The agent may have taken it elsewhere: check what the session shows before you answer.' }) : null,
      q.sites_match_page ? null : el('div', { class: 'small banner', text: 'The agent named sites other than the page\'s own https origin (another host, a wildcard, plain http or another port). A page can ask an agent to fetch a secret for another site: only allow sites you expect.' }),
      el('label', {}, el('span', { text: 'Value (sent once to the service; never shown again)' }), value),
      el('label', {}, el('span', { text: 'Sites it may be typed on (comma-separated)' }), sites),
      el('div', { class: 'row' }, submit, el('span', { class: 'muted small', text: 'expires ' + new Date(q.expires_at).toLocaleTimeString() })));
    form.addEventListener('submit', async ev => {
      ev.preventDefault();
      const v = value.value;
      value.wipe();
      if (!v) { toast('Enter the value.', true); return; }
      submit.disabled = true;
      try {
        const d = await api('POST', '/secret-requests/' + encodeURIComponent(q.id), { value: v, domains: sites.value.split(',').map(s => s.trim()).filter(Boolean) });
        toast(d.name + ' provided (' + d.store + ').');
        if (after) after();
      } catch (e) {
        toast(errText(e), true);
      } finally {
        submit.disabled = false;
      }
    });
    return form;
  }

  function requestsPage() {
    const list = el('div');
    main.replaceChildren(el('h1', { text: 'Secret requests' }),
      el('p', { class: 'muted', text: 'Agents ask for secrets they need but do not have. The value you enter goes to the service only; the agent learns that it exists, never what it is.' }), list);
    let shown = '';
    const load = async () => {
      let d;
      try { d = await api('GET', '/secret-requests'); } catch (e) { if (e.code !== 'SIGNED_OUT') toast(errText(e), true); return; }
      const key = d.requests.map(q => q.id).join(',');
      if (key === shown) return; // keep what is being typed
      shown = key;
      if (!d.requests.length) { list.replaceChildren(el('p', { class: 'muted', text: 'No open requests.' })); return; }
      list.replaceChildren(...d.requests.map(q => requestCard(q, () => { shown = ''; load(); refreshBadge(); })));
    };
    every(4000, load);
  }

  // ---- vault ----
  const kinds = ['password', 'username', 'api_key', 'totp_seed', 'basic_auth', 'note'];
  function vaultPage() {
    const status = el('div');
    const body = el('tbody');
    const name = el('input', { type: 'text', spellcheck: 'false', placeholder: 'ACME_PASSWORD' });
    const kind = el('select', {}, el('option', { value: '', text: '(keep / password)' }), kinds.map(k => el('option', { value: k, text: k })));
    const domains = el('input', { type: 'text', spellcheck: 'false', placeholder: 'acme.com, *.acme.com' });
    const any = el('input', { type: 'checkbox' });
    const note = el('input', { type: 'text', placeholder: 'shown to agents' });
    const value = secretField('leave empty to keep the value');
    const submit = el('button', { type: 'submit', class: 'primary' }, 'Save');
    const reset = () => { name.value = ''; name.readOnly = false; kind.value = ''; domains.value = ''; any.checked = false; note.value = ''; value.wipe(); };
    const form = el('form', { class: 'card', autocomplete: 'off' }, el('strong', { text: 'Add or update a secret' }),
      el('label', {}, el('span', { text: 'Name' }), name),
      el('label', {}, el('span', { text: 'Kind' }), kind),
      el('label', {}, el('span', { text: 'Sites (comma-separated)' }), domains),
      el('label', { class: 'row' }, any, ' allow any site (not recommended)'),
      el('label', {}, el('span', { text: 'Note' }), note),
      el('label', {}, el('span', { text: 'Value (sent once; there is no way to show it again)' }), value),
      el('div', { class: 'row' }, submit, el('button', { type: 'button', onclick: reset }, 'Clear')));
    form.addEventListener('submit', async ev => {
      ev.preventDefault();
      const v = value.value;
      value.wipe();
      const n = name.value.trim();
      if (!n) { toast('Enter a name.', true); return; }
      const body2 = { domains: domains.value.split(',').map(s => s.trim()).filter(Boolean), any_domain: any.checked, note: note.value };
      if (v) body2.value = v;
      if (v && kind.value) body2.kind = kind.value;
      submit.disabled = true;
      try {
        const d = await api('PUT', '/vault/' + encodeURIComponent(n), body2);
        toast(d.secret.name + (d.created ? ' added.' : ' updated.') + (d.warnings && d.warnings.length ? ' ' + d.warnings.join(' ') : ''));
        reset();
        load();
      } catch (e) {
        toast(errText(e), true);
      } finally {
        submit.disabled = false;
      }
    });
    main.replaceChildren(el('h1', { text: 'Vault' }), status,
      el('table', {}, el('thead', {}, el('tr', {}, ['Name', 'Kind', 'Sites', 'Note', 'Updated', 'Last used', ''].map(h => el('th', { text: h })))), body),
      el('h2', { text: 'Edit' }), form);
    const load = async () => {
      let d;
      try { d = await api('GET', '/vault'); } catch (e) { if (e.code !== 'SIGNED_OUT') toast(errText(e), true); return; }
      status.replaceChildren(el('p', { class: 'muted', text: 'Secrets come from: ' + d.source + '. Values are never shown; agents use them by name as <secret>NAME</secret>.' }));
      if (d.unavailable) status.append(el('div', { class: 'banner', text: d.unavailable.message + (d.unavailable.hint ? ' ' + d.unavailable.hint : '') }));
      if (!d.secrets.length) { body.replaceChildren(el('tr', {}, el('td', { colspan: 7, class: 'muted', text: 'No secrets.' }))); return; }
      body.replaceChildren(...d.secrets.map(m => el('tr', {},
        el('td', {}, el('span', { class: 'mono', text: m.name }), m.readable ? null : el('div', { class: 'small', text: 'unreadable: add the value again' })),
        el('td', { text: m.kind }),
        el('td', { class: 'small', text: m.any_domain ? 'any site' : (m.domains || []).join(', ') }),
        el('td', { class: 'small', text: m.note || '' }),
        el('td', { class: 'small', text: m.updated_at ? ago(m.updated_at) + ' ago' : '' }),
        el('td', { class: 'small', text: m.last_used_at ? ago(m.last_used_at) + ' ago' : 'never' }),
        el('td', {}, el('div', { class: 'row' },
          el('button', { type: 'button', onclick: () => {
            name.value = m.name; name.readOnly = true; kind.value = ''; domains.value = m.any_domain ? '' : (m.domains || []).join(', ');
            any.checked = !!m.any_domain; note.value = m.note || ''; value.wipe(); value.focus();
          } }, 'Edit'),
          el('button', { type: 'button', class: 'danger', onclick: async () => {
            if (!confirm('Delete ' + m.name + '? Agents can no longer use it.')) return;
            await act2(() => api('DELETE', '/vault/' + encodeURIComponent(m.name)), m.name + ' deleted.');
            load();
          } }, 'Delete'))))));
    };
    load();
  }

  // ---- session detail and live view ----
  function sessionPage(id) {
    const head = el('div');
    const banner = el('div');
    const reqs = el('div');
    const log = el('div', { class: 'events' });
    const acts = el('div', { class: 'events' });
    const live = new LiveView(id);
    const replay = replayPanel(id);
    main.replaceChildren(head, banner, el('div', { class: 'grid' },
      el('div', {}, live.root, replay.root),
      el('div', {}, el('h2', { text: 'Secret requests' }), reqs, el('h2', { text: 'Actions' }), acts, el('h2', { text: 'Events' }), log)));
    cleanup.push(() => live.close());
    let reqKey = '';
    every(2500, async () => {
      let d;
      try { d = await api('GET', '/sessions/' + encodeURIComponent(id)); } catch (e) {
        if (e.code !== 'SIGNED_OUT') head.replaceChildren(el('h1', { text: 'Session' }), el('p', { class: 'muted', text: errText(e) }));
        return;
      }
      const s = d.session;
      head.replaceChildren(el('h1', {}, s.name, ' ', statePill(s)),
        el('p', { class: 'muted small' }, [s.engine + (s.headless ? ' headless' : ' headed'), s.profile ? 'profile ' + s.profile : 'ephemeral',
          s.proxy ? 'proxy ' + s.proxy : 'no proxy', 'id ' + s.id, s.viewers + ' viewer(s)'].join(' · '), ' · lease ', leaseText(s)));
      banner.replaceChildren();
      if (s.paused) {
        banner.append(el('div', { class: 'banner' }, el('strong', { text: 'Paused by ' + (s.paused.by === 'operator' ? 'you' : s.paused.by) + ' (' + s.paused.kind + ', ' + ago(s.paused.since) + '). ' }),
          s.paused.reason || '', s.paused.private ? el('span', { class: 'muted', text: ' The agent cannot see the page meanwhile.' }) : null,
          s.paused.person === 'away' ? el('div', { text: 'It was taken over in the live view and nobody is in control now: take control again, hand it back or resume it.' }) : null));
      }
      live.setPaused(s.paused);
      const key = (d.secret_requests || []).map(q => q.id).join(',');
      if (key !== reqKey) {
        reqKey = key;
        reqs.replaceChildren(...(d.secret_requests || []).map(q => requestCard(q, () => { reqKey = ''; refreshBadge(); })));
        if (!reqs.childNodes.length) reqs.append(el('p', { class: 'muted small', text: 'None.' }));
      }
    });
    let since = 0;
    every(2000, async () => {
      let d;
      try { d = await api('GET', '/sessions/' + encodeURIComponent(id) + '/events' + (since ? '?since=' + since : '')); } catch (_) { return; }
      since = d.next || since;
      for (const e of d.events) {
        if (e.type === 'action.done') continue; // shown under Actions
        log.prepend(el('div', {}, el('span', { class: 'muted', text: new Date(e.ts).toLocaleTimeString() + ' ' }), el('strong', { text: e.type }),
          e.tab ? el('span', { class: 'muted', text: ' ' + e.tab }) : null, ' ', el('span', { class: 'mono', text: e.data ? JSON.stringify(e.data) : '' })));
      }
      while (log.childNodes.length > 200) log.lastChild.remove();
    });
    // The action log: one line per command, newest first, with its stored screenshots.
    let after = 0;
    const shot = (rel, label) => rel ? el('a', { href: '/ui/api/sessions/' + encodeURIComponent(id) + '/actions/' + rel.split('/').map(encodeURIComponent).join('/'), target: '_blank', rel: 'noopener', text: ' ' + label }) : null;
    every(2000, async () => {
      let d;
      try { d = await api('GET', '/sessions/' + encodeURIComponent(id) + '/actions' + (after ? '?after=' + after : '')); } catch (_) { return; }
      after = d.next || after;
      for (const a of d.entries || []) {
        const name = a.tool + (a.action ? ' ' + a.action : '') + (a.step != null ? ' (step ' + a.step + ')' : '');
        const target = (a.targets || []).map(t => t.desc).filter(Boolean).join(', ');
        acts.prepend(el('div', {}, el('span', { class: 'muted', text: new Date(a.ts).toLocaleTimeString() + ' ' }), el('strong', { text: name }),
          el('span', { class: 'muted', text: ' ' + a.ms + ' ms ' }), a.ok ? 'ok' : el('strong', { text: a.error ? a.error.code : 'failed' }),
          target ? el('span', { class: 'mono', text: ' ' + target }) : null,
          a.url_after ? el('span', { class: 'muted', text: ' ' + a.url_after }) : null,
          a.private ? el('span', { class: 'muted', text: ' (private: page not recorded)' }) : null,
          a.thumbs ? shot(a.thumbs.before, 'before') : null, a.thumbs ? shot(a.thumbs.after, 'after') : null));
      }
      while (acts.childNodes.length > 200) acts.lastChild.remove();
    });
  }

  // ---- DOM recording replay ----
  // The recording is shown by /ui/player in a sandboxed frame whose policy allows no connection
  // and no request; it rebuilds the pages in an inner frame where nothing runs. The events are
  // handed over with postMessage. Nothing of a recording is ever put in this document.
  const maxReplayBytes = 64 << 20;
  function replayPanel(id) {
    const base = '/sessions/' + encodeURIComponent(id);
    const state = el('span', { class: 'muted small' });
    const tabs = el('select');
    const toggle = el('button', { type: 'button' });
    const load = el('button', { type: 'button', class: 'primary' }, 'Load replay');
    const marks = el('div', { class: 'events small' });
    const frame = el('iframe', { class: 'player', src: '/ui/player', sandbox: 'allow-scripts allow-same-origin', referrerpolicy: 'no-referrer', title: 'Replay of the DOM recording' });
    let on = false;
    let ready = false;
    let pending = null;
    const post = (m) => { if (ready) frame.contentWindow.postMessage(m, location.origin); else pending = m; };
    const onMessage = (e) => {
      if (e.source !== frame.contentWindow || e.origin !== location.origin || !e.data || e.data.type !== 'ready') return;
      ready = true;
      if (pending) { frame.contentWindow.postMessage(pending, location.origin); pending = null; }
    };
    window.addEventListener('message', onMessage);
    cleanup.push(() => window.removeEventListener('message', onMessage));
    const refresh = async () => {
      let d;
      try { d = await api('GET', base + '/recording'); } catch (e) { state.textContent = errText(e); return; }
      on = !!d.on;
      const what = d.limited ? 'stopped at its size limit' : d.suspended ? 'on, suspended for a private pause' : on ? 'on' : 'off';
      state.textContent = 'DOM recording ' + what + (d.events ? ' · ' + d.events + ' events' : '') + (d.dropped ? ' · ' + d.dropped + ' dropped' : '');
      toggle.textContent = on ? 'Stop recording' : 'Record DOM';
      toggle.disabled = !!d.limited;
      const want = tabs.value;
      const list = d.tabs || [];
      if (list.join(',') !== Array.from(tabs.options).map(o => o.value).join(',')) {
        tabs.replaceChildren(...list.map(t => el('option', { value: t, text: t })));
        if (list.includes(want)) tabs.value = want;
      }
      load.disabled = !list.length;
    };
    toggle.addEventListener('click', async () => {
      try { await api('POST', base + '/recording', { dom: !on }); } catch (e) { toast(errText(e), true); return; }
      toast(on ? 'DOM recording stopped.' : 'DOM recording started.');
      refresh();
    });
    load.addEventListener('click', async () => {
      const tab = tabs.value;
      if (!tab) return;
      load.disabled = true;
      const events = [];
      const rows = [];
      let after = 0;
      let bytes = 0;
      try {
        for (let i = 0; i < 1000; i++) {
          const d = await api('GET', base + '/dom?tab=' + encodeURIComponent(tab) + (after ? '&after=' + after : ''));
          for (const b of d.batches || []) {
            bytes += JSON.stringify(b).length;
            for (const ev of b.events || []) {
              events.push(ev);
              if (ev.type === 5 && ev.data && typeof ev.data.tag === 'string') rows.push(ev);
            }
          }
          if (!d.more || !d.next || d.next <= after || bytes > maxReplayBytes) break;
          after = d.next;
        }
      } catch (e) {
        toast(errText(e), true);
        load.disabled = false;
        return;
      }
      events.sort((a, b) => a.timestamp - b.timestamp);
      post({ type: 'load', events });
      marks.replaceChildren(...rows.map(ev => {
        const p = ev.data.payload || {};
        const t = new Date(ev.timestamp).toLocaleTimeString();
        const label = {
          'reya.action': () => (p.tool || 'action') + (p.action ? ' ' + p.action : '') + (p.target ? ' ' + p.target : '') + (p.ok === false ? ' (failed)' : ''),
          'reya.gap': () => p.state === 'end' ? 'private pause ended' : 'private pause: nothing recorded',
          'reya.dropped': () => 'events dropped (' + (p.reason || '') + ')',
          'reya.limit': () => 'recording stopped at its size limit',
          'reya.withheld': () => 'a batch was withheld',
        }[ev.data.tag];
        return el('div', {}, el('button', { type: 'button', class: 'link', onclick: () => post({ type: 'seek', ts: ev.timestamp }) }, t), ' ', label ? label() : ev.data.tag);
      }));
      if (bytes > maxReplayBytes) toast('Only the start of a long recording was loaded.', true);
      load.disabled = false;
    });
    every(5000, refresh);
    const root = el('div', {}, el('h2', { text: 'Replay' }),
      el('div', { class: 'row' }, tabs, load, el('span', { class: 'spacer' }), toggle),
      el('div', { class: 'row small' }, state), frame, marks);
    return { root };
  }

  function mods(e) { return (e.altKey ? 1 : 0) | (e.ctrlKey ? 2 : 0) | (e.metaKey ? 4 : 0) | (e.shiftKey ? 8 : 0); }
  const buttonNames = ['left', 'middle', 'right', 'back', 'forward'];
  const maxPaste = 1 << 20; // the service's limit on one paste, in UTF-8 bytes

  class LiveView {
    constructor(id) {
      this.id = id;
      this.tab = '';
      this.seq = 0;
      this.drawn = 0;
      this.meta = null;
      this.ctl = false;
      this.paused = null;
      this.closed = false;
      this.canvas = el('canvas', { width: 1280, height: 720, tabindex: '-1' });
      this.kb = el('textarea', { class: 'kb', autocomplete: 'off', spellcheck: 'false', 'aria-hidden': 'true' });
      this.note = el('div', { class: 'note', text: 'Connecting…' });
      this.stage = el('div', { class: 'live' }, this.canvas, this.kb, this.note);
      this.tabs = el('select', { onchange: () => { this.tab = this.tabs.value; this.reconnect(); } });
      this.status = el('span', { class: 'muted small' });
      const send = (o) => () => this.send(o);
      this.bTake = el('button', { type: 'button', class: 'primary', onclick: send({ t: 'control', action: 'take' }) }, 'Take over');
      this.bRelease = el('button', { type: 'button', onclick: send({ t: 'control', action: 'release' }) }, 'Release control');
      this.bHand = el('button', { type: 'button', onclick: send({ t: 'control', action: 'handback' }) }, 'Hand back');
      this.bPause = el('button', { type: 'button', onclick: () => act2(() => api('POST', '/sessions/' + encodeURIComponent(id) + '/pause', {}), 'Paused.') }, 'Pause');
      this.bResume = el('button', { type: 'button', onclick: () => act2(() => api('POST', '/sessions/' + encodeURIComponent(id) + '/resume', {}), 'Resumed.') }, 'Resume');
      this.nav = ['back', 'forward', 'reload'].map(a => el('button', { type: 'button', title: a, onclick: send({ t: 'nav', action: a }) }, { back: '←', forward: '→', reload: '⟳' }[a]));
      this.root = el('div', {},
        el('div', { class: 'row' }, this.tabs, ...this.nav, el('span', { class: 'spacer' }), this.bPause, this.bResume, this.bTake, this.bRelease, this.bHand),
        el('div', { class: 'row small' }, this.status),
        this.stage);
      this.bind();
      this.render();
      this.connect();
    }

    connect() {
      if (this.closed) return;
      const q = this.tab ? '?tab=' + encodeURIComponent(this.tab) : '';
      const ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ui/ws/sessions/' + encodeURIComponent(this.id) + '/live' + q);
      ws.binaryType = 'arraybuffer';
      this.ws = ws;
      ws.onmessage = ev => {
        if (ev.data instanceof ArrayBuffer) this.frame(ev.data);
        else { try { this.message(JSON.parse(ev.data)); } catch (_) { /* ignore */ } }
      };
      ws.onopen = () => { this.note.textContent = 'Waiting for the first frame…'; };
      clearInterval(this.hb);
      this.hb = setInterval(() => this.send({ t: 'hb' }), 15000);
      ws.onclose = () => {
        if (this.ws !== ws) return;
        this.ctl = false;
        this.render();
        if (this.closed) return;
        this.note.hidden = false;
        this.note.textContent = 'Disconnected; reconnecting…';
        this.timer = setTimeout(() => this.connect(), 1500);
      };
    }

    reconnect() {
      clearTimeout(this.timer);
      const ws = this.ws;
      this.ws = null;
      if (ws) ws.close();
      this.seq = this.drawn = 0;
      this.connect();
    }

    close() {
      this.closed = true;
      clearTimeout(this.timer);
      clearInterval(this.hb);
      if (this.ws) this.ws.close();
    }

    send(o) {
      if (this.ws && this.ws.readyState === 1) this.ws.send(JSON.stringify(o));
    }

    frame(buf) {
      const dv = new DataView(buf);
      if (buf.byteLength < 7 || dv.getUint8(0) !== 1) return;
      const seq = dv.getUint32(1);
      const n = dv.getUint16(5);
      let meta;
      try { meta = JSON.parse(new TextDecoder().decode(new Uint8Array(buf, 7, n))); } catch (_) { return; }
      const blob = new Blob([new Uint8Array(buf, 7 + n)], { type: 'image/jpeg' });
      createImageBitmap(blob).then(bmp => {
        if (seq <= this.drawn) { bmp.close(); return; }
        this.drawn = seq;
        if (this.canvas.width !== bmp.width || this.canvas.height !== bmp.height) {
          this.canvas.width = bmp.width;
          this.canvas.height = bmp.height;
        }
        this.canvas.getContext('2d').drawImage(bmp, 0, 0);
        bmp.close();
        this.seq = seq;
        this.meta = meta;
        this.note.hidden = !this.hidden;
        if (this.hidden) this.note.textContent = 'The window is hidden: frames are paused.';
        this.render();
      }).catch(() => {});
    }

    message(m) {
      if (m.t === 'status') {
        const was = this.ctl;
        this.ctl = m.control === 'you';
        this.other = m.control === 'other';
        this.viewers = m.viewers;
        this.hidden = m.hidden;
        this.paused = m.paused;
        if (m.tab) this.tab = m.tab;
        // Focus moves to the page only when control was just taken (by the button), never later:
        // keys typed into the dashboard's own fields must not reach the page.
        if (this.ctl && !was && document.activeElement === this.bTake) this.kb.focus({ preventScroll: true });
        this.render();
      } else if (m.t === 'tabs') {
        this.tabs.replaceChildren(...m.tabs.map(t => el('option', { value: t.id, selected: t.id === this.tab }, (t.active ? '● ' : '') + (t.title || t.url || t.id))));
        this.tabs.value = this.tab;
      } else if (m.t === 'error') {
        toast(m.message, true);
      }
    }

    setPaused(p) {
      this.paused = p || null;
      this.render();
    }

    render() {
      const connected = this.ws && this.ws.readyState === 1;
      this.stage.classList.toggle('ctl', this.ctl);
      this.bTake.textContent = this.paused ? 'Take control' : 'Take over';
      this.bTake.hidden = this.ctl;
      this.bTake.disabled = !connected;
      this.bRelease.hidden = !this.ctl;
      this.bHand.hidden = !this.ctl && !this.paused;
      this.bPause.hidden = !!this.paused;
      this.bResume.hidden = !this.paused || this.ctl;
      for (const b of this.nav) b.disabled = !this.ctl;
      const age = this.meta && this.meta.ts ? Math.max(0, Math.round((Date.now() - this.meta.ts) / 100) / 10) + 's old' : 'no frame yet';
      const away = this.paused && this.paused.person === 'away';
      const who = this.ctl ? 'You are in control: the agent waits.' : this.other ? 'Another viewer has control.' :
        away ? 'Taken over, and nobody is in control: the agent waits until you take control and hand it back, or resume it.' :
        this.paused ? 'Paused: take control to use the page.' : 'View only. Take over to use the page.';
      this.status.textContent = who + ' · frame ' + age + ' · ' + (this.viewers || 0) + ' viewer(s)';
    }

    pos(e) {
      const r = this.canvas.getBoundingClientRect();
      return { nx: (e.clientX - r.left) / r.width, ny: (e.clientY - r.top) / r.height, seq: this.seq };
    }

    bind() {
      const c = this.canvas;
      let pending = null;
      c.addEventListener('mousedown', e => {
        if (!this.ctl) return;
        e.preventDefault();
        this.kb.focus({ preventScroll: true });
        this.send(Object.assign({ t: 'mouse', e: 'down', button: buttonNames[e.button] || 'left', clicks: e.detail || 1, mods: mods(e) }, this.pos(e)));
      });
      window.addEventListener('mouseup', this.onUp = e => {
        if (!this.ctl) return;
        this.send(Object.assign({ t: 'mouse', e: 'up', button: buttonNames[e.button] || 'left', clicks: e.detail || 1, mods: mods(e) }, this.pos(e)));
      });
      cleanup.push(() => window.removeEventListener('mouseup', this.onUp));
      c.addEventListener('mousemove', e => {
        if (!this.ctl) return;
        const first = pending === null;
        pending = e;
        if (first) requestAnimationFrame(() => {
          const ev = pending;
          pending = null;
          if (ev) this.send(Object.assign({ t: 'mouse', e: 'move', mods: mods(ev) }, this.pos(ev)));
        });
      });
      c.addEventListener('wheel', e => {
        if (!this.ctl) return;
        e.preventDefault();
        const k = e.deltaMode === 1 ? 40 : e.deltaMode === 2 ? (this.meta ? this.meta.dh : 800) : 1;
        this.send(Object.assign({ t: 'mouse', e: 'wheel', dx: e.deltaX * k, dy: e.deltaY * k, mods: mods(e) }, this.pos(e)));
      }, { passive: false });
      c.addEventListener('contextmenu', e => { if (this.ctl) e.preventDefault(); });
      const kb = this.kb;
      kb.addEventListener('keydown', e => {
        if (!this.ctl || e.isComposing || e.keyCode === 229) return;
        const primary = isMac ? e.metaKey : e.ctrlKey;
        if (primary && (e.key === 'v' || e.key === 'V')) return; // the paste event carries the text
        e.preventDefault();
        let text = '';
        if (e.key.length === 1 && !e.ctrlKey && !e.metaKey) text = e.key;
        else if (e.key === 'Enter') text = '\r';
        this.send({ t: 'key', e: 'down', key: e.key, code: e.code, kc: e.keyCode, loc: e.location, mods: mods(e), repeat: e.repeat, text });
      });
      kb.addEventListener('keyup', e => {
        if (!this.ctl || e.isComposing) return;
        e.preventDefault();
        this.send({ t: 'key', e: 'up', key: e.key, code: e.code, kc: e.keyCode, loc: e.location, mods: mods(e) });
      });
      kb.addEventListener('paste', e => {
        if (!this.ctl) return;
        e.preventDefault();
        const t = e.clipboardData ? e.clipboardData.getData('text/plain') : '';
        if (t && new TextEncoder().encode(t).length > maxPaste) { toast('That text is too long to paste here (1 MiB at most).', true); return; }
        if (t) this.send({ t: 'text', text: t });
      });
      kb.addEventListener('compositionend', e => {
        if (this.ctl && e.data) this.send({ t: 'text', text: e.data });
        kb.value = '';
      });
      kb.addEventListener('input', e => { if (!e.isComposing) kb.value = ''; });
      // Keys and buttons held when the dashboard loses focus would never see their release:
      // the service lets go of them in the page.
      const letGo = () => { if (this.ctl) this.send({ t: 'blur' }); };
      kb.addEventListener('blur', letGo);
      window.addEventListener('blur', letGo);
      const onHide = () => { if (document.hidden) letGo(); };
      document.addEventListener('visibilitychange', onHide);
      cleanup.push(() => { window.removeEventListener('blur', letGo); document.removeEventListener('visibilitychange', onHide); });
    }
  }

  // ---- router ----
  function route() {
    if (signedOut) return;
    runCleanup();
    const h = location.hash || '#/';
    let m;
    for (const a of document.querySelectorAll('[data-nav]')) a.classList.remove('on');
    const on = n => { const a = document.querySelector('[data-nav="' + n + '"]'); if (a) a.classList.add('on'); };
    if ((m = h.match(/^#\/s\/([^/]+)$/))) { on('sessions'); sessionPage(decodeURIComponent(m[1])); }
    else if (h === '#/vault') { on('vault'); vaultPage(); }
    else if (h === '#/requests') { on('requests'); requestsPage(); }
    else { on('sessions'); sessionsPage(); }
  }

  document.getElementById('signout').addEventListener('click', async () => {
    try { await api('POST', '/logout', {}); } catch (_) { /* signed out anyway */ }
    showSignedOut();
  });
  window.addEventListener('hashchange', route);
  api('GET', '/me').then(() => {
    route();
    refreshBadge();
    setInterval(() => { if (!signedOut && !document.hidden) refreshBadge(); }, 5000);
  }).catch(e => { if (e.code !== 'SIGNED_OUT') main.replaceChildren(el('p', { class: 'muted', text: errText(e) })); });
})();
