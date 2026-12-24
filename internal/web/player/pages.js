// The pages: Home, Albums, Artists, Search and one album, artist or playlist. Each answers what it needs from
// Segno (load) and draws it (draw); main.js keeps the answers, so a page visited before shows at once.

import { h, fill, icon, join, count, length, ago, capital, fit, monthOf, dateHeading, yearOf, kindOf, sectionOf, SECTIONS, kindIcon, settings } from './util.js'
import { dragSource } from './drag.js'
import { Selection } from './select.js'
import { app, cover, tile, artistTile, row, songRow, albumRow, artistRow, stars, menu, albumMenu, artistMenu, playlistMenu, songMenu, playShuffled,
  shelf, naming, moreButton, empty, playWord, playAlbum, listWord, playList, late, drawInSight, albumLoad, artistLoad, listLoad } from './parts.js'

const TILE = 'name,artistName,artists,cover,userRating,songCount,releaseCount,progress,resume'
/** A whole list. Two requests at a time, so that covers get their turn. */
const everything = async (path) => {
  const read = (offset) => app.api.get(`${path}&limit=500&offset=${offset}`)
  const { items, total } = await read(0)
  const parts = [items]
  let next = 1
  const worker = async () => {
    for (let i = next++; i * 500 < total; i = next++) parts[i] = (await read(i * 500)).items
  }
  await Promise.all([worker(), worker()])
  return parts.flat()
}
const FIRST = 100 // what a long page shows while it reads the rest
const start = async (path) => (await app.api.get(`${path}&limit=${FIRST}`)).items

/** Adds items to el in groups under headings; items may go on in the last group. */
function addGroups(el, items, heading, className, entries) {
  const groups = []
  for (const x of items) {
    const title = heading(x)
    if (groups.at(-1)?.title !== title) groups.push({ title, items: [] })
    groups.at(-1).items.push(x)
  }
  for (const g of groups) {
    let last = el.lastElementChild
    if (last?.heading !== g.title) {
      last = h('section.group', h('h2.signpost', g.title), h('div', { class: className }))
      last.heading = g.title
      el.append(last)
    }
    last.lastElementChild.append(...entries(g.items))
  }
  return el
}
/** Adds what came after the first part; false when the page has to be drawn anew. */
const grow = (add) => (root, before, now) => {
  const el = root.querySelector('.groups')
  const [was, is] = [before.all, now.all]
  if (!el || was.some((x, i) => x.id !== is[i]?.id)) return false
  add(el, is.slice(was.length), now)
  return true
}

// ---- Home ----

export const home = {
  title: 'Home',
  async load() {
    const [recent, added, best, lists] = await Promise.all([
      app.api.get(`/albums?sort=recent&limit=60&fields=${TILE}`),
      app.api.get(`/albums?sort=added&limit=40&fields=${TILE}`),
      app.api.get(`/albums?sort=highlights&limit=60&fields=${TILE}`),
      everything('/playlists?sort=updated&fields=name,cover,mosaic,songCount,durationMs,readOnly')])
    return { recent: recent.items, added: added.items, best: best.items, lists }
  },
  draw({ recent, added, best, lists }) {
    if (!recent.length && !added.length) return empty('note', 'No Music Yet', 'Albums show up here once Segno has imported them.')
    const live = app.connect.live?.nowPlayingAlbumId
    const past = recent.filter((a) => a.id !== live)
    const [first, ...others] = past
    const played = shelf('Recently Played', others.map((a) => tile(a)), 'two')
    const large = first && tile(first)
    if (!others.length && large) large.title = join(first.name, first.artistName) // no heading beside it to name it
    return [
      first && naming(h('div.top', large, others.length > 0 && played), played.names),
      added.length > 0 && shelf('New in Library', added.map((a) => tile(a, { names: true }))),
      best.length > 0 && shelf('Best New', best.map((a) => tile(a, { rating: false })), 'two'),
      lists.length > 0 && h('section', h('h2', 'Playlists'), h('div.columns', late(lists, playlistRow, 'line')))]
  },
}

