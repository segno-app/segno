// The one place that decides the window's colour (design guide, section 2) and sets it. player.css takes every colour of
// an album from the variables set here: --raw (fills), --accent (text), --on (on fills), --backdrop and --strength.

import { app } from './parts.js'

const known = new Map() // the playing albums' colours, by album id
let turn = 0

/** Shows the page's own colour, else the playing album's, else Segno's. own: undefined on a page without one of its own. */
export async function showColour(own) {
  const { api, connect } = app
  const mine = ++turn
  const playing = connect.now?.albumId
  let accent = own
  if (own === undefined && playing) {
    if (!known.has(playing)) known.set(playing, api.get(`/albums/${playing}?fields=accent`).then((r) => r.album.accent).catch(() => (known.delete(playing), null)))
    accent = await known.get(playing)
    if (mine !== turn) return // a colour that comes late is dropped
  }
  accent ||= connect.server?.accents?.fallback
  if (!accent?.raw) return
  const values = { raw: accent.raw, accent: accent.text, on: accent.onAccent, backdrop: accent.backdrop?.color || accent.raw, strength: accent.backdrop?.strength ?? 1 }
  for (const [name, value] of Object.entries(values)) document.documentElement.style.setProperty('--' + name, value)
}
