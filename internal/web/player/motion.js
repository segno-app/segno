// Movement leads from what is on the screen to what comes next (design guide, section 9). The new page is there and
// usable at once, and the next change may interrupt. With reduced motion, or in a browser without view transitions,
// everything changes at once.

const still = matchMedia('(prefers-reduced-motion: reduce)')

/** At least the middle of el is in sight. */
const inSight = (el, within) => {
  const box = el?.getBoundingClientRect()
  if (!box?.width) return false
  const [x, y] = [box.left + box.width / 2, box.top + box.height / 2]
  const w = within.getBoundingClientRect()
  return x > w.left && x < w.right && y > w.top && y < w.bottom
}

let run = null
let named = null // the one element that is called "cover" for the browser
const name = (el) => {
  if (named) named.style.viewTransitionName = ''
  named = el || null
  if (named) named.style.viewTransitionName = 'cover'
}
/** Leads over to another page: change draws it. from: a cover on the old page, to: answers the same cover on the new one;
    it travels between them. kind: 'full' when Now Playing comes or goes. Answers when the new page is drawn. */
export async function turn(change, { from, to, view, kind = '' }) {
  if (!document.startViewTransition || still.matches || document.hidden) return change()
  const travels = from?.isConnected && inSight(from, from.closest('.bar') || view)
  const root = document.documentElement
  name(travels && from)
  root.dataset.turn = kind
  root.classList.toggle('travels', !!travels)
  const mine = run = document.startViewTransition(() => {
    if (run !== mine) return change() // the next one is under way already
    name(null)
    change()
    const lands = travels && to()
    if (lands && inSight(lands, lands.closest('.bar') || view)) name(lands)
    else root.classList.remove('travels')
  })
  mine.ready.catch(() => {}) // interrupted, or the window is hidden
  mine.finished.finally(() => {
    if (run !== mine) return
    name(null)
    delete root.dataset.turn
    root.classList.remove('travels')
  })
  await mine.updateCallbackDone
}

/** What stays in sight glides to its new place and size: els() before and after change, matched by keys, which answers a
    key for each. New ones fade in when fresh is set. */
export function glide(els, change, { keys = (list) => list, fresh = false } = {}) {
  if (still.matches || document.hidden) return change()
  const seen = (el) => { const b = el.getBoundingClientRect(); return b.width && b.bottom > 0 && b.top < innerHeight && b }
  const places = () => { const list = els(); const names = keys(list); return list.map((el, i) => [el, seen(el), names[i]]).filter(([, box]) => box) }
  const was = new Map(places().map(([, box, name]) => [name, box]))
  change()
  const moves = places().map(([el, box, name]) => [el, box, was.get(name)])
  for (const [el, now, before] of moves) {
    if (!before) {
      if (fresh && was.size) el.animate([{ opacity: 0 }, { opacity: 1 }], { duration: 200, easing: 'ease-out' })
      continue
    }
    const [x, y, scale] = [before.left - now.left, before.top - now.top, before.width / now.width]
    if (Math.abs(x) + Math.abs(y) < 1 && Math.abs(scale - 1) < .01) continue
    el.animate([{ transformOrigin: '0 0', transform: `translate(${x}px, ${y}px) scale(${scale})` }, { transformOrigin: '0 0', transform: 'none' }],
      { duration: 200, easing: 'cubic-bezier(.22, 1, .36, 1)' })
  }
}

/** Something new stands at the same place. */
export const fadeIn = (el, duration = 200) => still.matches || el.animate([{ opacity: 0 }, { opacity: 1 }], { duration, easing: 'ease-out' })