const listCover = (p, size, className) => (p.cover || !p.mosaic?.length ? cover(p.cover, size, className)
  : h('span.cover.mosaic', { class: 'cover mosaic ' + (className || '') }, p.mosaic.slice(0, 4).map((c) => cover(c, 192))))
const playlistRow = (p) => row({ data: { playlist: p.id }, href: '#/playlist/' + p.id, pic: listCover(p, 192), title: p.name,
  sub: p.songCount ? join(count(p.songCount, 'song'), length(p.durationMs)) : '0 songs',
  play: p.songCount ? () => playList(p) : undefined, items: () => playlistMenu(p), load: p.songCount ? listLoad(p) : undefined })

// ---- Albums ----

const releaseYear = (a) => String(a.releaseDate?.year || a.originalReleaseDate?.year || a.year || 'Without a Year')
const SORTS = {
  added: { name: 'Recently Added', heading: (a) => dateHeading(a.createdAt) },
  released: { name: 'Recent Releases', heading: releaseYear },
  highlights: { name: 'Best New', heading: releaseYear },
  recent: { name: 'Recently Played', heading: (a) => (a.lastStartedAt ? dateHeading(a.lastStartedAt, true) : 'Today') },
  name: { name: 'Title', heading: (a) => a.letter },
}

const ALBUMS = `fields=${TILE},createdAt,releaseDate,originalReleaseDate,year,letter,lastStartedAt`
const addAlbums = (el, items, { sort }) => addGroups(el, items, SORTS[sort].heading, 'grid', (list) => late(list, (a) => tile(a, { names: true }), 'tall'))

export const albums = {
  title: 'Albums',
  key: () => settings.get('albumsort', 'added'),
  async first() {
    const sort = this.key()
    return { sort, all: await start(`/albums?sort=${sort}&${ALBUMS}`) }
  },
  async load() {
    const sort = this.key()
    if (sort !== 'recent') return { sort, all: await everything(`/albums?sort=${sort}&${ALBUMS}`) }
    const all = []
    for (let cursor = ''; ;) {
      const page = await app.api.get(`/albums?sort=recent&limit=500&${ALBUMS}${cursor && '&cursor=' + encodeURIComponent(cursor)}`)
      all.push(...page.items)
      if (!page.hasMore) return { sort, all }
      cursor = page.cursor
    }
  },
  grow: grow(addAlbums),
  draw(data) {
    const { sort, all } = data
    const pick = (e) => menu(e.currentTarget, Object.entries(SORTS).map(([key, s]) => ({ label: s.name, checked: key === sort,
      act: () => { settings.set('albumsort', key); app.refresh() } })))
    return [h('header.pagehead', h('h1', 'Albums'), h('button.pill', { onclick: pick, 'aria-haspopup': 'menu' }, SORTS[sort].name, icon('down', 16))),
      all.length ? addAlbums(h('div.groups'), all, data) : empty('albums', 'No Albums', 'Albums in this order show up here.')]
  },
}

// ---- Artists ----

const ARTISTS = '/artists?sort=name&fields=name,cover,albumCount,releaseCount,letter,genres'
const addArtists = (el, items) => addGroups(el, items, (a) => a.letter, 'columns', (list) => late(list, (a) => artistRow(a, a.genres?.slice(0, 2).join(', ')), 'line'))
const withRecent = async (names) => {
  const [recent, all] = await Promise.all([app.api.get('/artists?sort=recent&limit=30&fields=name,cover,releaseCount'), names])
  return { recent: recent.items, all }
}

export const artists = {
  title: 'Artists',
  first: () => withRecent(start(ARTISTS)),
  load: () => withRecent(everything(ARTISTS)),
  grow: grow(addArtists),
  draw({ recent, all }) {
    if (!all.length) return empty('artists', 'No Artists', 'Artists show up here once Segno has imported music.')
    return [recent.length > 0 && shelf('Recently Played', recent.map(artistTile), 'faces'), addArtists(h('div.groups'), all)]
  },
}

/** Details: the facts of an album or artist, open or closed the same everywhere. The genres stand in their row, or under
    the word while it is closed. */
