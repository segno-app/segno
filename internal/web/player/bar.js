// The player: the bar at the bottom, the queue column, Now Playing, and the menus Play On, DJ and Queues.

import { h, fill, icon, kindIcon, join, count, length, place, ago, yearOf, range, touch, settings } from './util.js'
import { Selection } from './select.js'
import { dragSource, dropTarget, grip } from './drag.js'
import { glide, fadeIn } from './motion.js'
import { app, cover, menu, menuOf, songRow, stars, say, paint, mark, moreButton, empty, closeMenu } from './parts.js'

const live = () => app.connect.live
const queue = () => (app.connect.here ? app.connect.queue : live()?.queue)

// ---- Transport, shared by the bar and Now Playing ----

function transport(size) {
  const { connect } = app
  const button = (sign, label, act, className = 'flat') => h('button', { class: className, title: label, 'aria-label': label, onclick: act }, icon(sign, 20))
  const first = button('shuffle', 'Shuffle', async () => {
    const q = queue()
    if (!q?.station) return connect.command('shuffle', { on: !q?.shuffle })
    const albumId = connect.now?.albumId
    const name = connect.now?.albumName
    if (await busy(() => connect.command('dislike'))) say(`${name} won’t play on this DJ again.`, { label: 'Undo', act: () => app.api.delete(`/autodj/${q.station}/dislikes/${albumId}`).catch((e) => connect.problem(e)) })
  }, 'flat side')
  const last = button('repeat', 'Repeat', () => {
    const q = queue()
    if (q?.station) return busy(() => connect.command('skipAlbum'))
    return connect.command('repeat', { mode: { off: 'all', all: 'one', one: 'off' }[q?.repeat || 'off'] })
  }, 'flat side')
  const previous = button('previous', 'Previous', () => connect.previous())
  const next = button('next', 'Next', () => connect.next())
  const play = h('button.playbutton', { style: { '--side': size + 'px' }, onclick: () => connect.toggle() })
  // Dislike and Skip Album wait for the DJ, so that one press is one album.
  let waiting = false
  const busy = async (act) => {
    waiting = true
    update()
    const done = await act()
    waiting = false
    update()
    return done
  }
  const show = (b, sign, label, on) => {
    if (b.sign !== sign) fill(b, icon((b.sign = sign), 20))
    b.title = label
    b.setAttribute('aria-label', label)
    b.classList.toggle('on', !!on)
    if (label.startsWith('Shuffle') || label.startsWith('Repeat')) b.setAttribute('aria-pressed', String(!!on))
    else b.removeAttribute('aria-pressed')
  }
  const update = () => {
    const q = queue()
    const playing = connect.playing
    if (play.sign !== playing) {
      play.sign = playing
      fill(play, icon(playing ? 'pause' : 'play', size * 0.46))
    }
    const target = live()?.playTarget
    play.title = playing ? 'Pause' : live()?.queue?.finished ? 'Play Again' : target?.deviceId && target.deviceId !== connect.deviceId ? `Play on ${target.deviceName}` : 'Play'
    play.setAttribute('aria-label', play.title)
    const none = !q?.itemCount && !q?.entries?.length
    for (const b of [play, previous, next]) b.disabled = none
    if (q?.station) {
      show(first, 'dislike', 'Dislike')
      show(last, 'skipalbum', 'Skip Album')
    } else {
      show(first, 'shuffle', 'Shuffle', q?.shuffle)
      show(last, q?.repeat === 'one' ? 'repeatone' : 'repeat', { all: 'Repeat the Queue', one: 'Repeat This Song' }[q?.repeat] || 'Repeat', q?.repeat && q.repeat !== 'off')
    }
    first.disabled = last.disabled = none || waiting
  }
  return { el: h('div.transport', first, previous, play, next, last), update }
}

