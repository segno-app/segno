// Parts the pages share: covers with their marks, song rows, stars, menus, messages. The playing mark (design guide,
// section 5) is decided in one place, `mark`, and painted by `paint` onto whatever carries data-album, data-song,
// data-artist, data-playlist or data-item.

import { h, fill, icon, kindIcon, join, count, touch, songLength, place, yearOf } from './util.js'
import { dragSource } from './drag.js'

export const app = {} // set by main.js: api, connect, go (route), me

// ---- Menus ----

let open = null

export function closeMenu() {
  open?.remove()
  open = null
}

/** Opens a menu at an element or at {x, y}. Items: {label, icon, sub, checked, off, act}, 'line', {title, sub} or an element. */
export function menu(at, items, className = '') {
  const again = open?.anchor === at && at instanceof Element
  closeMenu()
  if (again) return
  const el = h('div.menu', { class: 'menu ' + className, popover: 'auto', role: 'menu' }, items.filter(Boolean).map((it) => {
    if (it === 'line') return h('hr')
    if (it instanceof Node) return it
    if (it.title) return h('h3', it.title, it.sub && h('small', it.sub))
    return h('button', { role: it.checked === undefined ? 'menuitem' : 'menuitemradio', disabled: it.off, title: it.tip,
      'aria-checked': it.checked === undefined ? null : String(it.checked), onclick: () => { closeMenu(); it.act() } },
      it.icon && icon(it.icon, 18), h('span', h('b', it.label), it.sub && h('small', it.sub)), it.checked && icon('check', 16))
  }))
  el.anchor = at
  el.addEventListener('toggle', (e) => {
    if (e.newState === 'closed' && open === el) setTimeout(() => open === el && !el.matches(':popover-open') && closeMenu()) // after the click that closed it
  })
  el.addEventListener('keydown', (e) => {
    const all = [...el.querySelectorAll('button:not(:disabled), input')]
    const step = { ArrowDown: 1, ArrowUp: -1 }[e.key]
    if (!step || e.target.type === 'range') return
    e.preventDefault()
    all.at((all.indexOf(document.activeElement) + step) % all.length)?.focus()
  })
  document.body.append(el)
  open = el
  el.showPopover()
  const box = at instanceof Element ? at.getBoundingClientRect() : { left: at.x, right: at.x, top: at.y, bottom: at.y }
  const { offsetWidth: w, offsetHeight: tall } = el
  const left = at instanceof Element && box.left + w > innerWidth - 8 ? box.right - w : box.left
  const top = box.bottom + 6 + tall > innerHeight - 8 ? box.top - tall - 6 : box.bottom + 6
  el.style.left = Math.max(8, Math.min(left, innerWidth - w - 8)) + 'px'
  el.style.top = Math.max(8, top) + 'px'
  el.querySelector('button:not(:disabled), input')?.focus({ preventScroll: true, focusVisible: false })
  return el
}

/** The browser closes a popover when a finger is lifted beside it, also when its long press opened it: that one opens again. */
function staysOpen(el, finger) {
  const lifted = (e) => {
    if (e.pointerId !== finger) return
    for (const type of ['pointerup', 'pointercancel']) removeEventListener(type, lifted, true)
    if (open === el && !el.matches(':popover-open')) el.showPopover()
  }
  for (const type of ['pointerup', 'pointercancel']) addEventListener(type, lifted, true)
}

/** Gives el the menu that items() answers, on a right click, a long press and the menu key. */
export function menuOf(el, items) {
  el.addEventListener('contextmenu', (e) => {
    e.preventDefault()
    e.stopPropagation()
    if (e.target.closest('.grip')) return
    const box = el.getBoundingClientRect()
    const opened = menu(e.clientX || e.clientY ? { x: e.clientX, y: e.clientY } : { x: box.left + 20, y: box.top + 20 }, items())
    if (e.pointerType === 'touch') staysOpen(opened, e.pointerId)
  })
  return el
}

