// Segno's API (/api/v1) as the player uses it. Nothing here knows the page or the sound: a page that runs elsewhere, in
// a desktop app's web view for example, gives another base address and its own headers.

export class ApiError extends Error {
  constructor(status, body) {
    super(body?.title || `HTTP ${status}`)
    this.status = status
    this.code = body?.code || ''
    this.body = body || {}
  }
}

export class Api {
  /** device: the fields of Segno-Device (§7.9.17). headers: added to every request (a bearer token, say). */
  constructor({ base = '/api/v1', device, headers = {}, onSignedOut = () => {} }) {
    this.base = base
    this.onSignedOut = onSignedOut
    this.headers = { ...headers, 'Segno-Device': Object.entries(device).map(([k, v]) => `${k}=${encodeURIComponent(v)}`).join('; ') }
    this.coverVersion = ''
  }

  async request(method, path, body, headers = {}, options = {}) {
    const res = await fetch(this.base + path, {
      method,
      headers: { ...this.headers, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }), ...headers },
      body: body === undefined ? undefined : JSON.stringify(body),
      ...options,
    })
    if (res.status === 204) return null
    const data = await res.json().catch(() => null)
    if (res.status === 401) this.onSignedOut()
    if (!res.ok) throw new ApiError(res.status, data)
    return data
  }

  get(path, options) { return this.request('GET', path, undefined, {}, options) }
  post(path, body, headers) { return this.request('POST', path, body, headers) }
  put(path, body, headers) { return this.request('PUT', path, body, headers) }
  delete(path, headers) { return this.request('DELETE', path, undefined, headers) }

  cover(cover, size) { return `${this.base}/covers/${encodeURIComponent(cover.id)}?size=${size}&v=${encodeURIComponent(this.coverVersion)}` }

  /** The address of a song's audio. opus: the bit rate of a transcode, 0 for the stored file. */
  stream(songId, { opus = 0, offsetMs = 0 } = {}) {
    let q = opus ? `format=opus&maxBitrate=${opus}` : 'format=original'
    if (offsetMs > 0) q += `&offsetMs=${Math.round(offsetMs)}`
    return `${this.base}/songs/${encodeURIComponent(songId)}/stream?${q}`
  }

  events(since) {
    const u = new URL(this.base + '/events', location.href)
    u.protocol = u.protocol === 'https:' ? 'wss:' : 'ws:'
    if (since) u.searchParams.set('since', since)
    return new WebSocket(u)
  }
}