function seekBar() {
  const { connect } = app
  const at = h('span.time')
  const total = h('span.time')
  const bar = h('input.slider', { type: 'range', min: 0, max: 1000, step: 1000, value: 0, 'aria-label': 'Position' })
  let held = false
  bar.addEventListener('input', () => {
    held = true
    show(Number(bar.value))
  })
  bar.addEventListener('change', () => {
    connect.seek(Number(bar.value))
    held = false
  })
  const show = (ms) => {
    const max = Number(bar.max)
    at.textContent = place(ms)
    bar.style.setProperty('--part', max ? (ms / max) * 100 + '%' : '0%')
    bar.setAttribute('aria-valuetext', place(ms))
  }
  const update = () => {
    const ms = connect.now?.durationMs || 0
    bar.disabled = !ms
    if (Number(bar.max) !== ms) bar.max = ms
    total.textContent = ms ? place(ms) : ''
    if (held) return
    const pos = ms ? connect.positionMs : 0
    bar.value = pos
    show(pos)
    if (!ms) at.textContent = ''
  }
  return { el: h('div.seek', at, bar, total), update }
}

/** The device that played is gone. */
const lostDevice = () => {
  const { connect } = app
  const p = connect.player
  return !!(connect.now && p && !connect.here && p.deviceId !== connect.deviceId && (!p.online || p.state === 'dropped'))
}

// ---- Menus ----

export function playOn(e) {
  const { connect } = app
  const holder = live()?.activePlayer?.deviceId || (connect.here ? connect.deviceId : null)
  const on = holder || live()?.playTarget?.deviceId || connect.deviceId
  const others = (live()?.devices || []).filter((d) => d.canPlay && d.online && d.deviceId !== connect.deviceId)
  menu(e.currentTarget, [{ title: 'Play On' },
    { label: 'This Browser', icon: 'web', checked: on === connect.deviceId, act: () => connect.transfer(connect.deviceId) },
    ...others.map((d) => ({ label: d.deviceName, sub: d.appName, icon: kindIcon(d.kind), checked: on === d.deviceId, act: () => connect.transfer(d.deviceId) }))])
}

async function djMenu(e) {
  const at = e.currentTarget
  try {
    const { stations } = await app.api.get('/autodj/stations')
    const on = queue()?.station
    menu(at, [{ title: 'DJ', sub: 'Let Segno’s DJ pick your music, one album at a time.' }, ...stations.map((s) => ({ label: s.name, sub: s.summary, tip: s.description, icon: s.icon, checked: s.id === on,
      off: !s.albumCount, act: () => app.connect.load({ stationId: s.id }) }))])
  } catch (err) {
    app.connect.problem(err)
  }
}

export const queuesButton = () => h('button.flat.queuesbutton', { title: 'Queues', 'aria-label': 'Queues', 'aria-haspopup': 'menu', onclick: queuesMenu }, icon('queues'))

async function queuesMenu(e) {
  const at = e.currentTarget
  const { connect } = app
  let queues
  try {
    queues = (await app.api.get('/queues?include=runs')).items
  } catch (err) {
    return connect.problem(err)
  }
  const idx = (q) => q.playback?.index ?? 0
  const inRun = (q) => q.runs?.some((r) => r.count > 1 && r.start <= idx(q) && idx(q) < r.start + r.count)
  const title = (q) => (q.station && q.name?.trim() ? `${q.name.trim()} DJ` : q.playlistId ? q.name : q.now?.title && !inRun(q) ? q.now.title : q.now?.albumName || q.name)
  const liveId = live()?.queue?.id
  const m = mark()
  const row = (q) => {
    const on = q.id === liveId
    const now = on && connect.playing
    const by = q.playedBy
    const cur = idx(q)
    const at = Math.max(0, q.runs.findLastIndex((r) => r.start <= cur))
    const covers = q.runs.map((r, i) => ({ r, i })).filter(({ r, i }) => r.albumId && i >= at - 1).slice(0, 6)
    const pic = ({ r, i }) => h('span', cover(r.cover, 192, i < at || q.finished ? 'played' : ''),
      i === at && !q.finished && r.count > 1 && h('i', { style: { '--part': ((cur - r.start) / r.count) * 100 + '%' } }))
    return h('button.queueitem', { role: 'menuitemradio', 'aria-checked': String(on), onclick: () => { closeMenu(); if (!on) connect.switchTo(q.id) } },
      h('span', h('b', on && m && h('span.glyph', { title: m.words }, icon(m.icon, 15)), title(q)),
        h('small', { title: by?.deviceName }, by?.kind && !(on && m) && icon(kindIcon(by.kind), 14), now ? 'now' : ago(q.playedAt || q.updatedAt, true))),
      h('span.strip', covers.map(pic)))
  }
  const listed = queues.filter((q) => q.itemCount).sort((a, b) => (b.id === liveId) - (a.id === liveId)).slice(0, 13)
  menu(at, [...listed.map(row), listed.length && 'line',
    { label: 'New Queue', act: () => connect.command('new') },
    { label: 'Save as Playlist…', off: !queue()?.entries?.length, act: saveAsPlaylist }], 'queues')
}