export const moreButton = (items, label = 'More') =>
  h('button.flat.more', { 'aria-label': label, title: label, onclick: (e) => { e.stopPropagation(); menu(e.currentTarget, items()) } }, icon('more'))

const ratingItem = (album) => h('div.menustars', stars(album, 20))

// ---- Playing an album ----

/** The album is the live queue's current one. */
const isLive = (id) => app.connect.now?.albumId === id && !app.connect.live?.queue?.finished
/** Where Play goes on in an unfinished album. */
const resumeAt = (a) => (a.progress === 'unfinished' && a.resume ? { index: a.resume.index, positionMs: a.resume.positionMs } : null)
/** What Play does with an album. track: the number of the song it was left at, where it is known. */
export const playWord = (a, track) => (isLive(a.id) ? (app.connect.playing ? 'Pause' : 'Resume') : resumeAt(a) ? `Resume Song ${track ?? a.resume.index + 1}` : 'Play')
/** Plays an album, goes on where it was left, or pauses it. */
export const playAlbum = (a) => (isLive(a.id) ? app.connect.toggle() : app.connect.load({ albumId: a.id, ...resumeAt(a) }))

/** ▶ on a cover: resumes an unfinished album, which its ring says, and does nothing while the album plays. */
function playOver(a, className) {
  const b = h('button', { class: className, onclick: () => (isLive(a.id) && app.connect.playing) || playAlbum(a) }, icon('play'), resumeAt(a) && ring(Math.min(Math.max(heard(a), 5), 95)))
  const name = () => {
    const word = isLive(a.id) && app.connect.playing ? 'Playing' : playWord(a)
    b.title = word
    b.setAttribute('aria-label', `${word}: ${a.name}`)
  }
  for (const type of ['pointerenter', 'focus']) b.addEventListener(type, name)
  name()
  return b
}

/** The menu any music has. what: how to load it; queue: how to add it; first: the entries in place of Play; more: further
    entries. What leads to the page that is open is left out. */
export function musicMenu({ what, songIds, artistId, album, song, first, more = [] }) {
  const { connect } = app
  const add = async (op, said) => (await connect.edit(op, songIds ? { songIds: await songIds() } : { artistId })) && say(said)
  return [
    ...(first || [{ label: 'Play', icon: 'play', act: () => connect.load(what) }]),
    ...more,
    { label: 'Play Next', act: () => add('playNext', 'Plays next.') },
    { label: 'Add to Queue', act: () => add('append', 'Added to the queue.') },
    album && !song && 'line',
    album && !song && ratingItem(album),
    'line',
    song && goTo('Show Album', '/album/' + song.albumId),
    (song || album)?.artists?.[0] && goTo('Show Artist', '/artist/' + (song || album).artists[0].id),
  ].filter((x, i, all) => x && !(x === 'line' && !all.slice(i + 1).some((y) => y && y !== 'line')))
}

const isLiveList = (id) => app.connect.live?.queue?.playlistId === id && !!app.connect.now && !app.connect.live.queue.finished
/** What Play does with a playlist. */
export const listWord = (p) => (isLiveList(p.id) ? (app.connect.playing ? 'Pause' : 'Resume') : 'Play')
export const playList = (p) => (isLiveList(p.id) ? app.connect.toggle() : app.connect.load({ playlistId: p.id }))

const goTo = (label, path) => location.hash !== '#' + path && { label, act: () => app.go(path) }

export const albumSongs = async (id) => (await app.api.get(`/albums/${id}?include=songs&fields=songs`)).songs.map((s) => s.id)

const shuffled = (list) => {
  const a = [...list]
  for (let i = a.length - 1; i > 0; i--) {
    const j = Math.floor(Math.random() * (i + 1));
    [a[i], a[j]] = [a[j], a[i]]
  }
  return a
}
export const playShuffled = async (ids, name) => app.connect.load({ songIds: shuffled(await ids), name })

