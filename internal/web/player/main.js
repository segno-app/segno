// The player's frame: start, the pages behind the address (#/album/…), colour, keys, and what changes when Segno says so.

import { Api } from './api.js'
import { Connect } from './connect.js'
import { BrowserEngine } from './engine.js'
import { h, fill, icon, settings, touch } from './util.js'
import { app, menu, closeMenu, say, paint, drawInSight, dropWaiting, tipCut } from './parts.js'
import * as pages from './pages.js'
import { showColour } from './colour.js'
import { turn, glide, fadeIn } from './motion.js'
import { springs } from './drag.js'
import { playerBar, queueColumn, nowPlaying, queuesButton, djButton, tools } from './bar.js'

const me = document.querySelector('meta[name=segno]').dataset

/** The browser's name for the other devices: "Firefox on Linux". */
function browserName() {
  const ua = navigator.userAgent
  const browser = /Edg/.test(ua) ? 'Edge' : /OPR/.test(ua) ? 'Opera' : /Firefox|FxiOS/.test(ua) ? 'Firefox' : /Chrome|CriOS/.test(ua) ? 'Chrome' : /Safari/.test(ua) ? 'Safari' : 'Browser'
  const system = /Android/.test(ua) ? 'Android' : /iPhone/.test(ua) ? 'iPhone' : /iPad/.test(ua) ? 'iPad' : /Mac/.test(ua) ? 'Mac' : /Windows/.test(ua) ? 'Windows' : /Linux|X11/.test(ua) ? 'Linux' : ''
  return system ? `${browser} on ${system}` : browser
}

const api = new Api({
  device: { installId: me.install, name: browserName(), platform: 'web', app: 'segno-web', appName: 'Segno Web Player', appVersion: me.version, kind: 'web', player: 1 },
  onSignedOut: () => location.assign('/login?next=player'),
})
const engine = new BrowserEngine((id, options) => api.stream(id, options), () => api.get('/health').then(() => true, () => false))
engine.quality = settings.get('quality', 0)
const connect = new Connect({ api, engine, deviceId: me.device })
Object.assign(app, { api, connect, me })

// ---- One tab plays ----

// A browser is one device, so a second tab would push the first one off its connection and stop the music. It asks first.
const tabs = new BroadcastChannel('segno-player')
const otherTab = () => new Promise((answer) => {
  tabs.onmessage = (e) => e.data === 'here' && answer(true)
  tabs.postMessage('anyone?')
  setTimeout(() => answer(false), 250)
})
const elsewhere = () => {
  tabs.onmessage = null
  document.title = 'Segno'
  fill(document.body, h('div.center', icon('web', 48), h('h1', 'Segno is open in another tab'),
    h('button.pill.main', { onclick: () => { tabs.postMessage('leave'); setTimeout(() => location.reload(), 400) } }, 'Use This Tab')))
}

// ---- Pages ----

const ROUTES = { '': 'home', albums: 'albums', artists: 'artists', album: 'album', artist: 'artist', playlist: 'playlist', search: 'search' }
const kept = new Map() // what pages were made of, by address: a page visited before shows at once
const view = h('main.page', { tabIndex: -1 })
let shown = {} // {route, page, data, el, player}
let drawing = 0

app.go = (path) => { location.hash = '#' + path }
app.refresh = () => open(true)
app.view = view
view.addEventListener('touchmove', () => field.blur(), { passive: true }) // the keyboard covers half of the results
/** The page at route is deleted: it is left, and Back and Forward lead to Home instead. */
const deleted = new Set()
app.gone = (route) => {
  deleted.add(route)
  kept.clear()
  if (address().route === route) app.back()
  else open(true)
}

let pageTitle = 'Segno'
/** The song while music plays in this tab, else the page. */
const tabTitle = () => {
  const now = connect.here && connect.playing && connect.now
  const title = now ? `${now.title} · ${now.artistName}` : pageTitle
  if (document.title !== title) document.title = title
}

const address = () => {
  const [, name = '', ...rest] = location.hash.slice(1).split('/')
  let arg = rest.join('/')
  try {
    arg = decodeURIComponent(arg)
  } catch { /* typed by hand: it is taken as it stands */ }
  return { name, arg, route: location.hash || '#/' }
}
/** To the page before this one; to Home when the player was opened here. */
app.back = () => history.state?.first ? location.replace('#/') : history.back()
const places = new Map() // where each page was scrolled to
const placeKey = () => history.state?.at ?? location.hash