function saveAsPlaylist() {
  const name = h('input', { type: 'text', maxLength: 100, required: true, value: queue()?.name || '', 'aria-label': 'Name' })
  const box = h('dialog.box', h('form', { method: 'dialog', onsubmit: async (e) => {
    e.preventDefault()
    try {
      await app.api.post('/live/save-as-playlist', { name: name.value.trim() })
      box.close()
      say('Saved as a playlist.')
    } catch (err) {
      app.connect.problem(err)
    }
  } }, h('h2', 'Save as Playlist'), name, h('footer', h('button.pill', { type: 'button', onclick: () => box.close() }, 'Cancel'), h('button.pill.main', 'Save'))))
  box.addEventListener('close', () => box.remove())
  document.body.append(box)
  box.showModal()
  name.select()
}

// ---- The bar ----

/** Play On and the volume, shared by the bar and Now Playing. Another device's button takes the place of both. */
export function tools() {
  const { connect } = app
  const on = h('button.flat.playon', { 'aria-haspopup': 'menu', onclick: playOn })
  const volume = h('input.slider.volume', { type: 'range', min: 0, max: 100, 'aria-label': 'Volume' })
  volume.addEventListener('input', () => {
    settings.set('volume', Number(volume.value))
    connect.engine.setVolume(volume.value / 100)
    update()
  })
  const vol = connect.engine.hasVolume && h('span.vol', icon('loud', 18), volume)
  const update = () => {
    const now = settings.get('volume', 100)
    if (Number(volume.value) !== now) volume.value = now
    volume.style.setProperty('--part', now + '%')
    const target = live()?.playTarget
    const m = mark()
    const away = m && !m.here ? connect.player : target?.deviceId && target.deviceId !== connect.deviceId ? target : null
    const name = away?.deviceName
    const sign = name ? kindIcon(live()?.devices.find((d) => d.deviceId === away.deviceId)?.kind || away.kind) : 'web'
    if (on.key !== sign + name) {
      on.key = sign + name
      fill(on, icon(sign), name && h('span', name))
      on.classList.toggle('away', !!name)
      on.title = `Play On: ${name || 'This Browser'}`
      on.setAttribute('aria-label', on.title)
      if (vol) vol.hidden = !!name
    }
  }
  return { el: h('div.tools', on, vol), update }
}

/** The DJ's button in the title bar. While a DJ is on, its name stands beside the sign, in the ink of the other buttons. */
export function djButton() {
  const el = h('button.flat.dj', { 'aria-haspopup': 'menu', onclick: djMenu })
  const update = () => {
    const name = queue()?.station ? queue().name : ''
    if (el.shows === name) return
    el.shows = name
    fill(el, icon('dj'), name && h('span', name))
    el.title = name ? `DJ: ${name}` : 'DJ'
    el.setAttribute('aria-label', el.title)
  }
  return { el, update }
}

export function playerBar() {
  const { connect } = app
  connect.engine.setVolume(settings.get('volume', 100) / 100)
  const buttons = transport(40)
  const seek = seekBar()
  const end = tools()
  const pic = h('a.barcover', { href: '#/playing', 'aria-label': 'Now Playing', title: 'Now Playing' })
  const title = h('a.title')
  const artist = h('span.sub')
  const el = h('footer.bar', h('div.song', pic, h('div.words', title, artist)), buttons.el, seek.el, end.el)
  let shown
  const update = () => {
    const now = connect.now
    const key = now ? now.songId + (now.cover?.id || '') : ''
    if (shown !== key) {
      shown = key
      fill(pic, cover(now?.cover, 192))
      title.textContent = now?.title || 'Nothing Queued'
      title.href = now ? '#/album/' + now.albumId : '#/'
    }
    const p = connect.player
    const lost = lostDevice()
    artist.textContent = lost ? `${p.deviceName} is offline · stopped at ${place(connect.positionMs)}` : now ? join(now.artistName, now.albumName) : ''
    artist.title = artist.textContent
    for (const part of [buttons, seek, end]) part.update()
  }
  return { el, update, tick: seek.update }
}

