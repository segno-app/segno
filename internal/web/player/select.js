// Selecting songs in a list (design guide, sections 5 and 7): a click selects one, Ctrl or Cmd adds or takes out, Shift
// selects up to there; the arrows, Ctrl+A and Esc do the same by keys. HTML has no list whose rows hold buttons and links
// and can be selected. An entry stands for one place of the list, the heading of an album for the places of its songs.

import { range, touch } from './util.js'
import { drawInSight } from './parts.js'

/** Where a place of the list old is in the list now, else -1. Copies of a song cannot be told apart once they moved. */
function follow(old, now) {
  const least = Math.min(old.length, now.length)
  let head = 0
  while (head < least && old[head] === now[head]) head++
  let tail = 0
  while (tail < least - head && old.at(-1 - tail) === now.at(-1 - tail)) tail++
  const count = (list) => list.reduce((all, id) => all.set(id, (all.get(id) || 0) + 1), new Map())
  let olds, nows
  return (i) => {
    if (i < head) return i
    if (i >= old.length - tail) return i + now.length - old.length
    olds ||= count(old)
    nows ||= count(now)
    return olds.get(old[i]) === 1 && nows.get(old[i]) === 1 ? now.indexOf(old[i]) : -1
  }
}

export class Selection {
  /** songs: the ids of the list's songs by place. whole: Ctrl+A also takes what is not drawn. remove: what Delete does with places. */
  constructor(root, { songs = [], whole, remove } = {}) {
    Object.assign(this, { root, songs, whole, remove })
    this.places = new Set()
    this.anchor = null // where Shift starts
    root.addEventListener('focusin', (e) => {
      this.reach()
      if (e.target === root && root.matches(':focus-visible')) (this.entry(this.anchor?.[0]) || this.entries[0])?.focus()
    })
    root.addEventListener('focusout', (e) => this.reach(e.relatedTarget))
    root.addEventListener('click', (e) => {
      if (touch.matches || e.target.closest('button, a')) return
      const el = e.target.closest('.song, .blockhead')
      if (el?.span) this.pick(el, e.shiftKey, e.ctrlKey || e.metaKey)
      else this.clear()
    })
    root.addEventListener('keydown', (e) => this.key(e))
  }

  /** Tab reaches the list when it has songs, and the arrows go on from there. */
  reach(focused = document.activeElement) {
    this.root.tabIndex = !this.root.contains(focused) && this.root.querySelector('.song, .late') ? 0 : -1
  }

  /** el stands for the places from up to, but not with, to. act: what Enter does. */
  add(el, from, to, act) {
    Object.assign(el, { span: [from, to], act, tabIndex: -1 })
    if (!this.root.matches(':focus-within')) this.root.tabIndex = 0
    this.mark(el)
    return el
  }

  get entries() { return [...this.root.querySelectorAll('.song, .blockhead')].filter((el) => el.span) }
  /** The song at a place, as far as it is drawn. */
  entry(place) { return this.entries.find((el) => el.span[0] === place && !el.matches('.blockhead')) }

  mark(el) {
    el.classList.toggle('chosen', this.has(el))
  }
  has(el) { return range(el.span[0], el.span[1] - el.span[0]).every((i) => this.places.has(i)) }
  /** What a drag or a menu of el is about: all that is selected when el is part of it. */
  meant(el) {
    return this.has(el) ? this.sorted : range(el.span[0], el.span[1] - el.span[0])
  }
  get sorted() { return [...this.places].sort((a, b) => a - b) }
  ids(places) { return places.map((i) => this.songs[i]) }

  set(places) {
    this.places = new Set(places)
    for (const el of this.entries) this.mark(el)
  }
  /** Answers whether anything was selected. */
  clear() {
    const had = this.places.size > 0
    this.anchor = null
    if (had) this.set([])
    return had
  }

  pick(el, extend, add) {
    const own = range(el.span[0], el.span[1] - el.span[0])
    const kept = add ? [...this.places] : []
    if (extend && this.anchor) {
      const from = Math.min(this.anchor[0], el.span[0])
      this.set([...kept, ...range(from, Math.max(this.anchor[1], el.span[1]) - from)])
    } else {
      this.set(add && this.has(el) ? kept.filter((i) => !own.includes(i)) : [...kept, ...own])
      this.anchor = el.span
    }
    el.focus({ preventScroll: true })
  }

  key(e) {
    const el = e.target
    if (!el.span || e.altKey) return
    const command = e.ctrlKey || e.metaKey
    const step = { ArrowDown: 1, ArrowUp: -1 }[e.key]
    if (step && !command) {
      // Shift goes from song to song: the heading of an album would take all of it for one step.
      const all = () => [...this.root.querySelectorAll(e.shiftKey ? '.song, .late' : '.song, .blockhead, .late')].filter((x) => x.span || x.matches('.late'))
      const from = e.shiftKey && el.matches('.blockhead') ? this.entry(step > 0 ? el.span[1] - 1 : el.span[0]) : el
      const at = all().indexOf(from) + step
      let next = all()[at]
      next?.scrollIntoView({ block: 'nearest' })
      if (next?.matches('.late')) {
        drawInSight()
        next = all()[at]
      }
      if (next?.span) this.pick(next, e.shiftKey)
    } else if (command && !e.shiftKey && e.key.toLowerCase() === 'a') {
      this.set(this.whole ? range(0, this.songs.length) : this.entries.flatMap((x) => range(x.span[0], x.span[1] - x.span[0])))
    } else if (command || e.shiftKey) return
    else if (e.key === 'Enter') el.act()
    else if (e.key === 'Escape' && this.clear()) e.stopPropagation() // else it closes Now Playing
    else if ((e.key === 'Delete' || e.key === 'Backspace') && this.remove && this.places.size) this.remove(this.sorted)
    else return
    e.preventDefault()
  }

  /** The list has other songs now, which draw shows: what was selected and focused stays so. before: the selection of the
      same list as it was drawn until now, where that is another one. */
  redraw(songs, draw, before = this) {
    const to = follow(before.songs, songs)
    const focused = before.entries.find((el) => el === document.activeElement)
    const places = [...before.places].map(to).filter((i) => i >= 0)
    const anchor = before.anchor && to(before.anchor[0])
    this.songs = songs
    this.places = new Set(places)
    this.anchor = anchor >= 0 && anchor !== null ? [anchor, anchor + before.anchor[1] - before.anchor[0]] : null
    draw()
    if (!this.whole) { // what is not drawn any more cannot stay selected unseen
      const drawn = new Set(this.entries.map((el) => el.span[0]))
      this.places = new Set(places.filter((i) => drawn.has(i)))
      if (!drawn.has(this.anchor?.[0])) this.anchor = null
    }
    for (const el of this.entries) this.mark(el)
    this.reach()
    if (!focused) return
    const place = to(focused.span[0])
    this.entries.find((el) => el.span[0] === place && el.matches('.blockhead') === focused.matches('.blockhead'))?.focus({ preventScroll: true })
  }
}