const PART = { album: 'album', artist: 'artist', playlist: 'playlist' }
/** The first of these in the page's sight. */
const inView = (what) => {
  const box = view.getBoundingClientRect()
  return [...view.querySelectorAll(what)].find((el) => { const b = el.getBoundingClientRect(); return b.width && b.top + b.height / 2 > box.top && b.top + b.height / 2 < box.bottom })
}
let cameFrom = null // the cover whose link was pressed
addEventListener('click', (e) => {
  const link = e.target.closest?.('a[href^="#/"]')
  const opens = link && link.getAttribute('href') !== location.hash && !(e.ctrlKey || e.metaKey || e.shiftKey || e.altKey)
  cameFrom = opens && (link.querySelector('.cover') || link.closest('.tile, .row')?.querySelector('.cover'))
}, { capture: true })

let opened = false // a page of this player came before
async function open(again = false) {
  const { name, arg, route } = address()
  if (deleted.has(route)) return location.replace('#/')
  const mine = ++drawing
  if (!again && shown.key) places.set(shown.key, view.scrollTop)
  if (!history.state?.at) history.replaceState({ at: Date.now() + Math.random().toString(36).slice(2), first: !opened }, '')
  opened = true
  nav(name, again)
  const from = cameFrom
  cameFrom = null
  if (name === 'playing') {
    if (shown.route === route) return
    const old = shown.key && (from || document.querySelector('.bar .cover'))
    const change = () => {
      const player = nowPlaying()
      shown = { route, player, key: placeKey() }
      document.body.classList.add('full')
      fill(view, player.el)
      showQueue()
      player.update()
      colour()
    }
    return old ? turn(change, { view, from: old, to: () => view.querySelector('.art .cover'), kind: 'full' }) : change()
  }
  const page = pages[ROUTES[name]] || pages.home
  const key = route + ' ' + (page.key?.() ?? '')
  let top = 0
  let reached = 0
  const put = (data) => {
    document.body.classList.remove('full')
    top = shown.kept === key ? view.scrollTop : again ? 0 : places.get(placeKey()) || 0
    const el = page.draw(data)
    dropWaiting(view)
    // The same page with other data: what was selected in it stays selected.
    if (shown.kept === key && el.picks && shown.el?.picks) el.picks.redraw(el.picks.songs, () => fill(view, el), shown.el.picks)
    else fill(view, el)
    shown = { route, page, data, el, key: placeKey(), arg, kept: key }
    showQueue()
    view.scrollTop = top
    reached = view.scrollTop
    drawInSight()
    pageTitle = (typeof page.title === 'function' ? page.title(data) : page.title) + ' · Segno'
    tabTitle()
    paint(view)
    el.live?.()
    colour()
  }
  /** Another page comes with a movement; the same one, other results and another order change at once. */
  const draw = (data) => {
    const was = shown
    if (!was.route || was.route === route || was.page === page && page === pages.search) return put(data)
    const own = (root) => root.querySelector('.detail .art > .cover')
    // Into a page from the cover that was pressed; back from its large cover, or from Now Playing's to the bar.
    const start = from || (was.player ? view.querySelector('.art .cover') : own(view))
    const back = was.player ? 'album' : address().name === 'album' ? '' : PART[was.route?.split('/')[1]]
    const id = was.route.split('/')[2]
    return turn(() => mine === drawing && put(data), { view, from: start, kind: was.player ? 'full' : '',
      to: () => (from ? own(view) : was.player ? document.querySelector('.bar .cover') : back && inView(`[data-${back}="${CSS.escape(id)}"] .cover`)) })
  }
  const before = kept.get(key)
  if (before && shown.kept !== key) await draw(before.data)
  let part // a long page shows its first part while it reads the rest
  try {
    if (page.first && !before && shown.kept !== key) {
      part = await page.first(arg)
      if (mine !== drawing) return
      await draw(part)
      if (mine !== drawing) return
    }
    const data = await page.load(arg)
    const text = JSON.stringify(data)
    kept.delete(key)
    kept.set(key, { data, text })
    if (kept.size > 40) kept.delete(kept.keys().next().value)
    if (mine !== drawing || (before?.text === text && shown.kept === key && !again)) return
    if (part && page.grow(view, part, data)) {
      shown.data = data
      if (view.scrollTop === reached) view.scrollTop = top // the first part may have been too short for it
      drawInSight()
    } else await draw(data)
  } catch (e) {
    if (mine !== drawing || before || part) return
    dropWaiting(view)
    document.body.classList.remove('full')
    shown = { route, failed: true, key: placeKey() }
    showQueue()
    colour()
    fill(view, h('div.empty', icon('note', 48), h('h2', e.status === 404 ? 'Not Found' : 'Segno Can’t Be Reached'),
      h('p', e.status === 404 ? 'It is no longer in the library.' : 'Try again in a moment.'), h('button.pill', { onclick: () => open(true) }, 'Try Again')))
  }
}