// ---- The queue ----

/** The queue's entries as album blocks (three or more songs of one album in a row, §7.9.15) and single songs. */
function blocks(entries) {
  const out = []
  for (let i = 0; i < entries.length;) {
    let n = 1
    while (entries[i].albumId && entries[i + n]?.albumId === entries[i].albumId) n++
    if (n >= 3) out.push({ start: i, count: n })
    else for (let k = 0; k < n; k++) out.push({ start: i + k, count: 1 })
    i += n
  }
  return out
}

/** Headings of a run's discs, by the index of the song they stand above. None when the run has one disc or a disc would
    get a second heading. songs: the run's songs, some may be unknown. */
function discHeads(songs) {
  const starts = songs.map((s, i) => i).filter((i) => songs[i] && songs[i].disc !== songs[i - 1]?.disc)
  const discs = starts.map((i) => songs[i].disc)
  if (discs.length < 2 || new Set(discs).size < discs.length) return new Map()
  return new Map(starts.map((from, k) => [from, h('div.disc', h('span', `Disc ${discs[k]}`), h('span', length(lengthOf(songs.slice(from, starts[k + 1])))))]))
}
const lengthOf = (songs) => songs.reduce((sum, s) => sum + (s?.durationMs || 0), 0)

const SHOWN = 300 // items drawn at first; a queue can hold 10,000

/** What the queue's songs can do in the column and beside the cover: be selected, moved, removed, and take music from a page.
    Every edit names the queue entries by their stable entryIds. */
function queueRows(list) {
  const { connect } = app
  let id // of the queue that is drawn; null: there is none
  let next = null // after songs were removed with the keyboard: the place that is selected then
  let entries = []
  const entryIdsOf = (places) => places.map((i) => entries[i]?.entryId).filter(Boolean)
  const removeIds = (entryIds) => (entryIds.length ? connect.edit('edit_remove', { entryIds }) : false)
  const remove = (places) => removeIds(entryIdsOf(places))
  const picks = new Selection(list, { remove: async (places) => {
    next = places[0]
    if (!await remove(places)) next = null
  } })
  /** Where songs end up that go into a gap; null when nothing would change. */
  const landing = (places, gap) => {
    const together = places.at(-1) - places[0] === places.length - 1
    return together && gap >= places[0] && gap <= places.at(-1) + 1 ? null : gap - places.filter((i) => i < gap).length
  }
  const placesOf = (entryIds) => entryIds.map((eid) => entries.findIndex((e) => e.entryId === eid)).filter((i) => i >= 0).sort((a, b) => a - b)
  const moveIds = (entryIds, gap) => {
    const curPlaces = placesOf(entryIds)
    const toIndex = curPlaces.length ? landing(curPlaces, gap) : null
    return toIndex !== null && connect.edit('edit_move', { entryIds, toIndex })
  }
  dropTarget(list, {
    size: () => picks.songs.length,
    lands: (what, gap) => {
      if (!what.entryIds) return true
      const cur = placesOf(what.entryIds)
      return cur.length > 0 && landing(cur, gap) !== null
    },
    async drop(what, gap) {
      if (what.entryIds) return moveIds(what.entryIds, gap)
      try {
        const music = what.artistId ? { artistId: what.artistId } : { songIds: typeof what.songIds === 'function' ? await what.songIds() : what.songIds }
        const pos = gap === 0 ? { at: 'start' } : gap < entries.length && entries[gap - 1] ? { afterEntryId: entries[gap - 1].entryId } : { at: 'end' }
        await connect.edit('edit_insert', { ...pos, ...music })
      } catch (e) {
        connect.problem(e)
      }
    },
  })
  const menuFor = (el, song) => () => {
    const places = picks.meant(el)
    const targetIds = entryIdsOf(places)
    const playTargetId = entries[el.span?.[0] ?? places[0]]?.entryId
    const now = connect.currentIndex
    const moveTargetIds = entryIdsOf(places.filter((i) => i !== now)) // the song that plays stays where it is
    return [
      { label: 'Play', icon: 'play', act: () => {
        const idx = playTargetId ? entries.findIndex((e) => e.entryId === playTargetId) : -1
        if (idx >= 0) return connect.jump(idx)
      } },
      { label: 'Play Next', act: () => {
        const playingId = entries[connect.currentIndex]?.entryId
        const ids = moveTargetIds.filter((eid) => eid !== playingId)
        return ids.length ? moveIds(ids, connect.currentIndex + 1) : false
      } },
      'line',
      { label: 'Show Album', act: () => app.go('/album/' + song.albumId) },
      song.artists?.[0] && { label: 'Show Artist', act: () => app.go('/artist/' + song.artists[0].id) },
      'line',
      { label: 'Remove from Queue', act: () => removeIds(targetIds) },
    ]
  }
  return {
    picks,
    /** el can be dragged. end: the gap after it; a heading has only the one before it. */
    entry(el, title, start, end) {
      el.place = { start, end }
      el.append(grip())
      return dragSource(el, () => {
        const indices = picks.meant(el)
        const own = indices.length === el.span[1] - el.span[0]
        return { title: own ? title : count(indices.length, 'song'), indices, entryIds: entryIdsOf(indices), songIds: picks.ids(indices), from: own ? el : picks.entry(indices[0]) }
      })
    },
    song(s, i, options) {
      let el = null
      el = songRow(s, { ...options, picks, at: i, data: { item: i }, play: () => connect.jump(i), items: () => menuFor(el, s)() })
      return this.entry(el, s.title, i, i + 1)
    },
    menuFor,
    /** draw shows the songs of q. */
    redraw(q, draw) {
      entries = q?.entries || []
      const songs = entries.map((e) => e.songId)
      if ((q?.id ?? null) !== id) {
        picks.clear()
        picks.songs = songs
        id = q?.id ?? null
        next = null
        draw()
        return picks.reach()
      }
      picks.redraw(songs, draw)
      const el = next !== null && picks.entry(Math.min(next, songs.length - 1))
      if (el) picks.pick(el)
      next = null
    },
    sync(q) {
      entries = q?.entries || []
      picks.songs = entries.map((e) => e.songId)
    },
  }
}

