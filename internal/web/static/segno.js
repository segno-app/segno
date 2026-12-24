// Segno web page: progressive enhancement only (ADR-09: every action also works as a plain form or link).
(function () {
  'use strict';
  // "/" focuses the search field.
  document.addEventListener('keydown', function (e) {
    if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) return;
    var t = e.target;
    if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.isContentEditable)) return;
    var q = document.querySelector('[data-search]');
    if (q) { e.preventDefault(); q.focus(); }
  });

  // A popover menu (<details class="picmenu">, the playlist picture menu) closes on a click outside it.
  document.addEventListener('click', function (e) {
    document.querySelectorAll('details.picmenu[open]').forEach(function (d) {
      if (!d.contains(e.target)) d.open = false;
    });
  });

  // Drop an image on [data-drop="<form id>"] to upload it through that form.
  document.querySelectorAll('[data-drop]').forEach(function (el) {
    var form = document.getElementById(el.getAttribute('data-drop'));
    if (!form) return;
    var input = form.querySelector('input[type=file]');
    ['dragenter', 'dragover'].forEach(function (ev) {
      el.addEventListener(ev, function (e) { e.preventDefault(); el.classList.add('drop-over'); });
    });
    ['dragleave', 'drop'].forEach(function (ev) {
      el.addEventListener(ev, function () { el.classList.remove('drop-over'); });
    });
    el.addEventListener('drop', function (e) {
      e.preventDefault();
      var f = e.dataTransfer && e.dataTransfer.files && e.dataTransfer.files[0];
      if (!f || !/^image\//.test(f.type)) return;
      var dt = new DataTransfer();
      dt.items.add(f);
      input.files = dt.files;
      form.submit();
    });
  });

  // A file chosen in an upload form is sent right away.
  document.querySelectorAll('form[data-autosubmit] input[type=file]').forEach(function (inp) {
    inp.addEventListener('change', function () { if (inp.files.length) inp.form.submit(); });
  });

  // Handlers below are delegated from document, so parts swapped in by the live refresh work too.

  // Picture menu (album and artist pages): closes on a click elsewhere and on Escape.
  document.addEventListener('click', function (e) {
    document.querySelectorAll('details.artmenu[open]').forEach(function (d) { if (!d.contains(e.target)) d.open = false; });
  });
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') return;
    document.querySelectorAll('details.artmenu[open]').forEach(function (d) { d.open = false; d.querySelector('summary').focus(); });
  });

  // Image viewer: links with data-viewer open the image alone in a dialog; a click anywhere closes it.
  var dlg = document.getElementById('viewer');
  if (dlg && dlg.showModal) {
    document.addEventListener('click', function (e) {
      var a = e.target.closest && e.target.closest('a[data-viewer]');
      if (!a) return;
      e.preventDefault();
      dlg.querySelector('img').src = a.href;
      dlg.showModal();
    });
    dlg.addEventListener('click', function () { dlg.close(); });
  }

  // Copy buttons (Devices, show-once token): data-copy names the field or block to copy; without the clipboard the
  // text is selected instead.
  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('button[data-copy]');
    if (!btn) return;
    var el = document.getElementById(btn.getAttribute('data-copy'));
    if (!el) return;
    var text = el.value !== undefined ? el.value : el.textContent, label = btn.textContent;
    var selectIt = function () {
      if (el.select) { el.focus(); el.select(); return; }
      var r = document.createRange(); r.selectNodeContents(el);
      var sel = window.getSelection(); sel.removeAllRanges(); sel.addRange(r);
    };
    if (!navigator.clipboard) { selectIt(); return; }
    navigator.clipboard.writeText(text).then(function () {
      btn.textContent = 'Copied';
      setTimeout(function () { btn.textContent = label; }, 1600);
    }, selectIt);
  });

  // Confirmation: buttons with data-confirm ask before their form is sent.
  // (delegated, so forms in live parts that were swapped in ask too)
  document.addEventListener('submit', function (e) {
    var f = e.target;
    if (f.matches && f.matches('form[data-confirm]') && !window.confirm(f.getAttribute('data-confirm'))) e.preventDefault();
  });

  // Choose tracks: a disc's box ticks or unticks all of its tracks and shows whether they all are,
  // none are (unticked) or some are (mixed). Without JavaScript the boxes stay hidden and each track is ticked alone.
  var discBoxes = function (disc) {
    return document.querySelectorAll('input[name="show"][data-disc="' + disc + '"]');
  };
  var syncDisc = function (box) {
    var on = 0, all = discBoxes(box.getAttribute('data-disc'));
    all.forEach(function (t) { if (t.checked) on++; });
    box.checked = on === all.length;
    box.indeterminate = on > 0 && on < all.length;
  };
  document.querySelectorAll('label.tick[data-disc][hidden]').forEach(function (l) { l.hidden = false; });
  document.querySelectorAll('input[type="checkbox"][data-disc]:not([name])').forEach(syncDisc);
  document.addEventListener('change', function (e) {
    var t = e.target;
    if (!t.matches || !t.matches('input[type="checkbox"][data-disc]')) return;
    var disc = t.getAttribute('data-disc');
    if (!t.name) {
      discBoxes(disc).forEach(function (x) { x.checked = t.checked; });
    } else {
      var box = document.querySelector('input[type="checkbox"][data-disc="' + disc + '"]:not([name])');
      if (box) syncDisc(box);
    }
  });

  // Copy buttons: hidden without JavaScript, shown here (and again after a live swap).
  var showCopy = function () { document.querySelectorAll('[data-copy][hidden]').forEach(function (b) { b.hidden = false; }); };
  showCopy();
  document.addEventListener('click', function (e) {
    var b = e.target.closest && e.target.closest('[data-copy]');
    if (!b) return;
    e.preventDefault();
    var src = document.getElementById(b.getAttribute('data-copy'));
    if (src && navigator.clipboard) navigator.clipboard.writeText(src.textContent).then(function () { b.textContent = 'Copied'; });
  });
  // Live parts: elements with data-live and an id are swapped in place from a fresh copy every 5 s
  // while the tab is visible: the whole page when it has its own live parts, else just the Now playing block. In
  // between, Now playing bars (data-pos/data-dur, extrapolated as in §7.1) and countdowns (data-left, ms) tick every
  // second. Without JavaScript the page is as before: up to date when loaded.
  if (window.fetch && window.DOMParser && document.querySelector('[data-live][id]')) {
    var t0 = Date.now();
    var fmt = function (ms) {
      var s = Math.floor(ms / 1000), h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60, x = ('0' + s % 60).slice(-2);
      return h ? h + ':' + ('0' + m).slice(-2) + ':' + x : m + ':' + x;
    };
    var tick = function () {
      var el = Date.now() - t0;
      document.querySelectorAll('[data-pos]').forEach(function (i) {
        var dur = +i.getAttribute('data-dur'), pos = Math.min(dur, +i.getAttribute('data-pos') + el);
        if (dur > 0) i.style.width = (pos * 100 / dur) + '%';
        var t = i.closest('.npt') && i.closest('.npt').querySelector('[data-time]');
        if (t) t.textContent = fmt(pos) + ' / ' + fmt(dur);
      });
      document.querySelectorAll('[data-left]').forEach(function (i) {
        var left = Math.max(0, +i.getAttribute('data-left') - el), total = +i.getAttribute('data-total');
        if (i.hasAttribute('data-zero')) { // a label that changes once the countdown has ended
          if (left <= 0) i.textContent = i.getAttribute('data-zero');
        } else if (total > 0) i.style.width = Math.max(0, Math.min(100, (total - left) * 100 / total)) + '%';
        else i.textContent = Math.ceil(left / 1000);
      });
    };
    var url = location.href; // pages with live parts (scans) refresh them; the Queues page has live.js
    var busy = false;
    var poll = setInterval(function () {
      if (document.hidden || busy) return;
      busy = true;
      fetch(url, { credentials: 'same-origin' }).then(function (r) {
        if (!r.ok || r.redirected) { clearInterval(poll); return null; } // signed out or gone: stop asking
        return r.text();
      }).then(function (html) {
        if (html == null) return;
        var doc = new DOMParser().parseFromString(html, 'text/html');
        var dlg = document.querySelector('dialog[open]');
        document.querySelectorAll('[data-live][id]').forEach(function (old) {
          var fresh = doc.getElementById(old.id), a = document.activeElement;
          if (!fresh || fresh.tagName !== old.tagName || (dlg && old.contains(dlg))) return;
          if (a && old.contains(a) && /^(INPUT|TEXTAREA|SELECT)$/.test(a.tagName)) return; // the user is typing there
          old.replaceWith(document.adoptNode(fresh));
        });
        t0 = Date.now();
        showCopy();
        tick();
      }).catch(function () {}).then(function () { busy = false; });
    }, 5000);
    setInterval(tick, 1000);
  }
})();
