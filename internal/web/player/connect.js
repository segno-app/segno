// Segno Connect v2 browser player: simple Spotify-style single-step Play/Transfer/Pause,
// latest-wins PATCH /live/playback + 30 s heartbeats, and song-end POST /plays.

import { ApiError } from './api.js'

const uuid = () => (crypto.randomUUID ? crypto.randomUUID()
  : 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
      const r = (crypto.getRandomValues(new Uint8Array(1))[0] & 15)
      return (c === 'x' ? r : (r & 3) | 8).toString(16)
    }))

export class Connect {
  constructor({ api, engine, deviceId }) {
    Object.assign(this, { api, engine, deviceId })
    this.live = null
    this.liveAt = 0
    this.maxRev = 0
    this.minStartRev = 0
    this.active = false
    this.queue = null
    this.entries = []
    this.index = 0
    this.playInstanceId = ''
    this.songs = new Map()
    this.turn = 0
    this.failures = 0
    this.lastWrite = 0
    this.listeners = {}
    engine.onended = () => this.ended()
    engine.onplaying = () => this.emit('change')
    engine.onpaused = () => this.here && this.pause()
    engine.onblocked = () => this.here && this.refused()
    engine.onerror = (lost) => this.unplayable(lost)
    setInterval(() => this.beat(), 1000)
  }

  on(name, fn) { (this.listeners[name] ??= []).push(fn) }
  emit(name, ...data) { for (const fn of this.listeners[name] || []) fn(...data) }
  say(text, action) { this.emit('message', text, action) }

  get here() { return this.active }
  get playing() { return this.here || (this.live?.queue?.state === 'playing' && !!this.live?.activePlayer) }

  get now() {
    const entry = this.here && this.entries[this.index]
    const song = entry && this.songs.get(entry.songId)
    if (!song) return this.live?.queue?.now || null
    const theirs = this.live?.queue?.now
    return {
      songId: song.id, title: song.title, artistName: song.artistName, artistId: song.artists?.[0]?.id,
      albumId: song.albumId, albumName: song.albumName, cover: song.cover, durationMs: song.durationMs,
      year: song.year, albumRating: theirs?.albumId === song.albumId ? theirs.albumRating : 0,
    }
  }

  get currentIndex() { return this.here ? this.index : this.live?.queue?.currentIndex ?? 0 }

  get positionMs() {
    if (this.here) return this.engine.positionMs
    const q = this.live?.queue
    if (!q) return 0
    const at = q.positionMsAt + (q.state === 'playing' && this.live?.activePlayer ? performance.now() - this.liveAt : 0)
    return Math.min(at, q.now?.durationMs ?? Infinity)
  }

  get player() {
    if (this.here) return { deviceId: this.deviceId, state: 'playing', kind: 'web', online: true }
    const ap = this.live?.activePlayer
    if (!ap) return null
    const d = this.live?.devices?.find((x) => x.deviceId === ap.deviceId)
    return { deviceId: ap.deviceId, deviceName: ap.deviceName, kind: d?.kind || 'other', online: d?.online ?? true, state: 'playing' }
  }

  async start() {
    this.server = await this.api.get('/server')
    this.api.coverVersion = this.server.covers.version
    const live = await this.api.get('/live')
    if (live.activePlayer?.deviceId === this.deviceId) {
      await this.api.post('/live/command', { action: 'pause' }).catch(() => {})
      this.applyLive(await this.api.get('/live'))
    } else {
      this.applyLive(live)
    }
    this.connect()
    addEventListener('online', () => this.reconnect())
    document.addEventListener('visibilitychange', () => document.hidden || this.reconnect())
    addEventListener('pagehide', () => this.quit())
  }

  connect() {
    clearTimeout(this.retry)
    const socket = (this.socket = this.api.events(this.since))
    socket.onmessage = (e) => this.event(JSON.parse(e.data))
    socket.onclose = async (e) => {
      if (this.socket !== socket || this.closed) return
      if (e.code === 4001) {
        this.closed = true
        this.halt()
        this.emit('replaced')
        return
      }
      this.wait = Math.min((this.wait || 500) * 2, 60000)
      this.retry = setTimeout(() => this.connect(), this.wait * (0.75 + Math.random() / 2))
      this.emit('change')
      if (e.code === 1008) {
        this.api.get('/me').then((me) => me.device?.id === this.deviceId || location.reload(), () => {})
      }
    }
  }

  reconnect() {
    if (this.closed || this.socket?.readyState <= WebSocket.OPEN) return
    this.wait = 0
    this.connect()
  }

  quit() {
    if (this.closed) return
    this.closed = true
    clearTimeout(this.retry)
    if (this.active) {
      this.api.request('POST', '/live/command', { action: 'pause' }, {}, { keepalive: true }).catch(() => {})
      this.halt()
    }
    this.socket?.close(4000, 'quit')
  }