/** The ways to play an album or a playlist: what Play does, and from the start when that is something else. */
const plays = (word, act, what) => [{ label: word, icon: word === 'Pause' ? 'pause' : 'play', act },
  word !== 'Play' && { label: 'Play from Start', act: () => app.connect.load(what) }]
export const albumMenu = (a) => musicMenu({ songIds: () => albumSongs(a.id), album: a, first: plays(playWord(a), () => playAlbum(a), { albumId: a.id }),
  more: [{ label: 'Shuffle', icon: 'shuffle', act: () => playShuffled(albumSongs(a.id), a.name) }] })
export const artistMenu = (a) => [
  ...musicMenu({ what: { artistId: a.id, order: 'discography' }, artistId: a.id, more: [
    { label: 'Shuffle', icon: 'shuffle', act: () => app.connect.load({ artistId: a.id, order: 'discography', shuffle: true }) },
    a.releaseCount > 1 && { label: 'Play Newest', act: () => app.connect.load({ artistId: a.id, order: 'newest' }) },
    a.releaseCount > 1 && { label: 'Play Best Rated', act: () => app.connect.load({ artistId: a.id, order: 'best' }) }] })]
const playlistSongs = async (id) => (await app.api.get('/playlists/' + id)).playlist.songIds
export const playlistMenu = (p) => {
  const ids = () => playlistSongs(p.id)
  return [...(p.songCount ? musicMenu({ songIds: ids, first: plays(listWord(p), () => playList(p), { playlistId: p.id }), more: [
    { label: 'Shuffle', icon: 'shuffle', act: () => playShuffled(ids(), p.name) }] }) : []),
    !p.readOnly && p.songCount > 0 && 'line', !p.readOnly && { label: 'Delete Playlist…', act: () => deletePlaylist(p) }]
}

/** Asks, then deletes one of the user's own playlists. One that is gone already counts as deleted. */
function deletePlaylist(p) {
  const box = h('dialog.box', h('form', { method: 'dialog', onsubmit: async (e) => {
    e.preventDefault()
    box.close()
    try {
      const { playlist } = await app.api.get('/playlists/' + p.id)
      await app.api.delete('/playlists/' + p.id, { 'If-Match': `"${playlist.version}"` })
    } catch (err) {
      if (err.status !== 404) return say('The playlist wasn’t deleted.')
    }
    app.gone('#/playlist/' + p.id)
  } }, h('h2', `Delete “${p.name}”?`), h('p.dim', 'The playlist disappears on all your devices. Its songs stay in the library.'),
    h('footer', h('button.pill', { type: 'button', autofocus: true, onclick: () => box.close() }, 'Cancel'), h('button.pill.danger', 'Delete'))))
  box.addEventListener('close', () => box.remove())
  document.body.append(box)
  box.showModal()
}

// ---- Long lists ----

// A long list holds an empty box for each entry, as large as the entry (player.css), and draws the entry when it comes
// near the window. So thousands of albums cost no more than those one scrolls past.
const NEAR = 800
const RESTS = 80 // ms an entry is near before it is drawn
const FLIES = 5 // px per ms: at this speed nothing is drawn, so that no cover is asked for that only flies past
let nearby
const drawLate = (els) => {
  for (const box of els) {
    near.delete(box)
    nearby.unobserve(box)
    const el = box.make()
    el.box = box
    box.replaceWith(el)
    nearby.observe(el)
  }
  if (els.length) paint(app.view)
}
/** Ends the requests of covers in el that are not here yet, so that they do not hold up those one looks at. */
export function dropWaiting(el) {
  const waiting = [...el.querySelectorAll('img')].filter((x) => !x.complete)
  for (const x of waiting) x.removeAttribute('src')
  return waiting.length > 0
}
const putBack = (el) => {
  if (!dropWaiting(el)) return
  nearby.unobserve(el)
  el.replaceWith(el.box)
  nearby.observe(el.box)
}
const near = new Map() // boxes near the window, and since when
let flush
let last = { at: 0, top: 0 }
const drawNear = () => {
  const now = performance.now()
  const { scrollTop: top } = app.view
  const speed = Math.abs(top - last.top) / (now - last.at)
  last = { at: now, top }
  if (speed > FLIES) {
    flush = setTimeout(drawNear, RESTS / 2)
    return
  }
  const ready = [...near].filter(([, since]) => now - since >= RESTS).map(([el]) => el)
  for (const el of ready) near.delete(el)
  drawLate(ready.filter((el) => el.isConnected))
  flush = near.size ? setTimeout(drawNear, RESTS / 2) : 0
}
const watch = (seen) => {
  for (const { target: el, isIntersecting } of seen) {
    if (!el.make) {
      if (!isIntersecting && el.isConnected) putBack(el)
    } else if (isIntersecting) near.set(el, performance.now())
    else near.delete(el)
  }
  if (near.size && !flush) {
    last = { at: performance.now(), top: app.view.scrollTop }
    flush = setTimeout(drawNear, RESTS)
  }
}