export function queueColumn() {
  const { connect } = app
  const list = h('div.queuelist')
  const facts = h('p.dim')
  const el = h('aside.queue', { 'aria-label': 'Queue' }, h('header', h('h2', 'Queue'), facts, h('span.grow'), queuesButton()), list)
  const rows = queueRows(list)
  let drawn = ''
  let all = false

  // The same song after an edit: by its id, and which one of several it is.
  const keysOf = (entries) => {
    const count = new Map()
    return entries.map((el) => {
      const id = el.dataset.song || 'album ' + el.dataset.block
      count.set(id, (count.get(id) || 0) + 1)
      return id + ' ' + count.get(id)
    })
  }

  const draw = (q) => {
    const { songs } = connect
    const qEntries = q.entries || []
    const first = all ? 0 : Math.max(0, (q.playback?.index ?? 0) - 50)
    const item = (i, inBlock) => {
      const s = songs.get(qEntries[i].songId)
      if (!s) return h('div.row.song.missing', { data: { item: i } }, h('span.words', h('span.title', 'This song is gone')))
      return rows.song(s, i, { ...(inBlock && { number: s.track }), sub: inBlock ? null : s.artistName })
    }
    const parts = blocks(qEntries).filter((b) => b.start + b.count > first && (all || b.start < first + SHOWN))
    fill(list, parts.map((b) => {
      if (b.count === 1) return item(b.start)
      const indices = range(b.start, b.count)
      const s = songs.get(qEntries[b.start].songId)
      if (!s) return indices.map((i) => item(i))
      const known = indices.map((i) => songs.get(qEntries[i].songId))
      const heads = discHeads(known)
      const items = () => rows.menuFor(head, { ...s, artists: s.albumArtists })()
      // A click selects the album; on touch, where nothing is selected, it shows its page.
      const head = menuOf(h('div.blockhead', { data: { block: s.albumId }, onclick: (e) => touch.matches && !e.target.closest('button') && app.go('/album/' + s.albumId),
        ondblclick: (e) => e.target.closest('button') || connect.jump(b.start) }, cover(s.cover, 192),
        h('span.words', h('span.title', s.albumName), h('span.sub', join(s.albumArtistName, yearOf(s), length(lengthOf(known))))), moreButton(items)), items)
      rows.picks.add(head, b.start, b.start + b.count, () => connect.jump(b.start))
      return h('section.block', rows.entry(head, s.albumName, b.start), indices.map((i, k) => [heads.get(k), item(i, true)]))
    }), !all && (first > 0 || qEntries.length > first + SHOWN) && h('button.pill', { onclick: () => showAll(q) }, `Show All ${count(qEntries.length, 'Song')}`))
  }

  /** Draws all of a long queue; the last song that was there stays where it is. */
  const showAll = async (q) => {
    const last = rows.picks.entries.at(-1)
    const was = last?.offsetTop
    all = true
    drawn = q.id + ' '
    await update()
    const now = last && rows.picks.entry(last.span[0])
    if (now) list.scrollTop += now.offsetTop - was
  }

  const update = async () => {
    const q = queue()
    if (!el.isConnected) return
    const qEntries = q?.entries || []
    if (!qEntries.length) {
      drawn = ''
      facts.textContent = ''
      return rows.redraw(q, () => fill(list, empty('queue', 'Nothing Queued', 'Play an album, or add songs from any menu.')))
    }
    const key = q.id + ' ' + qEntries.map((e) => e.entryId).join() // an edit changes the entries, a step does not
    if (key !== drawn) {
      const fresh = !drawn.startsWith(q.id + ' ')
      if (fresh) all = false
      drawn = key
      await connect.need(qEntries.filter((e) => e.albumId).map((e) => e.songId)).catch(() => {})
      if (drawn !== key) return // another queue came meanwhile
      const top = list.scrollTop
      const entries = () => [...list.querySelectorAll('.song, .blockhead')]
      const change = () => {
        rows.redraw(q, () => draw(q))
        list.scrollTop = top
      }
      if (fresh) change()
      else glide(entries, change, { keys: keysOf, fresh: true })
      const known = qEntries.map((e) => connect.songs.get(e.songId)?.durationMs || 0).reduce((a, b) => a + b, 0)
      facts.textContent = join(count(qEntries.length, 'song'), length(known))
      paint(list)
      if (fresh) list.querySelector('.row.now')?.scrollIntoView({ block: 'center' })
    } else paint(list)
  }
  return { el, update }
}