// Reads the page again once things have settled; several reasons at once are one read.
let later
const soon = () => {
  clearTimeout(later)
  later = setTimeout(() => (shown.page || shown.failed) && open(true), 700)
}

/** A page with a colour of its own shows Segno's when it has none. */
const colour = () => showColour(shown.page?.accent && (shown.page.accent(shown.data) || null))

// ---- The frame ----

const SECTIONS = [['', 'Home', 'home'], ['artists', 'Artists', 'artists'], ['albums', 'Albums', 'albums']]
const links = SECTIONS.map(([to, label, sign]) => h('a', { href: '#/' + to, data: { to } }, icon(sign, 18), h('span', label)))
const PART_OF = { album: 'albums', artist: 'artists', playlist: '' }
const nav = (name, again) => {
  for (const a of links) a.toggleAttribute('aria-current', a.dataset.to === (PART_OF[name] || name))
  if (name !== 'search' ? !again : document.activeElement !== field) field.value = address().name === 'search' ? address().arg : ''
}

const field = h('input', { type: 'search', placeholder: 'Search', 'aria-label': 'Search', autocomplete: 'off', spellcheck: false })
let typing
/** Without words the results go away, and the page before them is back. */
const leaveSearch = () => address().name === 'search' && app.back()
field.addEventListener('input', () => {
  clearTimeout(typing)
  typing = setTimeout(() => {
    if (!field.value.trim()) return leaveSearch()
    const to = '#/search/' + encodeURIComponent(field.value.trim())
    if (address().name === 'search') { // typing on is one step for Back
      history.replaceState(history.state, '', to)
      open()
    } else location.hash = to
  }, 180)
})
field.addEventListener('keydown', (e) => {
  if (e.key === 'Enter') {
    if (touch.matches) field.blur() // the keyboard goes
    if (shown.el?.best) app.go(shown.el.best)
  }
  if (e.key === 'Escape') {
    field.value = ''
    clearTimeout(typing)
    leaveSearch()
    field.blur()
  }
})

const quality = () => {
  const now = settings.get('quality', 0)
  const pick = (value) => { settings.set('quality', value); engine.quality = value; say('From the next song on.') }
  return [[0, 'Original', 'The file as it is'], [192000, 'Opus 192', 'For slower connections'], [128000, 'Opus 128', 'For mobile data']]
    .map(([value, label, sub]) => ({ label, sub, checked: value === now, act: () => pick(value) }))
}
const signOut = () => {
  connect.quit()
  const form = h('form', { method: 'post', action: '/logout' })
  document.body.append(form)
  connect.writes.then(() => form.submit())
}
const mainMenu = (e) => menu(e.currentTarget, [{ title: 'Sound Quality' }, ...quality(), 'line', { label: 'Manage Library', sub: 'Segno’s web pages', act: () => location.assign('/') },
  { label: 'Sign Out', sub: me.user, act: signOut }])

const column = queueColumn()
const wide = matchMedia('(width >= 1100px)')
let keepOver = false // the queue opens with the next page
let over = false // on a narrow page the queue lies over it and starts closed
const queueOpen = () => (wide.matches ? settings.get('queue', true) : over)
// In Now Playing it closes that and opens the queue.
let toggled = false
let watch = null
const toggleQueue = h('button.flat', { title: 'Show Queue', 'aria-label': 'Show Queue', onclick: () => {
  if (shown.player) {
    if (wide.matches) settings.set('queue', true)
    else over = keepOver = true
    app.back()
    return
  }
  toggled = true
  if (wide.matches) settings.set('queue', !queueOpen())
  else over = !over
  showQueue()
} }, icon('queue'))
// Music that is dragged over the button opens the queue, to be dropped there.
springs(toggleQueue, () => queueOpen() || shown.player || toggleQueue.click())
const showQueue = () => {
  const on = queueOpen()
  document.body.classList.toggle('withqueue', on)
  toggleQueue.setAttribute('aria-pressed', String(on))
  // Where the queue lies over the page, Back closes it, in a browser that lets a page ask for that.
  if (on && !wide.matches) {
    if (!watch && window.CloseWatcher) {
      watch = new CloseWatcher()
      watch.onclose = () => { watch = null; over = false; showQueue() }
    }
  } else {
    watch?.destroy()
    watch = null
  }
  if (on === column.el.isConnected) return
  const change = () => {
    if (on) document.querySelector('.shell').append(column.el)
    else column.el.remove()
  }
  if (toggled && wide.matches) glide(() => [...view.querySelectorAll('.tile')], change) // covers go to their new places
  else change()
  if (on) column.update()
  if (on && toggled) fadeIn(column.el)
  toggled = false
}
wide.addEventListener('change', () => { over = false; showQueue() })