/** items as entries of a long list. shape: the class that gives an entry's height: tall (a cover with words), line, song. */
export const late = (items, make, shape) => items.map((x, i) => {
  nearby ||= new IntersectionObserver(watch, { root: app.view, rootMargin: `${NEAR}px 0px` })
  const el = h('div.late', { class: 'late ' + shape })
  el.make = () => make(x, i)
  nearby.observe(el)
  return el
})

/** Draws at once what is in the window now, so that a page never shows an empty box first. */
export function drawInSight() {
  const { top, bottom } = app.view.getBoundingClientRect()
  drawLate([...app.view.querySelectorAll('.late')].filter((el) => {
    const box = el.getBoundingClientRect()
    return box.bottom > top - 100 && box.top < bottom + 100
  }))
}

// ---- Covers ----

const seen = new Set() // covers that were on a page at 472

/** A cover picture; size: the one Segno is asked for (design guide, section 4). A larger one shows the one of 472 until it
    is there, if a page had that. */
export function cover(c, size, className = '', sign = 'note') {
  const el = h('span.cover', { class: 'cover ' + className })
  el.append(icon(sign, '40%'))
  if (c) {
    if (size > 472 && seen.has(c.id)) {
      el.classList.add('loaded')
      el.append(h('img', { alt: '', draggable: false, src: app.api.cover(c, 472) }))
    }
    const img = h('img', { alt: '', decoding: 'async', loading: 'lazy', draggable: false, src: app.api.cover(c, size) })
    img.addEventListener('load', () => {
      el.classList.add('loaded')
      if (size === 472) seen.add(c.id)
    })
    img.addEventListener('error', () => img.remove())
    if (img.complete && img.naturalWidth) el.classList.add('loaded')
    if (c.generated) el.classList.add('generated')
    el.append(img)
  }
  return el
}

/** The ring of an unfinished album; player.css gives its size and line. */
const ring = (part) => h('span.ring', { 'aria-hidden': 'true', style: { '--part': part + '%' } })

/** How much of an unfinished album was heard, in percent. */
function heard(a) {
  if (!resumeAt(a) || !a.songCount) return 0
  return Math.min(((a.resume.index + a.resume.positionMs / (a.resume.songDurationMs || 1)) / a.songCount) * 100, 99)
}

/** A cover with its marks: rating, playing, unfinished, and ▶ with its ring for an album. It alone decides which of them
    show; their sizes follow the cover's side (player.css). names: shown by the shelf's heading (`naming`). */