function details(genres, first, rest) {
  const facts = [first, ['Genres', genres?.length && genres.join(', ')], ...rest].filter((x) => x?.[1])
  return facts.length > 0 && h('details.factsbox', { open: settings.get('facts', true), ontoggle: (e) => settings.set('facts', e.target.open) },
    h('summary', h('span', 'Details', genres?.length > 0 && h('small', genres.slice(0, 3).join(', '))), icon('down', 16)),
    h('dl', facts.map(([k, v]) => [h('dt', { class: k.toLowerCase() }, k), h('dd', { class: k.toLowerCase() }, v)])))
}

export const artist = {
  load: (id) => app.api.get(`/artists/${id}?include=albums`),
  accent: ({ artist: a }) => a.accent,
  title: ({ artist: a }) => a.name,
  draw({ artist: a, albums: all }) {
    const newest = settings.get('newestfirst', false)
    const own = all.filter((x) => !x.appearsOn)
    const sections = SECTIONS.map((name) => ({ name, items: all.filter((x) => sectionOf(x) === name) })).filter((s) => s.items.length)
    const turn = h('button.flat', { title: newest ? 'Newest First' : 'Oldest First', 'aria-label': `Order: ${newest ? 'newest first' : 'oldest first'}`,
      onclick: () => { settings.set('newestfirst', !newest); app.refresh() } }, icon('sort'))
    const discography = (x) => {
      const el = albumRow(x, join(length(x.durationMs), kindOf(x), x.appearsOn && x.artistName),
        x.userRating > 0 && h('span.rated', { 'aria-label': `Rated ${x.userRating}` }, icon('star', 12), x.userRating))
      el.prepend(h('span.lead.signpost', yearOf(x) || '–'))
      return el
    }
    return h('div.detail', h('div.art', dragSource(cover(a.cover, 960, 'large', 'artists'), artistLoad(a)), details(a.genres, null, [['Songs', a.songCount], ['Plays', a.playCount], ['Rating', a.meanRating > 0 && `★ ${a.meanRating.toFixed(1)}`]])), h('div.body',
      h('div.headline', h('h1', a.name), h('p.facts', count(own.length, 'release'))),
      h('div.actions', own.length > 0 && [playButton('Play', () => app.connect.load({ artistId: a.id, order: 'discography' }), () => artistMenu(a).slice(1)), // Play is the button
        shuffleButton(() => app.connect.load({ artistId: a.id, order: 'discography', shuffle: true })), touchMenu(() => artistMenu(a))], h('span.grow'), turn),
      sections.map((s) => h('section', h('h2', s.name, ' ', h('small', s.items.length)), (newest ? [...s.items].reverse() : s.items).map(discography)))))
  },
}

// ---- One album or playlist ----

// Play with its menu. The menu's first entry would repeat the button.
const playButton = (label, act, items) => h('span.split', h('button', { onclick: act, disabled: !act }, icon('play', 16), h('span', label)),
  items && h('button', { 'aria-label': 'More ways to play', 'aria-haspopup': 'menu', disabled: !act, onclick: (e) => menu(e.currentTarget.parentNode, items()) }, icon('down', 16)))
/** The whole menu, for touch: not every browser has a long press. */
const touchMenu = (items) => { const b = moreButton(items, 'More Options'); b.classList.add('ontouch'); return b }
const shuffleButton = (act) => h('button.pill', { onclick: act, disabled: !act, title: 'Shuffle' }, icon('shuffle', 17), h('span', 'Shuffle'))

