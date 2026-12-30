// Small helpers: elements, icons, and the words, lengths and dates of the design guide.

/** Makes an element: h('a.name', {href, onclick, …}, children…). A property set to null or false is left out. */
export function h(tag, props, ...children) {
  const [name, ...classes] = tag.split('.')
  const el = document.createElement(name || 'div')
  if (classes.length) el.className = classes.join(' ')
  if (props && (props instanceof Node || typeof props !== 'object' || Array.isArray(props))) {
    children.unshift(props)
    props = null
  }
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v)
    else if (k === 'data') Object.assign(el.dataset, v)
    else if (k === 'style') for (const [p, x] of Object.entries(v)) el.style.setProperty(p, x)
    else if (k in el && !k.startsWith('aria') && k !== 'list' && k !== 'role') el[k] = v
    else el.setAttribute(k, v === true ? '' : v)
  }
  add(el, children)
  return el
}

function add(el, children) {
  for (const c of children) {
    if (c == null || c === false || c === '') continue
    if (Array.isArray(c)) add(el, c)
    else el.append(c)
  }
}

/** Replaces the children of el. */
export function fill(el, ...children) {
  el.replaceChildren()
  add(el, children)
  return el
}

// Icons on a 24 px grid; s: stroked, else filled.
const ICONS = {
  play: ['<path d="M7 4.2v15.6c0 .8.9 1.3 1.6.8l11.5-7.8c.6-.4.6-1.2 0-1.6L8.6 3.4C7.9 2.9 7 3.4 7 4.2z"/>'],
  pause: ['<rect x="5.5" y="4" width="4.6" height="16" rx="1.2"/><rect x="13.9" y="4" width="4.6" height="16" rx="1.2"/>'],
  next: ['<path d="M5 5.3v13.4c0 .8.9 1.3 1.6.8l9.4-6.6V18a1.2 1.2 0 0 0 2.6 0V6A1.2 1.2 0 0 0 16 6v5.1L6.6 4.5C5.9 4 5 4.5 5 5.3z"/>'],
  previous: ['<path d="M19 5.3v13.4c0 .8-.9 1.3-1.6.8L8 12.9V18a1.2 1.2 0 0 1-2.6 0V6A1.2 1.2 0 0 1 8 6v5.1l9.4-6.6c.7-.5 1.6 0 1.6.8z"/>'],
  shuffle: ['<path d="M3 7h3.5c4.5 0 6 10 10.5 10h3.5M3 17h3.5c1.6 0 2.8-1.3 3.9-3M13.2 10c1-1.7 2.2-3 3.8-3h3.5M18 4l3 3-3 3M18 14l3 3-3 3"/>', 's'],
  repeat: ['<path d="M4 11V9.5A3.5 3.5 0 0 1 7.5 6H20M17 3l3 3-3 3M20 13v1.5a3.5 3.5 0 0 1-3.5 3.5H4M7 21l-3-3 3-3"/>', 's'],
  repeatone: ['<path d="M4 11V9.5A3.5 3.5 0 0 1 7.5 6H20M17 3l3 3-3 3M20 13v1.5a3.5 3.5 0 0 1-3.5 3.5H4M7 21l-3-3 3-3M11 10.5l1.5-1v5"/>', 's'],
  dislike: ['<path d="M7 14V4H4.5A1.5 1.5 0 0 0 3 5.5v7A1.5 1.5 0 0 0 4.5 14zM7 14l4 7c1.7 0 2.7-1.2 2.5-2.8L13 15h5.6a2 2 0 0 0 2-2.4l-1.3-6.9A2 2 0 0 0 17.3 4H7"/>', 's'],
  skipalbum: ['<circle cx="9.5" cy="12" r="6.5"/><circle cx="9.5" cy="12" r="1.5"/><path d="M20.5 6v12"/>', 's'],
  dj: ['<circle cx="12" cy="12" r="2.6" fill="currentColor" stroke="none"/><path d="M7.8 7.8a6 6 0 0 0 0 8.4M16.2 7.8a6 6 0 0 1 0 8.4M4.8 4.8a10.2 10.2 0 0 0 0 14.4M19.2 4.8a10.2 10.2 0 0 1 0 14.4"/>', 's'],
  loud: ['<path d="M11.5 5v14L7 15.2H3.7A.7.7 0 0 1 3 14.5v-5a.7.7 0 0 1 .7-.7H7z" fill="currentColor"/><path d="M15 9a4.2 4.2 0 0 1 0 6M17.8 6.2a8.2 8.2 0 0 1 0 11.6"/>', 's'],
  quiet: ['<path d="M14.5 5v14L10 15.2H6.7a.7.7 0 0 1-.7-.7v-5a.7.7 0 0 1 .7-.7H10z" fill="currentColor"/>', 's'],
  phone: ['<rect x="7" y="2.5" width="10" height="19" rx="2.2"/><path d="M11 18.5h2"/>', 's'],
  tablet: ['<rect x="2.5" y="5" width="19" height="14" rx="2.2"/><path d="M18.3 11.3v1.4"/>', 's'],
  laptop: ['<rect x="4.5" y="5" width="15" height="10.5" rx="1.6"/><path d="M2 19h20"/>', 's'],
  desktop: ['<rect x="3" y="4" width="18" height="12.5" rx="1.8"/><path d="M8.5 20.5h7M12 16.5v4"/>', 's'],
  car: ['<path d="M4 16.5v-4l2-5.7A2 2 0 0 1 7.9 5.5h8.2A2 2 0 0 1 18 6.8l2 5.7v4zM4.5 12h15M6 16.5v2M18 16.5v2"/>', 's'],
  web: ['<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3c3.2 3 3.2 15 0 18M12 3c-3.2 3-3.2 15 0 18"/>', 's'],
  other: ['<rect x="6" y="2.5" width="12" height="19" rx="2"/><circle cx="12" cy="14.5" r="3.2"/><path d="M12 6.8h.01"/>', 's'],
  home: ['<path d="M4 10.5 12 4l8 6.5V19a1 1 0 0 1-1 1h-4.5v-5.5h-5V20H5a1 1 0 0 1-1-1z"/>', 's'],
  artists: ['<circle cx="9" cy="8" r="3.5"/><path d="M2.5 19.5c.5-3.4 3.2-5.3 6.5-5.3s6 1.9 6.5 5.3M15.5 4.8a3.5 3.5 0 0 1 0 6.4M18 14.8c2 .8 3.2 2.5 3.5 4.7"/>', 's'],
  albums: ['<rect x="4" y="9" width="16" height="11.5" rx="2"/><path d="M6 6h12M8 3.2h8"/>', 's'],
  search: ['<circle cx="11" cy="11" r="6.5"/><path d="m20 20-4.2-4.2"/>', 's'],
  grip: ['<path d="M5 9.5h14M5 14.5h14"/>', 's'],
  queue: ['<rect x="3.5" y="4.5" width="17" height="15" rx="2"/><path d="M14.5 4.5v15"/>', 's'],
  queues: ['<path d="m12 3.5 8.5 4.5L12 12.5 3.5 8zM3.5 12.2l8.5 4.5 8.5-4.5M3.5 16.2l8.5 4.5 8.5-4.5"/>', 's'],
  menu: ['<path d="M4 7h16M4 12h16M4 17h16"/>', 's'],
  manage: ['<path d="M4 7h16M4 17h16"/><circle cx="9" cy="7" r="2.2" fill="currentColor"/><circle cx="15" cy="17" r="2.2" fill="currentColor"/>', 's'],
  more: ['<circle cx="5.5" cy="12" r="1.7"/><circle cx="12" cy="12" r="1.7"/><circle cx="18.5" cy="12" r="1.7"/>'],
  left: ['<path d="m14.5 5.5-6.5 6.5 6.5 6.5"/>', 's'],
  right: ['<path d="m9.5 5.5 6.5 6.5-6.5 6.5"/>', 's'],
  down: ['<path d="m6 9.5 6 6 6-6"/>', 's'],
  enter: ['<path d="M19 6v5a3 3 0 0 1-3 3H5M9 10l-4 4 4 4"/>', 's'],
  sort: ['<path d="M8 4.5v15M4.5 16 8 19.5l3.5-3.5M16 19.5v-15M12.5 8 16 4.5 19.5 8"/>', 's'],
  check: ['<path d="m5 12.5 4.5 4.5L19 7.5"/>', 's'],
  note: ['<path d="M9 17.5V5.8l10.5-2.3v11.7"/><circle cx="6.3" cy="17.5" r="2.7" fill="currentColor"/><circle cx="16.8" cy="15.2" r="2.7" fill="currentColor"/>', 's'],
  star: ['<path d="m12 2.8 2.8 6 6.5.8-4.8 4.5 1.2 6.5L12 17.4l-5.7 3.2 1.2-6.5-4.8-4.5 6.5-.8z"/>'],
  sparkle: ['<path d="M11 3.5 13 10l6.5 2-6.5 2-2 6.5L9 14l-6.5-2L9 10zM19 3v4M17 5h4"/>', 's'],
  heart: ['<path d="M12 20S3.5 15 3.5 9.2A4.5 4.5 0 0 1 12 7a4.5 4.5 0 0 1 8.5 2.2C20.5 15 12 20 12 20z"/>', 's'],
  leaf: ['<path d="M5 19c0-9 5-14 15-14.5C20 14 15.5 18.5 9 18c-1.7-.1-2.8-.8-3.3-1.7M5 19c1.5-4 4-6.5 8-8.5"/>', 's'],
  bolt: ['<path d="M13.5 2.5 5 13.5h6l-1 8 8.5-11h-6z"/>', 's'],
}