function markedCover(x, href, { album = false, rating = false, names = '' } = {}) {
  const part = album ? Math.round(heard(x)) : 0
  const link = h('a.tilecover', { href, 'aria-label': join(x.name, album && x.artistName, part >= 10 && `Unfinished, ${part} %`), data: names ? { names } : {} },
    cover(x.cover, 472, '', album ? 'note' : 'artists'), rating && x.userRating > 0 && h('span.badge', { 'aria-label': `Rated ${x.userRating}` }, x.userRating),
    h('span.mark'), part >= 10 && h('span.mark.unfinished', ring(part)))
  // The page's own picture is read ahead when the pointer rests here.
  let rests
  link.addEventListener('pointerenter', () => { rests = setTimeout(() => { if (x.cover) new Image().src = app.api.cover(x.cover, 960) }, 80) })
  link.addEventListener('pointerleave', () => clearTimeout(rests))
  return [link, album && playOver(x, 'playcover')]
}

// What they are when they are dragged.
export const albumLoad = (a) => () => ({ title: a.name, songIds: () => albumSongs(a.id) })
export const artistLoad = (a) => () => ({ title: a.name, artistId: a.id })
export const listLoad = (p) => () => ({ title: p.name, songIds: () => playlistSongs(p.id) })

/** An album as a cover, with its title and artist under it when names is set. */
export const tile = (a, { names = false, rating = true } = {}) => menuOf(dragSource(h('div.tile', { data: { album: a.id } },
  markedCover(a, '#/album/' + a.id, { album: true, rating, names: names ? '' : join(a.name, a.artistName) }),
  names && h('div.names', h('a.title', { href: '#/album/' + a.id }, a.name), h('span', a.artistName))), albumLoad(a)), () => albumMenu(a))

export const artistTile = (a) => menuOf(dragSource(h('div.tile.artist', { data: { artist: a.id } }, markedCover(a, '#/artist/' + a.id),
  h('div.names', h('a.title', { href: '#/artist/' + a.id }, a.name))), artistLoad(a)), () => artistMenu(a))

// ---- Rows ----

/** A row with a cover: albums of a discography, playlists, artists, search results. over: the button on the cover, else ▶. */
export function row({ data, href, pic, title, sub, end, lead, play, over, items, person, load }) {
  const el = h('div.row', { data, ondblclick: (e) => e.target.closest('button') || play?.() },
    lead !== undefined && h('span.lead', lead),
    over ? h('span.rowcover', pic, over) : play ? h('button.rowcover', { 'aria-label': 'Play ' + title, onclick: play }, pic, h('span.over', icon('play'))) : pic,
    h('a.words', { href }, h('span.title', h('span.glyph'), title), sub && h('span.sub', sub)),
    end && h('span.end', end), items && moreButton(items))
  if (person) el.classList.add('person')
  if (load) dragSource(el, load)
  return items ? menuOf(el, items) : el
}

export const albumRow = (a, sub, end) => row({ data: { album: a.id }, href: '#/album/' + a.id, pic: cover(a.cover, 192), title: a.name,
  sub: sub ?? join(a.artistName, yearOf(a)), end,
  play: () => playAlbum(a), over: playOver(a, 'over'), items: () => albumMenu(a), load: albumLoad(a) })
export const artistRow = (a, sub = `${a.albumCount} ${a.albumCount === 1 ? 'album' : 'albums'}`) => row({ data: { artist: a.id }, href: '#/artist/' + a.id, pic: cover(a.cover, 192, '', 'artists'), title: a.name, person: true,
  sub, play: () => app.connect.load({ artistId: a.id, order: 'discography' }), items: () => artistMenu(a), load: artistLoad(a) })

/** A song of an album (number in front) or of a mixed list (cover in front). left: where an unfinished album was left in
    it, in ms. Outside the queue its length says where it stopped (`paint`). picks: the list's selection, in which the song
    has the place at. */