  event({ id: eventId, type, data }) {
    if (eventId) this.since = String(eventId)
    switch (type) {
      case 'hello':
        this.wait = 0
        if (!data.resumed) this.emit('library')
        break
      case 'resync':
        this.emit('library')
        break
      case 'live.updated':
        this.applyLive(data.live || data)
        break
      case 'queue.control':
        if (this.here && data.queueId === this.queue?.id) this.applyControl(data.control)
        break
      case 'userdata.updated':
        if (data.kind === 'album' && data.id === this.live?.queue?.now?.albumId) this.live.queue.now.albumRating = data.rating
        this.emit('userdata', data)
        break
      case 'resume.updated':
      case 'resume.deleted':
        this.emit('resume', data)
        break
      case 'library.changed':
        if (data.types?.some((t) => t !== 'userdata' && t !== 'resume')) this.emit('library')
        break
    }
  }

  async applyLive(live) {
    if (!live || live.liveRevision < this.maxRev) return
    this.maxRev = live.liveRevision
    const q = live.queue
    if (q && q.entries) {
      this.queue = q
      this.entries = q.entries
    } else if (q && this.queue?.id === q.id) {
      this.queue = { ...this.queue, ...q, entries: this.entries, items: this.queue.items, albumIds: this.queue.albumIds }
    }
    this.live = { ...live, queue: q && this.queue?.id === q.id ? this.queue : q }
    this.liveAt = performance.now()

    const activated = live.activePlayer?.deviceId === this.deviceId && q?.state === 'playing' && q?.playback
    if (activated) {
      if (live.liveRevision < this.minStartRev && live.activePlayer.activationKind !== 'transfer') {
        this.emit('change')
        return
      }
      if (!this.queue || this.queue.id !== q.id || this.queue.itemsVersion < q.itemsVersion || !this.entries.length) {
        const full = await this.api.get(`/queues/${encodeURIComponent(q.id)}`).catch(() => null)
        if (!full || !full.entries) return
        this.queue = full
        this.entries = full.entries
        this.live = { ...this.live, queue: full }
      }
      const pb = q.playback
      if (this.here && this.queue.id === q.id) {
        const curEntry = this.entries[this.index]
        if (!curEntry) this.playIndex(pb.index, pb.positionMs, pb.playInstanceId)
      } else {
        this.active = true
        this.lastWrite = performance.now()
        this.playIndex(pb.index, pb.positionMs, pb.playInstanceId)
      }
    } else if (this.here) {
      this.halt(q?.state || 'paused')
    }
    this.emit('change')
  }

  toggle() { return this.playing ? this.pause() : this.play() }

  async play() {
    this.minStartRev = 0
    return this.command('play', { targetHere: true })
  }

  async pause() {
    this.minStartRev = this.maxRev + 1
    if (this.here) this.halt('paused')
    return this.command('pause')
  }

  next() { return this.here ? this.applyControl({ action: 'next' }) : this.command('next') }
  previous() { return this.here ? this.applyControl({ action: 'previous' }) : this.command('previous') }
  seek(positionMs) {
    positionMs = Math.round(positionMs)
    return this.here ? this.applyControl({ action: 'seek', positionMs }) : this.command('seek', { positionMs })
  }

  jump(index) {
    const entry = this.entries[index]
    if (this.here && entry) return this.applyControl({ action: 'jump', entryId: entry.entryId, songId: entry.songId, positionMs: 0 })
    const q = this.live?.queue
    return this.command('jump', { index, entryId: entry?.entryId, songId: q?.items?.[index], positionMs: 0, targetHere: !this.playing })
  }

  load(what) { return this.command('load', { ...what, targetHere: true }) }
  switchTo(queueId) { return this.command('switch', { queueId, targetHere: true }) }
  transfer(toDeviceId) { return this.command('transfer', { toDeviceId }) }

  async command(action, body = {}) {
    try {
      const res = await this.api.request('POST', '/live/command', { action, ...body }, {}, { signal: AbortSignal.timeout(8000) })
      if (res?.live) await this.applyLive(res.live)
      return res
    } catch (e) {
      this.problem(e)
    }
  }

  async edit(op, body) {
    try {
      const res = await this.api.post('/live/edit', { op, ...body })
      if (res?.live) await this.applyLive(res.live)
      return true
    } catch (e) {
      this.problem(e)
      return false
    }
  }

  applyControl(ctrl) {
    if (!this.here || !this.entries.length) return
    switch (ctrl.action) {
      case 'next': {
        const i = this.index + 1 < this.entries.length ? this.index + 1 : (this.queue.repeat === 'all' ? 0 : -1)
        if (i >= 0) this.playIndex(i, 0, uuid(), true)
        else this.say('That’s the end of the queue.')
        break
      }
      case 'previous': {
        const i = this.engine.positionMs > 3000 ? this.index : Math.max(0, this.index - 1)
        this.playIndex(i, 0, uuid(), true)
        break
      }
      case 'seek':
        this.engine.seek(ctrl.positionMs)
        this.patchPlayback(false)
        this.emit('change')
        break
      case 'jump': {
        const i = this.entries.findIndex((e) => e.entryId === ctrl.entryId)
        if (i >= 0) this.playIndex(i, ctrl.positionMs || 0, (i === this.index && (ctrl.positionMs || 0) > 0) ? this.playInstanceId : uuid(), true)
        break
      }
    }
  }