export const album = {
  load: (id) => app.api.get(`/albums/${id}?include=songs`),
  accent: ({ album: a }) => a.accent,
  title: ({ album: a }) => a.name,
  draw({ album: a, songs }) {
    const { connect } = app
    const year = yearOf(a)
    const resume = a.progress === 'unfinished' && a.resume
    const left = resume && songs.find((s) => s.id === resume.songId)
    const start = (index) => connect.load({ albumId: a.id, index })
    // Play follows the live queue: the same button pauses and resumes the album that is live.
    const actions = h('div.actions')
    const buttons = () => {
      const label = playWord(a, left?.track)
      if (actions.label === label) return
      actions.label = label
      const play = playButton(label, songs.length ? () => playAlbum(a) : null, () => [
        { label: 'Play from Start', icon: 'play', act: () => start(0) }, ...albumMenu(a).filter((x) => ['Play Next', 'Add to Queue'].includes(x.label))])
      if (label === 'Pause') play.querySelector('svg').replaceWith(icon('pause', 16))
      fill(actions, play, shuffleButton(songs.length ? () => playShuffled(songs.map((s) => s.id), a.name) : null), touchMenu(() => albumMenu(a)), h('span.grow'), stars(a, 24))
    }
    const narrowStars = stars(a, 24) // under the line with year and songs, on a narrow page
    buttons()
    const discs = a.discs.length > 1
    const tracks = []
    const list = h('div.songs')
    const picks = new Selection(list, { songs: songs.map((s) => s.id), whole: true })
    let disc = null
    songs.forEach((s, index) => {
      if (discs && s.disc !== disc) {
        disc = s.disc
        const d = a.discs.find((x) => x.disc === disc)
        const name = join(`Disc ${disc}`, d?.title)
        tracks.push(dragSource(h('div.disc', h('span', name), h('span', d && length(d.durationMs))),
          () => ({ title: name, songIds: songs.filter((x) => x.disc === s.disc).map((x) => x.id) })))
      }
      const el = songRow(s, { picks, at: index, number: s.track, play: () => start(index), sub: s.artistName !== a.artistName && s.artistName, items: () => songMenu(s), left: left === s && resume.positionMs })
      tracks.push(el)
    })
    const editionYear = a.edition?.year && a.edition.year !== year ? String(a.edition.year) : null
    const stopped = left && [h('span', { title: resume.updatedBy?.deviceName }, resume.updatedBy?.kind && icon(kindIcon(resume.updatedBy.kind), 14)),
      capital(ago(resume.updatedAt, true)).replace(/^Now$/, 'Just now')]
    const facts = [['Edition', editionYear], ['Added', monthOf(a.createdAt)], ['Label', a.recordLabel],
      ['Catalogue', a.catalogNumber], ['Format', a.audioFormat], ['Plays', a.playCount > 0 && join(a.playCount, a.lastPlayedAt && `last ${ago(a.lastPlayedAt)}`)]]
    const page = h('div.detail', h('div.art', dragSource(cover(a.cover, 960, 'large'), albumLoad(a)), details(a.genres, ['Stopped', stopped], facts)),
      h('div.body', h('div.headline', h('h1', a.name), h('p.artists', a.credit.map((c) => (c.artistId ? h('a', { href: '#/artist/' + c.artistId }, c.text) : c.text))),
        h('p.facts', join(kindOf(a), year, a.media, a.edition?.title, count(a.songCount, 'song'), length(a.durationMs))), narrowStars), actions, fill(list, tracks)))
    page.picks = picks
    page.live = () => {
      buttons()
      for (const el of page.querySelectorAll('.stopped:is(dt, dd)')) el.hidden = connect.now?.albumId === a.id
    }
    return page
  },
}

export const playlist = {
  load: (id) => app.api.get(`/playlists/${id}?include=songs`),
  accent: ({ playlist: p }) => p.accent,
  title: ({ playlist: p }) => p.name,
  draw({ playlist: p, songs }) {
    const has = songs.length > 0
    const actions = h('div.actions')
    const own = !p.readOnly && moreButton(() => playlistMenu(p), 'More Options')
    const buttons = () => {
      const label = listWord(p)
      if (actions.label === label) return
      actions.label = label
      const play = playButton(label, has ? () => playList(p) : null, () => playlistMenu(p).filter((x) => ['Play from Start', 'Play Next', 'Add to Queue'].includes(x?.label)))
      if (label === 'Pause') play.querySelector('svg').replaceWith(icon('pause', 16))
      fill(actions, play, shuffleButton(has ? () => playShuffled(songs.map((s) => s.id), p.name) : null), own || (has && touchMenu(() => playlistMenu(p))))
    }
    buttons()
    const list = h('div.songs')
    const picks = new Selection(list, { songs: songs.map((s) => s.id), whole: true })
    const song = (s, i) => songRow(s, { picks, at: i, play: () => app.connect.load({ playlistId: p.id, index: i }), sub: s.artistName, wide: true, items: () => songMenu(s, { playlistId: p.id, index: i }) })
    const page = h('div.detail', h('div.art', has ? dragSource(listCover(p, 960, 'large'), listLoad(p)) : listCover(p, 960, 'large')), h('div.body',
      h('div.headline', h('h1', p.name), p.comment && h('p.comment', p.comment), h('p.facts', has ? join(count(p.songCount, 'song'), length(p.durationMs)) : '0 songs')),
      actions, fill(list, has ? late(songs, song, 'song') : h('p.dim', 'This playlist has no songs yet.'))))
    page.picks = picks
    page.live = buttons
    return page
  },
}