export function songRow(s, { number, play, sub, data = {}, items, wide, left, picks, at }) {
  const act = () => play()
  const lead = number !== undefined
    ? h('button.number', { 'aria-label': 'Play ' + s.title, onclick: act }, h('span.n', number ?? '–'), h('span.glyph'), h('span.over', icon('play', 13)))
    : h('button.rowcover', { 'aria-label': 'Play ' + s.title, onclick: act }, cover(s.cover, 192), h('span.over', icon('play')))
  const el = h('div.row.song', { data: { song: s.id, ...data }, ondblclick: (e) => e.target.closest('button, a') || act(),
    onclick: (e) => touch.matches && !e.target.closest('button, a') && act() }, lead,
    h('span.words', h('span.title', number === undefined && h('span.glyph'), s.title), sub && h('span.sub', sub)),
    wide && h('a.album', { href: '#/album/' + s.albumId }, s.albumName),
    h('span.end', { data: data.item === undefined ? { ms: s.durationMs, ...(left && { left, of: s.albumId }) } : {} }, songLength(s.durationMs)), items && moreButton(items))
  picks.add(el, at, at + 1, act)
  if (data.item === undefined) {
    dragSource(el, () => {
      const places = picks.meant(el)
      return { title: places.length > 1 ? count(places.length, 'song') : s.title, songIds: picks.ids(places), from: picks.entry(places[0]) }
    })
  }
  return items ? menuOf(el, items) : el
}

export const songMenu = (s, what) => musicMenu({ what: what || { songIds: [s.id], name: s.title }, songIds: async () => [s.id], song: s })

// ---- The playing mark ----

/** What the live queue plays: {icon, words, here, quiet} or null when nothing is live. */
export function mark() {
  const { connect } = app
  const q = connect.live?.queue
  const now = connect.now
  if (!now || (!connect.here && (q?.finished || q?.state === 'stopped'))) return null
  const p = connect.player
  if (connect.here || !p || p.deviceId === connect.deviceId) {
    return { icon: connect.playing ? 'loud' : 'quiet', words: connect.playing ? 'Playing' : 'Paused', here: true }
  }
  const on = p.deviceName
  return { icon: kindIcon(p.kind), here: false,
    words: !p.online ? `Paused, ${on} is offline` : connect.playing ? `Playing on ${on}` : `Paused on ${on}` }
}

/** Paints the playing mark onto everything below root that shows the playing song, album, artist, playlist or queue item. */
export function paint(root = document) {
  const m = mark()
  const { connect } = app
  const now = m && connect.now
  const playlist = m && (connect.here ? connect.queue : connect.live.queue)?.playlistId
  const wanted = { album: now?.albumId, song: now?.songId, artist: now?.artistId, playlist }
  const set = (el, on) => {
    const key = on ? m.icon + m.words : ''
    if ((el.markKey || '') === key) return
    el.markKey = key
    el.classList.toggle('now', !!on)
    for (const g of el.querySelectorAll(':scope > .number .glyph, :scope > .words .glyph, :scope > a > .mark:not(.unfinished), :scope > .glyph')) {
      g.classList.toggle('elsewhere', !!on && !m.here)
      fill(g, on && [icon(m.icon, g.classList.contains('mark') ? '62%' : 15), h('span.sr', m.words + ' ')])
      g.title = on ? m.words : ''
    }
  }
  for (const [kind, id] of Object.entries(wanted)) {
    for (const el of root.querySelectorAll(`[data-${kind}]`)) set(el, !!id && el.dataset[kind] === id)
  }
  // The song that stopped: "0:40 of 2:38".
  const paused = now && !connect.playing
  for (const el of root.querySelectorAll('.song > [data-ms]')) {
    const s = el.parentNode.dataset.song
    const at = paused && s === now.songId ? connect.positionMs : el.dataset.left && !isLive(el.dataset.of) ? Number(el.dataset.left) : null
    const text = at === null ? songLength(el.dataset.ms) : `${place(at)} of ${songLength(el.dataset.ms)}`
    if (el.textContent !== text) el.textContent = text
    el.classList.toggle('stopped', at !== null)
  }
  for (const el of root.querySelectorAll('[data-item]')) set(el, !!m && Number(el.dataset.item) === connect.currentIndex)
}

// ---- Stars ----

