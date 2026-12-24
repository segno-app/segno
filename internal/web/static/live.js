// The Queues page's live-queue card (contract §7.9.14): follows live.updated over
// the web session's socket (GET /live/events), sends the remote's buttons as JSON to POST /live/command and
// /live/transfer, and opens the output menu on 409 no_player. Without this script every control is a plain form (303
// back to /queues) and the card shows the state of the page load.
(function () {
  'use strict';
  var card = document.getElementById('live');
  if (!card || !window.WebSocket || !window.fetch) return;
  var $ = function (sel) { return card.querySelector(sel); };

  var texts = {
    no_answer: '{d} didn’t respond. Try again or pick another device.',
    song_unavailable: '{d} couldn’t play that song. Try another one.',
    cannot_play: '{d} couldn’t start playback.',
    device_offline: '{d} is offline. Pick another device.',
    index_mismatch: 'The queue changed in the meantime. Try again.',
    end_of_queue: 'That’s the end of the queue.',
    empty_queue: 'The queue is empty. Play something first.',
    not_found: 'That queue no longer exists.'
  };
  var banner = document.querySelector('[data-live-error]');
  // A reload asked for by live.updated waits while a command is in flight, so its answer (409 no_player: the output
  // menu; an error: the banner) is not lost; what to show is carried over the reload.
  var inflight = 0, reloadPending = false, AFTER = 'segno-live-after';
  function reloadPage(after) {
    if (after) try { sessionStorage.setItem(AFTER, JSON.stringify(after)); } catch (x) {}
    location.reload();
  }
  function say(code, device) {
    var t = (texts[code] || 'That didn’t work. Try again.').replace('{d}', device || 'The device');
    if (!banner) {
      banner = document.createElement('p');
      banner.className = 'banner bad';
      banner.setAttribute('role', 'alert');
      card.parentNode.insertBefore(banner, card);
    }
    banner.textContent = t;
    banner.hidden = false;
  }
  function openOutput() {
    var out = document.getElementById('output');
    if (!out) return;
    out.open = true;
    var r = out.querySelector('[data-live-reason]');
    if (r) { // the same rule as the server's outputReason (live.go)
      r.textContent = out.querySelector('[data-live-outputs] .orow:not(:disabled)') ? 'Nothing is playing; pick a device.' :
        'No player is online. Open Segno on a device that plays.';
      r.hidden = false;
    }
  }
  // The cover strip's fixed window (ADR-14; the same rules as the server's windowFor, queueview.go): never
  // scrolls, recomputed when the width changes; a side with hidden covers fades, one extra cover past a cut right edge.
  var TILE = 40, GAP = 6;
  function layoutStrip(st) {
    var runs = st.querySelectorAll('[data-run]'), total = runs.length, resume = Math.max(0, +st.getAttribute('data-resume') || 0);
    var capacity = Math.max(3, Math.floor((st.clientWidth + GAP) / (TILE + GAP)));
    var start = 0, count = total, before = 0, after = 0;
    if (total > capacity) {
      start = Math.min(Math.max(0, resume - 2), total - capacity);
      count = capacity; before = start; after = total - start - capacity;
    }
    var end = start + count + (after > 0 ? 1 : 0);
    runs.forEach(function (b, k) { b.hidden = k < start || k >= end; });
    st.classList.toggle('fade-l', before > 0);
    st.classList.toggle('fade-r', after > 0);
    var t = [];
    if (before) t.push(before + ' earlier ' + (before === 1 ? 'album' : 'albums'));
    if (after) t.push(after + ' more after');
    st.title = t.join(' · ');
  }
  var strips = document.querySelectorAll('[data-strip]');
  strips.forEach(layoutStrip);
  if (window.ResizeObserver) {
    var ro = new ResizeObserver(function (es) { es.forEach(function (en) { layoutStrip(en.target); }); });
    strips.forEach(function (st) { ro.observe(st); });
  }
  // A strip cover plays that queue from its album (switch {queueId, index}) and does not fold the card.
  document.addEventListener('click', function (e) {
    var b = e.target.closest ? e.target.closest('[data-run]') : null;
    if (!b) return;
    e.preventDefault();
    e.stopPropagation();
    var f = document.getElementById(b.getAttribute('form'));
    if (!f) return;
    send('/live/command', { action: 'switch', queueId: f.querySelector('[name=queueId]').value, index: +b.value });
  }, true);

  // The output menu (and the "After every queue" menu) closes on a click outside it and on Escape.
  document.addEventListener('click', function (e) {
    document.querySelectorAll('details.output[open]').forEach(function (out) {
      if (!out.contains(e.target)) out.open = false;
    });
  });
  // "After every queue" saves on choose (the same form a page without JavaScript posts, answered with a 303).
  document.addEventListener('submit', function (e) {
    var f = e.target;
    if (!f.hasAttribute || !f.hasAttribute('data-eoq')) return;
    e.preventDefault();
    var b = e.submitter;
    if (!b) return;
    fetch(f.action, { method: 'POST', credentials: 'same-origin', body: new URLSearchParams({ end: b.value }) }).then(function (r) {
      if (!r.ok) throw new Error();
      f.querySelectorAll('.orow').forEach(function (o) { o.setAttribute('aria-checked', String(o === b)); });
      var t = f.closest('details').querySelector('[data-eoq-text]');
      if (t) t.textContent = b.textContent.trim();
      f.closest('details').open = false;
    }).catch(function () { say(''); });
  });
  document.addEventListener('keydown', function (e) {
    var out = document.getElementById('output');
    if (e.key === 'Escape' && out && out.open) { out.open = false; out.querySelector('summary').focus(); }
  });

  var fmt = function (ms) {
    var s = Math.floor(Math.max(0, ms) / 1000), h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60, x = ('0' + s % 60).slice(-2);
    return h ? h + ':' + ('0' + m).slice(-2) + ':' + x : m + ':' + x;
  };

  // Seek bar: the position runs on locally between events; one seek on release; ←/→ ±10 s; a
  // time label follows the pointer.
  var state = { pos: 0, dur: 0, at: Date.now(), playing: false };
  var seek = $('[data-live-seek]'), tip = $('[data-live-seektip]');
  var seeking = false, keyTimer = null;
  function paint(pos) {
    if (!seek) return;
    seek.value = pos;
    seek.style.setProperty('--p', (state.dur > 0 ? Math.min(100, pos * 100 / state.dur) : 0) + '%');
    seek.setAttribute('aria-valuetext', fmt(pos) + ' of ' + fmt(state.dur));
  }
  if (seek) {
    state.pos = +seek.value; state.dur = +seek.max;
    seek.addEventListener('input', function () {
      seeking = true;
      paint(+seek.value);
      var p = $('[data-live-pos]');
      if (p) p.textContent = fmt(+seek.value);
    });
    seek.addEventListener('change', function () {
      // A keyboard step fires change at once: wait for the keys to settle, so ←←← is one seek.
      clearTimeout(keyTimer);
      keyTimer = setTimeout(function () {
        seeking = false;
        state.pos = +seek.value; state.at = Date.now();
        send('/live/command', { action: 'seek', positionMs: +seek.value });
      }, 350);
    });
    seek.addEventListener('keydown', function (e) { // ←/→: ±10 s
      var d = { ArrowLeft: -10000, ArrowRight: 10000, ArrowDown: -10000, ArrowUp: 10000 }[e.key];
      if (!d) return;
      e.preventDefault();
      var base = seeking ? +seek.value : state.pos + (state.playing ? Date.now() - state.at : 0);
      seek.value = Math.max(0, Math.min(state.dur, base + d));
      seek.dispatchEvent(new Event('input'));
      seek.dispatchEvent(new Event('change'));
    });
    seek.addEventListener('pointermove', function (e) {
      if (!tip || !state.dur) return;
      var r = seek.getBoundingClientRect(), f = Math.min(1, Math.max(0, (e.clientX - r.left) / r.width));
      tip.textContent = fmt(f * state.dur);
      tip.style.left = (f * 100) + '%';
      tip.hidden = false;
    });
    seek.addEventListener('pointerleave', function () { if (tip) tip.hidden = true; });
  }
  function tick() {
    var pos = state.pos + (state.playing ? Date.now() - state.at : 0);
    if (state.dur > 0) pos = Math.min(pos, state.dur);
    if (seeking) return;
    var p = $('[data-live-pos]');
    if (p) p.textContent = fmt(pos);
    paint(pos);
  }
  setInterval(tick, 500);

  // A transfer or a Play that Segno sends on to a device waits up to resultTimeoutMs (6 s) for its answer: until
  // command.done / command.failed with its commandId, or a live.updated that shows the target holding, the play
  // button has its gold ring and the chip says "Starting on X…".
  var PENDING_MS = 6000; // resultTimeoutMs (§3.6)
  var pending = null; // { id, name, kind, targetId, needPlaying, timer }
  function newId() {
    return 'web_' + (window.crypto && crypto.randomUUID ? crypto.randomUUID() : Date.now().toString(36) + Math.random().toString(36).slice(2));
  }
  function deviceOf(id) {
    var f = null;
    ((last && last.devices) || []).forEach(function (d) { if (id && d.deviceId === id) f = d; });
    return f;
  }
  function showChip() {
    if (pending && pending.name) setChip({ text: 'Starting on ' + pending.name + '…', cls: 'paused', kind: pending.kind });
    else if (last) setChip(chipOf(last));
  }
  function setPending(p) {
    if (pending) clearTimeout(pending.timer);
    pending = p;
    if (p) p.timer = setTimeout(function () { setPending(null); }, PENDING_MS);
    var b = $('.playbtn');
    if (b) b.classList.toggle('pending', !!p);
    showChip();
  }
  function nameTarget(id) { // the pending command's target, once known
    var d = deviceOf(id);
    if (!pending) return;
    pending.targetId = id;
    if (d) { pending.name = d.deviceName; pending.kind = d.kind; }
    showChip();
  }

  var toggleBtn = $('[data-live-toggle-btn]');
  function send(url, body) {
    if (banner) banner.hidden = true; // an old message goes when a new command is sent, never on its answer
    var wait = url === '/live/transfer' || body.action === 'play' || body.action === 'restart';
    if (wait) {
      body.commandId = newId();
      setPending({ id: body.commandId, name: '', kind: '', targetId: '', needPlaying: url !== '/live/transfer' });
      if (body.toDeviceId) nameTarget(body.toDeviceId);
    }
    inflight++;
    var settled = false;
    function settle() { if (!settled) { settled = true; inflight--; } }
    return fetch(url, {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
    }).then(function (r) {
      return r.json().catch(function () { return {}; }).then(function (j) {
        settle();
        if (reloadPending && !inflight) {
          var dev = (deviceOf(body.toDeviceId) || {}).deviceName;
          if (r.ok) location.reload();
          else if (j.code === 'no_player') reloadPage({ output: true });
          else reloadPage({ code: j.code || '', device: dev || '' });
          return;
        }
        if (r.ok) {
          if (!wait || !pending || pending.id !== body.commandId) return;
          if (j.outcome !== 'sent') setPending(null); // nothing is sent to wait for
          else if (j.target) { if (j.target.deviceName && !deviceOf(j.target.deviceId)) pending.name = j.target.deviceName; nameTarget(j.target.deviceId); }
          return;
        }
        if (wait) setPending(null);
        if (j.code === 'no_player') openOutput();
        else if (j.code === 'index_mismatch' && body.action === 'jump') location.reload(); // the rows are stale
        else say(j.code, (deviceOf(body.toDeviceId) || {}).deviceName);
      });
    }).catch(function () {
      settle();
      if (wait) setPending(null);
      if (reloadPending && !inflight) { reloadPage({ code: '' }); return; }
      say('');
    });
  }

  document.addEventListener('submit', function (e) {
    var f = e.target;
    if (!f.hasAttribute || !f.hasAttribute('data-live-cmd')) return;
    e.preventDefault();
    var row = f.querySelector('.trow');
    if (row && row.hasAttribute('aria-current')) return; // the current row does nothing
    var body = {};
    new FormData(f).forEach(function (v, k) {
      body[k] = (k === 'index' || k === 'positionMs') ? +v : v;
    });
    if (f.getAttribute('action') === '/live/transfer') document.getElementById('output').open = false;
    send(f.getAttribute('action'), body);
  });

  // Folding (<details>): keep the state in the address, so a reload (another queue, other items) renders it the same.
  function setQuery(key, val) {
    var u = new URL(location.href);
    if (val === null) u.searchParams.delete(key); else u.searchParams.set(key, val);
    history.replaceState(null, '', u.pathname + u.search);
  }
  // Only a user's toggle is written: a <details> rendered open fires toggle at load too (it would write ?items=show).
  var fold = $('[data-live-fold]'), foldOpen = fold && fold.open;
  if (fold) fold.addEventListener('toggle', function () {
    if (fold.open === foldOpen) return;
    foldOpen = fold.open;
    setQuery('items', fold.open ? 'show' : 'hide');
  });
  // Other queues: the open card is kept in the address (?open=<id>), so a reload renders it open again.
  document.querySelectorAll('details.qcard[data-open]').forEach(function (d) {
    var was = d.open;
    d.addEventListener('toggle', function () {
      if (d.open === was) return;
      was = d.open;
      var id = d.getAttribute('data-open'), cur = new URL(location.href).searchParams.get('open');
      if (d.open) setQuery('open', id);
      else if (cur === id) setQuery('open', null);
    });
  });

  // The same icons as the server's deviceIcon (render.go), by the device's kind (decided by Segno).
  var KIND_ICONS = {
    phone: '<rect x="7" y="2.5" width="10" height="19" rx="2"/><path d="M11 18.5h2"/>',
    tablet: '<rect x="4.5" y="3" width="15" height="18" rx="2"/><path d="M11 18h2"/>',
    laptop: '<rect x="4" y="5" width="16" height="11" rx="1.5"/><path d="M2 19h20"/>',
    desktop: '<rect x="3" y="4" width="18" height="12" rx="1.5"/><path d="M8 20h8M12 16v4"/>',
    car: '<path d="M3.5 16.5v-3.2l2.1-5A2 2 0 0 1 7.4 7h9.2a2 2 0 0 1 1.8 1.3l2.1 5v3.2z"/><path d="M3.5 13.3h17"/><circle cx="7.5" cy="16.5" r="1.6"/><circle cx="16.5" cy="16.5" r="1.6"/>',
    web: '<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"/>',
    other: '<rect x="5" y="5" width="14" height="14" rx="3"/><circle cx="12" cy="12" r="1.5"/>'
  };
  function icon(kind) {
    if (!KIND_ICONS[kind]) kind = 'other';
    return '<svg class="devicon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" role="img" aria-label="' + kind + '">' + KIND_ICONS[kind] + '</svg>';
  }

  // Text and attribute values alike: & < > " ' (a device id is a client's string and lands in value="…" and data-device="…").
  var ESC = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' };
  function esc(t) { return (t == null ? '' : String(t)).replace(/[&<>"']/g, function (c) { return ESC[c]; }); }

  // The device chip: the same states as the server's liveChip (live.go), from the lease holder like the menu's check,
  // plus Reconnecting… while this page's socket is down.
  function chipOf(l) {
    var q = l.queue, devs = l.devices || [];
    if (q && (q.finished || q.itemCount === 0)) { // finished or empty: just the device Play goes to
      var t = l.playTarget && l.playTarget.deviceName ? l.playTarget : l.lastPlayer, tp = '';
      devs.forEach(function (d) { if (t && d.deviceId === t.deviceId) tp = d.kind; });
      if (t && t.deviceName) return { text: t.deviceName, cls: 'paused', kind: tp };
    }
    if (q && q.lease) {
      var p = '', name = q.lease.deviceName;
      devs.forEach(function (d) { if (d.deviceId === q.lease.deviceId) { p = d.kind; name = d.deviceName; } });
      return q.state === 'playing' ? { text: name, cls: 'playing', kind: p } :
        { text: 'Paused on ' + name, cls: 'paused', kind: p };
    }
    var lp = l.lastPlayer;
    if (lp) return lp.online ? { text: 'Paused on ' + lp.deviceName, cls: 'paused', kind: lp.kind } :
      { text: lp.deviceName + ' is offline', cls: 'offline', kind: lp.kind };
    for (var i = 0; i < devs.length; i++) if (devs[i].online && devs[i].canPlay) return { text: 'Pick a device', cls: 'paused', kind: '' };
    return { text: 'No device online', cls: 'offline', kind: '' };
  }
  var chipEl = $('[data-live-chip]');
  function setChip(c) {
    if (!chipEl) return;
    chipEl.className = 'chip ' + c.cls;
    chipEl.innerHTML = '<span class="dot" aria-hidden="true"></span>' + (c.kind ? icon(c.kind) : '') +
      '<span data-live-chiptext>' + esc(c.text) + '</span>' +
      '<svg class="chev" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="m6 9 6 6 6-6"/></svg>';
  }
  var last = null, lastItems = null;
  (function () { // what a reload deferred by a command in flight still has to show (reloadPage)
    var a = null;
    try { a = JSON.parse(sessionStorage.getItem(AFTER) || 'null'); sessionStorage.removeItem(AFTER); } catch (x) {}
    if (!a) return;
    if (a.output) openOutput(); else say(a.code, a.device);
  })();

  // The output menu's rows, rebuilt from every live.updated (the same rules as the server's outputRows, live.go): the
  // check and "Playing" go with the lease holder, which is never shown offline.
  function ago(ts) {
    var d = Date.now() - Date.parse(ts);
    if (!(d >= 0)) d = 0;
    if (d < 120000) return 'just now';
    if (d < 3600000) return Math.floor(d / 60000) + ' min ago';
    if (d < 172800000) return Math.floor(d / 3600000) + ' h ago';
    return Math.floor(d / 86400000) + ' days ago';
  }
  var CHECK = '<svg class="check" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" aria-hidden="true"><path d="m5 12 5 5 9-10"/></svg>';
  function renderOutputs(l) {
    var box = $('[data-live-outputs]');
    if (!box) return;
    var q = l.queue, holder = q && q.lease ? q.lease.deviceId : '', playing = q && q.state === 'playing';
    var html = '';
    (l.devices || []).forEach(function (d) {
      if (!d.canPlay) return;
      var isH = d.deviceId === holder, sub, off = false;
      if (isH) sub = (playing ? 'Playing' : 'Paused') + ' · ' + (d.online ? (d.appName || d.app) : 'Reconnecting…');
      else if (d.online) sub = 'Online · ' + (d.appName || d.app);
      else { sub = 'Offline · seen ' + ago(d.lastSeenAt); off = true; }
      html += '<form method="post" action="/live/transfer" data-live-cmd><input type="hidden" name="toDeviceId" value="' + esc(d.deviceId) + '">' +
        '<button class="orow' + (isH ? ' holder' : '') + '" role="menuitem" data-device="' + esc(d.deviceId) + '"' + (off ? ' disabled' : '') + '>' +
        icon(d.kind) + '<span class="oname"><span>' + esc(d.deviceName) + '</span><small>' + esc(sub) + '</small></span>' +
        (isH ? CHECK : '') + '</button></form>';
    });
    box.innerHTML = html || '<span class="dim fs-13">No devices yet. Open Segno on a device that plays.</span>';
  }

  var nav = document.getElementById('navplay');
  var PLAY = '<svg width="20" height="20" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M8 5v14l11-7z"/></svg>';
  var PAUSE = '<svg width="20" height="20" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M7 5h4v14H7zM13 5h4v14h-4z"/></svg>';
  function setText(sel, t) { var e = $(sel); if (e) e.textContent = t; }

  function apply(l) {
    last = l;
    var q = l.queue;
    if (pending && q && q.lease && q.lease.deviceId === pending.targetId && (!pending.needPlaying || q.state === 'playing')) setPending(null);
    // The item count the server rendered is data-count (not the rows: a removed song is an "Unavailable song" row, but
    // an empty card has none).
    if ((q ? q.id : '') !== card.getAttribute('data-queue') || (q && q.itemCount !== +card.getAttribute('data-count')) ||
        (q && q.now && card.dataset.album && q.now.albumId !== card.dataset.album) ||
        (q && String(!!q.finished) !== (card.dataset.finished || 'false'))) {
      if (inflight) reloadPending = true; else location.reload(); // another live queue, other items or another album: the server renders them
      return;
    }
    var items = q && q.items ? q.items.join(',') : '';
    if (lastItems !== null && items !== lastItems) { // shuffle or move: same count, other order
      lastItems = items;
      if (inflight) reloadPending = true; else location.reload();
      return;
    }
    lastItems = items;
    showChip();
    renderOutputs(l);
    if (!q) return;
    var playing = q.state === 'playing' && !!q.lease;
    if (nav) nav.hidden = !playing;
    card.classList.toggle('is-playing', playing);
    var tg = $('[data-live-toggle]');
    if (tg) tg.value = playing ? 'pause' : 'play';
    if (toggleBtn) {
      var tipText = l.playTarget && l.playTarget.deviceName ? 'Play resumes on ' + l.playTarget.deviceName :
        (l.lastPlayer && l.lastPlayer.online ? 'Play resumes on ' + l.lastPlayer.deviceName : 'Pick a device to play');
      toggleBtn.innerHTML = playing ? PAUSE : PLAY;
      toggleBtn.setAttribute('aria-label', playing ? 'Pause' : 'Play');
      toggleBtn.title = playing ? 'Pause' : tipText;
    }
    var n = q.now;
    if (n) {
      var title = $('[data-live-title]');
      if (title && title.dataset.song !== n.songId) {
        title.dataset.song = n.songId;
        title.textContent = n.title;
        title.href = '/albums/' + encodeURIComponent(n.albumId) + '#t-' + encodeURIComponent(n.songId);
        var sub = $('[data-live-sub]');
        if (sub) {
          sub.innerHTML = (n.artistId ? '<a href="/artists/' + encodeURIComponent(n.artistId) + '">' + esc(n.artistName) + '</a>' : esc(n.artistName)) +
            (n.albumId ? ' · <a href="/albums/' + encodeURIComponent(n.albumId) + '">' + esc(n.albumName) + '</a>' : '') +
            (n.year ? ' · ' + n.year : '');
        }
        setText('[data-live-kalbum]', n.albumName);
      }
      state.dur = n.durationMs;
      if (seek) seek.max = n.durationMs;
      setText('[data-live-dur]', fmt(n.durationMs));
    }
    setText('[data-live-kidx]', q.currentIndex + 1);
    setText('[data-live-kcount]', q.itemCount);
    state.pos = q.positionMsAt; state.at = Date.now(); state.playing = playing;
    // The track list (ADR-14): only the current row is marked, with the playing device's icon; the title
    // is gold while it plays (CSS, .live.is-playing). Auto-scroll keeps the current row's album block in view unless
    // the previous current row was off screen (never fight the user).
    var holderKind = '';
    if (q.lease) (l.devices || []).forEach(function (d) { if (d.deviceId === q.lease.deviceId) holderKind = d.kind; });
    var prev = card.querySelector('[data-live-rows] .trow.cur'), next = null;
    var prevVisible = prev ? onScreen(prev) : true;
    card.querySelectorAll('[data-live-rows] .trow[data-index]').forEach(function (b) {
      var cur = !q.finished && +b.getAttribute('data-index') === q.currentIndex;
      b.classList.toggle('cur', cur);
      if (cur) { b.setAttribute('aria-current', 'true'); next = b; } else b.removeAttribute('aria-current');
      var g = b.querySelector('[data-devg]');
      if (g) g.innerHTML = cur && holderKind ? icon(holderKind) : '';
    });
    if (next && next !== prev && prevVisible) keepInView(next);
    var dj = $('[data-live-dj]'); // DJ mode: a DJ queue
    if (dj) dj.hidden = !q.station;
    tick();
  }
  function onScreen(el) {
    var r = el.getBoundingClientRect();
    return r.bottom > 0 && r.top < window.innerHeight;
  }
  // Keep the current row's album block in view: its top when it fits, else about 5 rows of context below the row.
  function keepInView(row) {
    var block = row.closest('[data-block]') || row, vh = window.innerHeight;
    var b = block.getBoundingClientRect(), r = row.getBoundingClientRect(), dy = 0;
    if (b.height <= vh - 24) {
      if (b.top < 0) dy = b.top - 12; else if (b.bottom > vh) dy = Math.min(b.bottom - vh + 12, b.top - 12);
    } else {
      var want = r.bottom + 5 * r.height - vh;
      if (r.top < 0) dy = r.top - 12; else if (want > 0) dy = Math.min(want, r.top - 12);
    }
    if (dy) window.scrollBy({ top: dy, behavior: 'smooth' });
  }

  var t0 = $('[data-live-title]');
  if (t0) {
    var m = /#t-(.+)$/.exec(t0.getAttribute('href') || '');
    if (m) t0.dataset.song = decodeURIComponent(m[1]);
    var a = /^\/albums\/([^#]+)/.exec(t0.getAttribute('href') || '');
    if (a) card.dataset.album = decodeURIComponent(a[1]);
  }

  var since = '', retry = 1000, down = null;
  function reconnecting() {
    if (chipEl) setChip({ text: 'Reconnecting…', cls: 'reconnecting', kind: '' });
  }
  function connect() {
    var ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/live/events' + (since ? '?since=' + since : ''));
    ws.onopen = function () { clearTimeout(down); showChip(); };
    ws.onmessage = function (m) {
      var e;
      try { e = JSON.parse(m.data); } catch (x) { return; }
      if (e.id) since = String(e.id);
      if (e.type === 'live.updated') apply(e.data);
      else if (e.type === 'command.done' || e.type === 'command.failed') {
        if (pending && e.data.commandId === pending.id) setPending(null);
        // superseded: the user picked another device or paused meanwhile, not an error
        if (e.type === 'command.failed' && e.data.reason !== 'superseded') say(e.data.reason, e.data.by && e.data.by.deviceName);
      }
      else if (e.type === 'resync') location.reload();
      retry = 1000;
    };
    ws.onclose = function (ev) {
      // 4001: this is one of the oldest tabs of the browser session; newer tabs are live (at most 4 connections), this one stays as is.
      if (ev.code === 4001) return;
      clearTimeout(down);
      down = setTimeout(reconnecting, 1500); // a quick reconnect shows nothing
      setTimeout(connect, retry); retry = Math.min(retry * 2, 30000);
    };
  }
  connect();
})();
