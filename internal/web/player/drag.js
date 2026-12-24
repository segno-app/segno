// Dragging music to the queue and within it (design guide, section 4). What is dragged:
//   {title, songIds} or {title, artistId}: music from a page; songIds may be a function that reads them
//   {title, indices, songIds}: songs of the queue, at these places
// from: the element whose cover the small picture shows, where that is another one than the element dragged.

import { h, icon } from './util.js'

let load = null
// Whatever was dragged before is over, also when its end was never told: its row may have been drawn anew meanwhile.
addEventListener('pointerdown', (e) => { if (e.isPrimary) load = null }, { capture: true })

/** Makes el something to drag; what answers what it is. */
export function dragSource(el, what) {
  el.draggable = true
  el.load = what
  // A finger scrolls, and a long press opens the menu, which adds to the queue as well.
  el.addEventListener('pointerdown', (e) => { el.draggable = e.pointerType !== 'touch' })
  el.addEventListener('dragstart', (e) => {
    e.stopPropagation()
    load = what()
    const of = load.from || el
    const img = of.querySelector('img') || of.closest('.detail, .block')?.querySelector('img')
    const picture = h('div.dragged', h('div', h('span.cover', img?.complete ? h('img', { src: img.currentSrc, alt: '' }) : icon('note', 14)), h('b', load.title)))
    document.body.append(picture)
    e.dataTransfer.clearData()
    e.dataTransfer.setData('text/plain', load.title)
    e.dataTransfer.effectAllowed = 'copyMove'
    e.dataTransfer.setDragImage(picture, 0, 0) // its own margin keeps it off the pointer and the line
    setTimeout(() => picture.remove())
  })
  el.addEventListener('dragend', () => { load = null })
  return el
}

let line = null // the entry at which the line shows, in whichever list
const clear = () => {
  line?.classList.remove('above', 'below')
  line = null
}
addEventListener('dragend', clear)

/** list takes what is dragged. Its entries have a place: {start, end}, the gaps before and after them. drop(what, gap) is
    called with the gap it lands in; lands says whether anything would change there. */
export function dropTarget(list, { size, lands, drop }) {
  const find = (y) => {
    let best = null
    for (const el of list.querySelectorAll('[draggable]')) {
      if (!el.place) continue
      const box = el.getBoundingClientRect()
      const away = y < box.top ? box.top - y : y > box.bottom ? y - box.bottom : 0
      if (!best || away < best.away) best = { el, away, below: y > box.top + box.height / 2 }
    }
    if (!best) return { gap: size() }
    const below = best.below && best.el.place.end !== undefined
    return { el: best.el, below, gap: below ? best.el.place.end : best.el.place.start }
  }
  /** Shows the line at y; false where nothing would change. */
  const over = (y) => {
    clear()
    const at = find(y)
    if (!lands(load, at.gap)) return false
    line = at.el
    line?.classList.add(at.below ? 'below' : 'above')
    return true
  }
  const land = (y) => {
    clear()
    const what = load
    load = null
    const { gap } = find(y)
    if (lands(what, gap)) drop(what, gap)
  }
  list.addEventListener('dragover', (e) => {
    if (!load || !over(e.clientY)) return
    e.preventDefault()
    e.dataTransfer.dropEffect = load.indices ? 'move' : 'copy'
  })
  list.addEventListener('dragleave', (e) => list.contains(e.relatedTarget) || clear())
  list.addEventListener('drop', (e) => {
    if (!load) return
    e.preventDefault()
    land(e.clientY)
  })
  // By a grip, for fingers: HTML's own dragging is not made for them.
  list.addEventListener('pointerdown', (e) => {
    const grip = e.target.closest('.grip')
    if (!grip || !e.isPrimary) return
    e.preventDefault()
    const el = grip.closest('[draggable]')
    let y = e.clientY
    let frame = 0
    const step = () => {
      if (!grip.isConnected) return end({ type: 'pointercancel' }) // the queue changed and its rows are new
      const box = list.getBoundingClientRect()
      const by = y < box.top + 48 ? y - box.top - 48 : y > box.bottom - 48 ? y - box.bottom + 48 : 0
      if (by) list.scrollTop += Math.max(-12, Math.min(12, by / 4)) // the list scrolls at its ends
      if (!over(y)) clear()
      frame = requestAnimationFrame(step)
    }
    const end = (up) => {
      cancelAnimationFrame(frame)
      el.classList.remove('held')
      grip.onpointermove = grip.onpointerup = grip.onpointercancel = grip.onlostpointercapture = null
      if (up.type === 'pointerup' && el.isConnected) return land(up.clientY)
      clear()
      load = null
    }
    load = el.load()
    el.classList.add('held')
    grip.setPointerCapture(e.pointerId)
    grip.onpointermove = (move) => { y = move.clientY }
    grip.onpointerup = grip.onpointercancel = grip.onlostpointercapture = end
    frame = requestAnimationFrame(step)
  })
}

/** What a finger moves an entry of the queue by. */
export const grip = () => h('span.grip', { 'aria-hidden': 'true', onclick: (e) => e.stopPropagation() }, icon('grip', 20))

/** el does act when something is held over it for a moment. */
export function springs(el, act) {
  let wait
  el.addEventListener('dragenter', () => {
    clearTimeout(wait)
    if (load) wait = setTimeout(act, 400)
  })
  el.addEventListener('dragleave', (e) => el.contains(e.relatedTarget) || clearTimeout(wait))
  el.addEventListener('drop', () => clearTimeout(wait))
  addEventListener('dragend', () => clearTimeout(wait))
}