  async playIndex(index, positionMs, playInstanceId, sendPatch = false) {
    const turn = ++this.turn
    const entry = this.entries[index]
    if (!entry) return
    this.index = index
    this.playInstanceId = playInstanceId || uuid()
    if (sendPatch) this.patchPlayback(false)
    try {
      await this.need([entry.songId])
    } catch (e) {
      if (turn === this.turn) this.problem(e)
      return
    }
    if (turn !== this.turn || !this.here) return
    const song = this.songs.get(entry.songId)
    if (!song) return this.unplayable()
    this.engine.load(song, positionMs, this.gain(index))
    this.emit('change')
    try {
      await this.engine.play()
      this.failures = 0
      this.need(this.entries.slice(index + 1, index + 3).map((e) => e.songId)).catch(() => {})
    } catch (e) {
      if (turn === this.turn && e.name === 'NotAllowedError') this.refused()
    }
  }

  refused() {
    this.pause()
    this.say('The browser needs a click before it plays.', { label: 'Play Here', act: () => this.transfer(this.deviceId) })
  }

  unplayable(lost = false) {
    if (!this.here) return
    const next = this.index + 1 < this.entries.length ? this.index + 1 : (this.queue.repeat === 'all' ? 0 : -1)
    if (!lost && ++this.failures < 5 && next >= 0) return this.playIndex(next, 0, uuid(), true)
    this.pause()
    this.say(lost ? 'Segno can’t be reached.' : 'These songs can’t be played.')
  }

  ended() {
    if (!this.here) return
    const cur = this.entries[this.index]
    if (cur && this.playInstanceId) {
      this.api.post('/plays', {
        plays: [{ playInstanceId: this.playInstanceId, songId: cur.songId, queueId: this.queue.id, playedAt: new Date().toISOString() }],
      }).catch(() => {})
    }
    if (this.queue.repeat === 'one') return this.playIndex(this.index, 0, uuid(), true)
    const next = this.index + 1 < this.entries.length ? this.index + 1 : (this.queue.repeat === 'all' ? 0 : -1)
    if (next >= 0) return this.playIndex(next, 0, uuid(), true)
    this.patchPlayback(true)
    this.halt('stopped')
  }

  halt(state = 'paused') {
    this.active = false
    this.turn++
    this.engine.stop()
    if (this.live?.queue && state) {
      this.live = { ...this.live, activePlayer: null, queue: { ...this.live.queue, state } }
    }
    this.emit('change')
  }

  beat() {
    if (!this.here) return
    if (performance.now() - this.lastWrite >= 30000) this.patchPlayback(false)
  }

  async patchPlayback(finished) {
    if (!this.here || !this.queue) return
    this.lastWrite = performance.now()
    const entry = this.entries[this.index]
    try {
      const ack = await this.api.request('PATCH', '/live/playback', {
        queueId: this.queue.id,
        entryId: entry?.entryId,
        songId: entry?.songId,
        index: this.index,
        positionMs: Math.round(this.engine.positionMs),
        playInstanceId: this.playInstanceId,
        finished,
      })
      if (ack?.itemsVersion > this.queue.itemsVersion) {
        const full = await this.api.get(`/queues/${encodeURIComponent(this.queue.id)}`).catch(() => null)
        if (full?.entries) { this.queue = full; this.entries = full.entries }
      }
    } catch (e) {
      if (e instanceof ApiError && e.code === 'not_active') this.halt()
    }
  }

  problem(e) {
    if (!(e instanceof ApiError)) {
      if (e?.name !== 'AbortError') this.say('Segno can’t be reached.')
      return
    }
    if (e.status === 401) return
    this.say({
      empty_queue: 'There is nothing to play.', end_of_queue: 'That’s the end of the queue.',
      device_offline: 'That device is offline.', index_mismatch: 'The queue changed in the meantime. Try again.',
      nothing_to_play: 'There is nothing to play.', not_found: 'That no longer exists.',
    }[e.code] || 'That didn’t work. Try again.')
  }

  gain(index) {
    const entry = this.entries[index]
    const rg = (entry && this.songs.get(entry.songId)?.replayGain) || {}
    const album = entry?.albumId
    const inRun = !!album && (this.entries[index - 1]?.albumId === album || this.entries[index + 1]?.albumId === album)
    const byAlbum = inRun && Number.isFinite(rg.albumGainDb)
    const gain = byAlbum ? rg.albumGainDb : rg.trackGainDb
    const peak = byAlbum ? rg.albumPeak : rg.trackPeak
    if (!Number.isFinite(gain)) return -9
    return peak > 0 ? Math.min(gain, -20 * Math.log10(peak)) : gain
  }

  async need(ids) {
    const missing = [...new Set(ids)].filter((x) => x && !this.songs.has(x))
    for (let i = 0; i < missing.length; i += 100) {
      const { items } = await this.api.get('/songs?ids=' + missing.slice(i, i + 100).map(encodeURIComponent).join(','))
      for (const song of items) this.songs.set(song.id, song)
    }
    return this.songs
  }
}