// ---- Search ----

// Kinds in the order of the page; first: how many are read at once.
const KINDS_FOUND = [['artist', 'Artists', 6], ['album', 'Albums', 6], ['song', 'Songs', 20]]
const find = (q, limits, more = '') => app.api.get(`/search?q=${encodeURIComponent(q)}&${limits}${more}`)

export const search = {
  title: 'Search',
  load: async (q) => (q ? { q, found: await find(q, 'types=artist,album,song&limits=' + KINDS_FOUND.map(([kind, , n]) => `${kind}:${n}`).join()) } : { q: '' }),
  draw({ q, found }) {
    if (!q) return empty('search', 'Search', 'Find artists, albums and songs.')
    if (!KINDS_FOUND.some(([kind]) => found[kind + 's'].total)) return empty('search', 'Nothing Found', `Nothing in the library matches “${q}”.`)
    const songList = h('div.songs')
    const picks = new Selection(songList, { songs: found.songs.items.map((x) => x.id), whole: true })
    const songs = (x, i) => songRow(x, { picks, at: i, play: () => app.connect.load({ songIds: [x.id], name: x.title }), sub: join(x.artistName, x.albumName), items: () => songMenu(x) })
    const drawn = { artist: (a) => artistRow(a), album: (a) => albumRow(a), song: songs }
    // What Enter opens: the first of the kind whose name fits the words best. It never plays.
    const [best] = KINDS_FOUND.map(([kind]) => ({ kind, item: found[kind + 's'].items[0] })).filter((x) => x.item)
      .map((x) => ({ ...x, fit: fit(x.item.name ?? x.item.title, q) })).sort((a, b) => a.fit - b.fit)
    const box = (el) => {
      el.classList.add('best')
      el.append(h('span.enter', icon('enter', 16), h('span.sr', 'opens with Return')))
      return el
    }
    const block = ([kind, title]) => {
      const { items, total } = found[kind + 's']
      if (!total) return null
      const draw = (x, i) => (i === 0 && best.kind === kind ? box(drawn[kind](x, i)) : drawn[kind](x, i))
      const list = fill(kind === 'song' ? songList : h('div.tiles'), items.map(draw))
      const all = h('button.flat.showall', { data: { total: Math.min(total, 7) }, hidden: kind === 'song' && total <= items.length, onclick: async () => {
        all.disabled = true
        try {
          const every = []
          while (every.length < total) {
            const page = (await find(q, `types=${kind}&limit=100&offset=${every.length}`))[kind + 's'].items
            if (!page.length) break
            every.push(...page)
          }
          if (kind === 'song') picks.redraw(every.map((x) => x.id), () => fill(list, late(every, draw, 'song')))
          else fill(list, late(every, draw, 'line'))
          list.classList.add('all')
          all.remove()
          drawInSight()
        } catch (e) {
          all.disabled = false
          app.connect.problem(e)
        }
      } }, 'Show All')
      return h('section', h('header', h('h2', title, ' ', h('small', total.toLocaleString('en'))), all), list)
    }
    const page = h('div.results', KINDS_FOUND.map(block))
    page.picks = picks
    page.best = `/${best.kind === 'song' ? 'album' : best.kind}/${best.kind === 'song' ? best.item.albumId : best.item.id}`
    return page
  },
}