export function icon(name, size = 20) {
  const [body, stroked] = ICONS[name] || ICONS.other
  const t = document.createElement('template')
  t.innerHTML = `<svg class="icon" width="${size}" height="${size}" viewBox="0 0 24 24" aria-hidden="true" ${stroked
    ? 'fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"' : 'fill="currentColor"'}>${body}</svg>`
  return t.content.firstChild
}

export const kindIcon = (kind) => (['phone', 'tablet', 'laptop', 'desktop', 'car', 'web'].includes(kind) ? kind : 'other')

// ---- Words (design guide, section 8) ----

export const join = (...facts) => facts.flat().filter(Boolean).join(' · ')
export const touch = matchMedia('(hover: none)') // nothing hovers: a tap on a song plays it, and nothing is selected
/** n whole numbers from start on. */
export const range = (start, n) => Array.from({ length: n }, (_, i) => start + i)
export const count = (n, one) => `${n.toLocaleString('en')} ${one}${n === 1 ? '' : 's'}`

const clock = (s) => {
  const p = (n) => String(n).padStart(2, '0')
  return s >= 3600 ? `${Math.floor(s / 3600)}:${p(Math.floor(s / 60) % 60)}:${p(s % 60)}` : `${Math.floor(s / 60)}:${p(s % 60)}`
}
/** A song's length, rounded. */
export const songLength = (ms) => clock(Math.round(ms / 1000))
/** A place in a song, its part of a second dropped. */
export const place = (ms) => clock(Math.floor(ms / 1000))
/** The length of anything longer than a song. */
export function length(ms) {
  const m = Math.max(1, Math.round(ms / 60000))
  return m < 60 ? `${m}m` : m % 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m / 60}h`
}

const dayStart = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate())
const daysAgo = (d) => Math.round((dayStart(new Date()) - dayStart(d)) / 864e5)
const month = (d, style = 'long') => d.toLocaleString('en', { month: style })

/** Time gone by: "yesterday", "3 days ago", "in March". fine: hours and minutes on the same day. */
export function ago(iso, fine = false) {
  const d = new Date(iso)
  const days = daysAgo(d)
  if (days <= 0) {
    const min = Math.floor((Date.now() - d) / 60000)
    if (!fine) return 'today'
    if (min < 1) return 'now'
    return min < 60 ? `${count(min, 'minute')} ago` : `${count(Math.floor(min / 60), 'hour')} ago`
  }
  if (days === 1) return 'yesterday'
  if (days < 7) return `${days} days ago`
  if (days < 14) return 'a week ago'
  if (days < 30) return `${Math.floor(days / 7)} weeks ago`
  return `in ${month(d)}${d.getFullYear() === new Date().getFullYear() ? '' : ' ' + d.getFullYear()}`
}

export const capital = (s) => s.charAt(0).toUpperCase() + s.slice(1)
export const monthOf = (iso) => { const d = new Date(iso); return `${month(d, 'short')} ${d.getFullYear()}` }

/** The heading a date stands under in an order by date. days: with Today and Yesterday. */
export function dateHeading(iso, days = false) {
  const d = new Date(iso)
  const now = new Date()
  const n = daysAgo(d)
  if (days && n <= 0) return 'Today'
  if (days && n === 1) return 'Yesterday'
  if (n <= (now.getDay() + 6) % 7) return 'This Week'
  if (d.getFullYear() !== now.getFullYear()) return String(d.getFullYear())
  return d.getMonth() === now.getMonth() ? `Earlier in ${month(d)}` : month(d)
}

/** An album's year: that of its first release. */
export const yearOf = (a) => a.originalReleaseDate?.year || a.year || a.releaseDate?.year || null

const KINDS = { ep: 'EP', single: 'Single', live: 'Live', 'concert recording': 'Live', compilation: 'Compilation', anthology: 'Anthology',
  soundtrack: 'Soundtrack', remix: 'Remix', 'dj mix': 'DJ Mix', demo: 'Demo', bootleg: 'Bootleg', interview: 'Interview' }
const SPELLED = { ø: 'o', æ: 'ae', œ: 'oe', ß: 'ss', đ: 'd', ð: 'd', þ: 'th', ł: 'l', ı: 'i', ħ: 'h', ŋ: 'n' }
/** Words as a search compares them: small letters and digits without accents, one space for any other sign. */
const plain = (s) => s.toLowerCase().normalize('NFD').replace(/[\p{M}'’]/gu, '').replace(/[øæœßđðþłıħŋ]/g, (c) => SPELLED[c])
  .replace(/[^\p{L}\p{N}]+/gu, ' ').trim()
/** How well a name fits the words of a search; 0 is the best. */
export function fit(name, words) {
  const [n, w] = [plain(name), plain(words)]
  return n === w ? 0 : n.startsWith(w) ? 1 : n.includes(' ' + w) ? 2 : 3
}

/** The kind of release, or null for a plain album. */
export const kindOf = (a) => (a.releaseTypes || []).map((t) => KINDS[t]).find(Boolean) || null

// Sections of a discography: how a release is sorted into one (the first that fits), and their order on the page.
const SECTION = [['Live', 'live', 'concert recording'], ['Compilations', 'compilation', 'anthology'], ['Soundtracks', 'soundtrack'],
  ['Remixes', 'remix', 'dj mix'], ['Demos', 'demo'], ['Bootlegs', 'bootleg'], ['Interviews', 'interview'], ['EPs', 'ep'], ['Singles', 'single']]
export const SECTIONS = ['Albums', 'EPs', 'Singles', 'Live', 'Compilations', 'Soundtracks', 'Remixes', 'Demos', 'Bootlegs', 'Interviews', 'Appears On']
export const sectionOf = (a) => (a.appearsOn ? 'Appears On'
  : SECTION.find(([, ...types]) => a.releaseTypes?.some((t) => types.includes(t)))?.[0] || 'Albums')

/** Settings of this browser. */
export const settings = {
  get(key, fallback) {
    try { return JSON.parse(localStorage.getItem('segno.' + key)) ?? fallback } catch { return fallback }
  },
  set(key, value) {
    try { localStorage.setItem('segno.' + key, JSON.stringify(value)) } catch { /* private window */ }
  },
}