// ---- Now Playing ----

/** The part of the queue that plays: the whole queue of a playlist, the album's songs that stand together, or the single
    songs between two albums. */
function playingRun(q, at) {
  const qEntries = q.entries || []
  if (q.playlistId) return { start: 0, count: qEntries.length, name: q.name }
  const all = blocks(qEntries)
  let k = all.findIndex((b) => at < b.start + b.count)
  if (all[k].count > 1) return { ...all[k], album: true }
  let to = k
  while (all[k - 1]?.count === 1) k--
  while (all[to + 1]?.count === 1) to++
  return { start: all[k].start, count: all[to].start - all[k].start + 1, name: 'Up Next' }
}

export function nowPlaying() {
  const { connect } = app
  const buttons = transport(56)
  const seek = seekBar()
  const lost = h('span.lost')
  seek.el.lastChild.before(lost)
  const pic = h('button.art', { title: 'Close Now Playing (Esc)', 'aria-label': 'Close Now Playing', onclick: () => app.back() })
  const words = h('div.words')
  const head = h('header')
  const list = h('div.songs')
  const rows = queueRows(list)
  const el = h('div.playing', h('div.both', pic, h('div.stage', words, seek.el, buttons.el), h('div.right', head, list)))
  let shown = ''
  let drawn = ''
  let row = null // the playing song's
  let last = '' // the queue and the song when the list was drawn
  // A list that scrolls fades at the ends where it goes on.
  const fade = () => {
    const below = list.scrollHeight - list.clientHeight - list.scrollTop
    list.classList.toggle('scrolls', list.scrollHeight > list.clientHeight + 1)
    list.style.setProperty('--before', Math.min(list.scrollTop, 40) + 'px')
    list.style.setProperty('--after', Math.min(below, 40) + 'px')
  }
  list.addEventListener('scroll', fade, { passive: true })
  new ResizeObserver(fade).observe(list)
  const inSight = (x) => {
    const [a, b] = [x.getBoundingClientRect(), list.getBoundingClientRect()]
    return a.bottom > b.top && a.top < b.bottom && { whole: a.top >= b.top && a.bottom <= b.bottom }
  }
  const update = async () => {
    const now = connect.now
    const q = queue()
    for (const part of [buttons, seek]) part.update()
    lost.textContent = lostDevice() ? `${connect.player.deviceName} is offline` : ''
    const qEntries = q?.entries || []
    if (!now || !qEntries.length) {
      if (shown === 'none') return
      shown = drawn = 'none'
      pic.shows = words.shows = null
      fill(pic, cover(null, 0, 'large'))
      fill(words, h('h1', 'Nothing Queued'), h('p', 'Play something and it shows up here.'))
      fill(head)
      return rows.redraw(q, () => fill(list))
    }
    const at = connect.currentIndex
    const key = [q.id, now.songId, at, qEntries.map((e) => e.entryId).join()].join(' ')
    if (shown === key) return
    shown = key
    // At once, before anything is read: the cover of the bar travels to this one.
    const picture = now.cover?.id || 'none'
    if (pic.shows !== picture) {
      const next = cover(now.cover, 1440, 'large')
      const old = pic.shows && pic.lastElementChild
      if (old) { // the new cover fades in over the old one, at the same place
        old.classList.add('leaves')
        pic.append(next)
        const fades = fadeIn(next, 300)
        if (fades.finished) fades.finished.then(() => old.remove(), () => old.remove())
        else old.remove()
      } else fill(pic, next)
    }
    pic.shows = picture
    const run = playingRun(q, Math.min(at, qEntries.length - 1))
    const from = Math.max(run.start, at - 50)
    const indices = range(from, Math.min(run.start + run.count - from, SHOWN))
    await connect.need(indices.map((i) => qEntries[i]).filter((e) => e?.albumId).map((e) => e.songId)).catch(() => {})
    if (shown !== key) return
    if (words.shows && words.shows !== now.songId) fadeIn(words)
    words.shows = now.songId
    // Album and stars stand here when the list beside the cover does not say them: with a playlist, and in a narrow window.
    fill(words, h('h1', now.title), h('div', { class: run.album ? 'credit said' : 'credit' }, now.artistId ? h('a.artist', { href: '#/artist/' + now.artistId }, now.artistName) : h('span.artist', now.artistName),
      h('a.from', { href: '#/album/' + now.albumId }, now.albumName), stars({ id: now.albumId, userRating: now.albumRating }, 20)))
    const group = [q.id, run.start, run.count, from, qEntries.slice(run.start, run.start + run.count).map((e) => e.entryId).join()].join(' ')
    const fresh = group !== drawn
    if (fresh) {
      drawn = group
      const songs = indices.map((i) => connect.songs.get(qEntries[i].songId))
      const heads = run.album ? discHeads(songs) : new Map()
      fill(head, h('div', h('h2', run.album ? h('a', { href: '#/album/' + now.albumId }, now.albumName) : run.name),
        h('p.dim', join(run.album && now.year, count(run.count, 'song'), songs.length === run.count && length(lengthOf(songs))))))
      const top = list.scrollTop
      rows.redraw(q, () => fill(list, songs.map((s, k) => s && [heads.get(k), rows.song(s, indices[k], { ...(run.album && { number: s.track }),
        sub: run.album ? s.artistName !== s.albumArtistName && s.artistName : s.artistName })])))
      list.scrollTop = top
    } else rows.sync(q)
    const edited = last === q.id + now.songId // the list stays where it is then
    last = q.id + now.songId
    head.querySelector('.stars')?.remove()
    if (run.album) head.append(stars({ id: now.albumId, userRating: now.albumRating }, 20))
    paint(list)
    fade()
    const before = row?.isConnected && !fresh && inSight(row)
    row = list.querySelector('.now')
    if (row && ((fresh && !edited) || (before && !inSight(row)?.whole))) list.scrollTop += row.getBoundingClientRect().top - list.getBoundingClientRect().top - list.clientHeight / 3
  }
  return { el, update, tick: seek.update, clear: () => rows.picks.clear() }
}