function keys(e) {
  if ((e.ctrlKey || e.metaKey) && !e.altKey && !e.shiftKey && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    return field.select()
  }
  if (e.target.closest('input, textarea, dialog, .menu') || e.ctrlKey || e.metaKey || e.altKey) return
  if (e.key === ' ' && !e.target.closest('button, a, summary')) connect.toggle()
  else if (e.key === 'Escape' && over) { over = false; showQueue() }
  else if (e.key === 'Escape' && address().name === 'playing') shown.player?.clear() || app.back()
  else return
  e.preventDefault()
}

// The system's media keys and lock screen.
function mediaSession() {
  if (!navigator.mediaSession) return () => {}
  const act = { play: () => connect.play(), pause: () => connect.pause(), nexttrack: () => connect.next(), previoustrack: () => connect.previous(),
    seekto: (d) => connect.seek(d.seekTime * 1000) }
  for (const [name, fn] of Object.entries(act)) {
    try { navigator.mediaSession.setActionHandler(name, fn) } catch { /* not in this browser */ }
  }
  let song
  return () => {
    navigator.mediaSession.playbackState = connect.here ? 'playing' : 'paused'
    if (!connect.here) return
    const now = connect.now
    if (!now || now.songId === song) return
    song = now.songId
    navigator.mediaSession.metadata = new MediaMetadata({ title: now.title, artist: now.artistName, album: now.albumName,
      artwork: now.cover ? [{ src: api.cover(now.cover, 472), sizes: '472x472', type: 'image/webp' }] : [] })
  }
}

async function start() {
  if (await otherTab()) return elsewhere()
  tabs.onmessage = (e) => {
    if (e.data === 'anyone?') tabs.postMessage('here')
    if (e.data === 'leave') { connect.quit(); elsewhere() }
  }
  const bar = playerBar()
  const dj = djButton()
  const away = tools() // in Now Playing
  const backdrop = h('div.backdrop')
  fill(document.body, backdrop, h('header.head',
    h('div.start', h('a.logo', { href: '#/', title: 'Segno' }, h('img', { src: 'icon.svg', alt: 'Segno', width: 26, height: 26 })),
      h('button.flat.close', { title: 'Close Now Playing', 'aria-label': 'Close Now Playing', onclick: () => app.back() }, icon('down')),
      h('nav', { 'aria-label': 'Sections' }, links)), h('label.find', icon('search', 17), field), h('div.end', away.el,
      h('a.flat.manage', { href: '/', title: 'Manage Library', 'aria-label': 'Manage Library' }, icon('manage'), h('span', 'Manage')),
      h('button.flat.mainmenu', { title: 'Menu', 'aria-label': 'Menu', 'aria-haspopup': 'menu', onclick: mainMenu }, icon('menu')),
      dj.el, queuesButton(), toggleQueue)),
    h('div.shell', view), bar.el)
  showQueue()

  const session = mediaSession()
  let album
  let first = true
  connect.on('change', () => {
    for (const part of [bar, dj, away]) part.update()
    column.update()
    shown.player?.update()
    paint(view)
    shown.el?.live?.()
    session()
    tabTitle()
    const playing = connect.now?.albumId
    if (playing !== album) {
      album = playing
      colour()
      if (!first && shown.page === pages.home) soon()
    }
    first = false
  })
  connect.on('message', say)
  connect.on('replaced', elsewhere)
  connect.on('library', () => { kept.clear(); soon() })
  connect.on('resume', () => (shown.page === pages.home || shown.page === pages.album) && soon())
  connect.on('userdata', (d) => {
    if (d.kind !== 'album') return
    for (const el of document.querySelectorAll('[data-stars]')) if (el.dataset.stars === d.id) el.rated(d.rating)
    if (d.updatedBy && shown.page !== pages.album) soon()
  })
  setInterval(() => {
    if (document.hidden) return
    bar.tick()
    shown.player?.tick()
  }, 250)
  for (const type of ['pointerdown', 'keydown']) addEventListener(type, () => engine.unlock(), { capture: true })
  addEventListener('keydown', keys)
  addEventListener('pointerover', tipCut, { passive: true })
  addEventListener('hashchange', () => {
    closeMenu()
    open()
    if (over && !keepOver) over = false
    keepOver = false
    showQueue()
  })
  addEventListener('pageshow', (e) => e.persisted && location.reload())
  try {
    await connect.start()
  } catch (e) {
    if (e.status !== 401) fill(document.body, h('div.center', icon('note', 48), h('h1', 'Segno can’t be reached'), h('button.pill.main', { onclick: () => location.reload() }, 'Try Again')))
    return
  }
  open()
}
start()