/** The five stars of an album; a click on the rating it has clears it. */
export function stars(album, size = 22) {
  const el = h('div.stars', { role: 'group', 'aria-label': 'Rating', data: { stars: album.id } })
  const show = (n) => {
    for (const [i, b] of [...el.children].entries()) {
      b.classList.toggle('on', i < n)
      b.setAttribute('aria-pressed', String(i + 1 === n))
    }
  }
  const rate = async (n) => {
    const was = album.userRating
    album.userRating = n === was ? 0 : n
    show(album.userRating)
    try {
      await app.api.put(`/albums/${album.id}/rating`, { rating: album.userRating })
    } catch {
      album.userRating = was
      show(was)
      say('The rating wasn’t saved.')
    }
  }
  for (let i = 1; i <= 5; i++) {
    el.append(h('button', { 'aria-label': `${i} ${i === 1 ? 'star' : 'stars'}`, onclick: (e) => { e.stopPropagation(); rate(i) } }, icon('star', size)))
  }
  el.rated = (n) => { album.userRating = n; show(n) }
  show(album.userRating || 0)
  return el
}

// ---- Messages ----

let gone
/** A short message; action: {label, act}. */
export function say(text, action) {
  let el = document.querySelector('.say')
  if (!el) document.body.append((el = h('div.say', { role: 'status', popover: 'manual' })))
  fill(el, h('span', text), action && h('button', { onclick: () => { el.hidePopover(); action.act() } }, action.label))
  if (el.matches(':popover-open')) el.hidePopover() // again on top of what opened since
  el.showPopover()
  clearTimeout(gone)
  gone = setTimeout(() => el.matches(':popover-open') && el.hidePopover(), action ? 12000 : 4000)
}

/** A text that is cut with dots has all of it in a tooltip. */
export function tipCut(e) {
  const el = e.target.closest?.('.title, .sub, .names span, .naming, .factsbox dd')
  if (!el || el.dataset.cut === undefined && el.title) return
  if (el.scrollWidth > el.clientWidth + 1) {
    el.title = el.textContent
    el.dataset.cut = ''
  } else if (el.dataset.cut !== undefined) {
    el.removeAttribute('title')
    delete el.dataset.cut
  }
}

export const empty = (sign, title, text) => h('div.empty', icon(sign, 48), h('h2', title), text && h('p', text))

/** Shows the names of the covers in el that have none under them in out, while the pointer or the focus is on one. */
export function naming(el, out) {
  let wait
  const show = (text) => {
    clearTimeout(wait)
    wait = setTimeout(() => {
      if (text) out.textContent = text
      out.classList.toggle('shown', !!text)
    }, 150)
  }
  const of = (e) => e.target.closest('.tile')?.querySelector('[data-names]')?.dataset.names || ''
  el.addEventListener('pointerover', (e) => show(of(e)))
  el.addEventListener('pointerleave', () => show(''))
  el.addEventListener('focusin', (e) => show(of(e)))
  el.addEventListener('focusout', () => show(''))
  return el
}

/** A shelf: one line (or two) of covers with arrows. */
export function shelf(title, tiles, className = '') {
  const track = h('div.track', { class: 'track ' + className }, tiles)
  const go = (by) => track.scrollBy({ left: by * track.clientWidth, behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' })
  const back = h('button.round', { 'aria-label': 'Back', onclick: () => go(-1) }, icon('left', 18))
  const on = h('button.round', { 'aria-label': 'More', onclick: () => go(1) }, icon('right', 18))
  const ends = () => {
    back.disabled = track.scrollLeft < 4
    on.disabled = track.scrollLeft + track.clientWidth > track.scrollWidth - 4
  }
  track.addEventListener('scroll', ends, { passive: true })
  new ResizeObserver(ends).observe(track)
  const names = h('span.naming', { 'aria-hidden': 'true' })
  const el = naming(h('section.shelf', h('header', h('h2', title), names, h('span.arrows', back, on)), track), names)
  el.names = names
  return el
}

