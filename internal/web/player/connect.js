// Segno Connect v2 browser player: simple Spotify-style single-step Play/Transfer/Pause,
// latest-wins PATCH /live/playback + 30 s heartbeats, and durable song-end POST /plays.

import { ApiError } from './api.js'

const uuid = () => (crypto.randomUUID ? crypto.randomUUID()
  : 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
      const r = (crypto.getRandomValues(new Uint8Array(1))[0] & 15)
      return (c === 'x' ? r : (r & 3) | 8).toString(16)
    }))

const PLAY_THRESHOLD_MS = 60000
const PLAY_DELTA_SLACK_MS = 2000
const PLAY_PROGRESS_CAP = 64

const storeGet = (key) => { try { return JSON.parse(localStorage.getItem(key) || '[]') } catch { return [] } }
const storeSet = (key, val) => { try { localStorage.setItem(key, JSON.stringify(val)) } catch {} }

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
    this.playingEntryId = ''
    this.playInstanceId = ''
    this.playProgress = new Map()
    this.seenPlayIds = new Set()
    this.loaded = null
    this.songs = new Map()
    this.turn = 0
    this.failures = 0
    this.lastWrite = 0
    this.pendingPatches = 0
    this.writes = Promise.resolve()
    this.playsKey = `segno.pendingPlays.${deviceId || 'web'}`
    this.pendingPlays = storeGet(this.playsKey)
    this.flushingPlays = false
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

  get currentIndex() { return this.here ? this.index : this.live?.queue?.playback?.index ?? 0 }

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
    this.flushPlays()
    this.connect()
    addEventListener('online', () => { this.reconnect(); this.flushPlays() })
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
    if (this.closed) return this.writes
    this.closed = true
    clearTimeout(this.retry)
    if (this.active) {
      this.writes = this.writes.then(() =>
        this.api.request('POST', '/live/command', { action: 'pause' }, {}, { keepalive: true }).catch(() => {}))
      this.halt()
    }
    this.socket?.close(4000, 'quit')
    return this.writes
  }

  event({ id: eventId, type, data }) {
    if (eventId) this.since = String(eventId)
    switch (type) {
      case 'hello':
        this.wait = 0
        this.flushPlays()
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

    // Capture previous playback identity BEFORE overwriting this.queue / this.entries.
    const prevQueueId = this.queue?.id || ''
    const prevEntryId = this.playingEntryId
    const prevPlayInstanceId = this.playInstanceId
    const wasHere = this.here

    const q = live.queue
    if (q && q.entries) {
      this.queue = q
      this.entries = q.entries
    } else if (q && this.queue?.id === q.id) {
      this.queue = { ...this.queue, ...q, entries: this.entries }
    } else if (q) {
      this.queue = q
      this.entries = []
    } else {
      this.queue = null
      this.entries = []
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
        if (live.liveRevision < this.maxRev) return
        this.queue = full
        this.entries = full.entries
        this.live = { ...this.live, queue: full }
      }
      const pb = q.playback
      if (wasHere && prevQueueId === q.id) {
        const relocated = prevEntryId ? this.entries.findIndex((e) => e.entryId === prevEntryId) : -1
        const freshRestart = pb.playInstanceId && pb.playInstanceId !== prevPlayInstanceId && !this.seenPlayIds.has(pb.playInstanceId)
        const entryChanged = this.pendingPatches === 0 && pb.entryId && pb.entryId !== prevEntryId
        if (relocated < 0 || freshRestart || entryChanged) {
          this.playIndex(pb.index, pb.positionMs, pb.playInstanceId)
        } else {
          this.index = relocated
        }
      } else {
        this.active = true
        this.lastWrite = performance.now()
        this.playIndex(pb.index, pb.positionMs, pb.playInstanceId)
      }
    } else if (wasHere) {
      // Stop local audio only; preserve the incoming authoritative live.activePlayer.
      this.stopLocal()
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
    return this.command('jump', { index, entryId: entry?.entryId, songId: entry?.songId, positionMs: 0, targetHere: !this.playing })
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

  async edit(action, body = {}) {
    try {
      const res = await this.api.post('/live/command', { action, ...body })
      if (res?.live) await this.applyLive(res.live)
      return true
    } catch (e) {
      this.problem(e)
      return false
    }
  }

  applyControl(ctrl) {
    if (!this.here || !this.entries.length) return
    this.samplePlayProgress()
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
        this.syncPlayProgress(this.playInstanceId, ctrl.positionMs)
        this.patchPlayback(false, ctrl.positionMs)
        this.emit('change')
        break
      case 'jump': {
        const i = ctrl.entryId ? this.entries.findIndex((e) => e.entryId === ctrl.entryId) : ctrl.index
        if (i >= 0 && i < this.entries.length) this.playIndex(i, ctrl.positionMs || 0, (i === this.index && (ctrl.positionMs || 0) > 0) ? this.playInstanceId : uuid(), true)
        break
      }
    }
  }

  async playIndex(index, positionMs, playInstanceId, sendPatch = false) {
    const turn = ++this.turn
    const entry = this.entries[index]
    if (!entry) return
    this.samplePlayProgress()
    this.pausePlayProgress()
    this.engine.stop()
    this.loaded = null
    this.index = index
    this.playingEntryId = entry.entryId
    this.playInstanceId = playInstanceId || uuid()
    this.rememberPlayId(this.playInstanceId)
    if (sendPatch) this.patchPlayback(false, positionMs)
    try {
      await this.need([entry.songId])
    } catch (e) {
      if (turn === this.turn) {
        this.problem(e)
        this.pause()
      }
      return
    }
    if (turn !== this.turn || !this.here) return
    const song = this.songs.get(entry.songId)
    if (!song) return this.unplayable()
    this.engine.load(song, positionMs, this.gain(index))
    this.loaded = { queueId: this.queue.id, entryId: entry.entryId, songId: entry.songId, playInstanceId: this.playInstanceId }
    this.syncPlayProgress(this.playInstanceId, positionMs)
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
    if (!this.here || !this.loaded) return
    const done = this.loaded
    this.loaded = null
    const prog = done.playInstanceId ? this.playProgress.get(done.playInstanceId) : null
    const alreadyRecorded = !!prog?.recorded
    if (done.playInstanceId && !alreadyRecorded) {
      this.ensurePlayProgress(done.playInstanceId).recorded = true
      this.enqueuePlay({
        playInstanceId: done.playInstanceId,
        songId: done.songId,
        queueId: done.queueId,
        playedAt: new Date().toISOString(),
      })
    }
    if (this.queue.repeat === 'one') return this.playIndex(this.index, 0, uuid(), true)
    const next = this.index + 1 < this.entries.length ? this.index + 1 : (this.queue.repeat === 'all' ? 0 : -1)
    if (next >= 0) return this.playIndex(next, 0, uuid(), true)
    this.patchPlayback(true)
    this.halt('stopped')
  }

  enqueuePlay(play) {
    if (!this.pendingPlays.some((p) => p.playInstanceId === play.playInstanceId)) {
      this.pendingPlays.push(play)
      storeSet(this.playsKey, this.pendingPlays)
    }
    this.flushPlays()
  }

  async flushPlays() {
    if (this.flushingPlays || !this.pendingPlays.length) return
    this.flushingPlays = true
    try {
      while (this.pendingPlays.length) {
        const batch = this.pendingPlays.slice(0, 100)
        const res = await this.api.post('/plays', { plays: batch })
        const accepted = new Set(res?.accepted || [])
        if (!accepted.size) break
        const before = this.pendingPlays.length
        this.pendingPlays = this.pendingPlays.filter((p) => !accepted.has(p.playInstanceId))
        storeSet(this.playsKey, this.pendingPlays)
        if (this.pendingPlays.length === before) break
      }
    } catch {
      // Retain unacknowledged plays in storage for retry on reconnect.
    } finally {
      this.flushingPlays = false
    }
  }

  rememberPlayId(id) {
    if (!id) return
    this.seenPlayIds.add(id)
    if (this.seenPlayIds.size > 500) {
      const oldest = this.seenPlayIds.values().next().value
      this.seenPlayIds.delete(oldest)
    }
  }

  ensurePlayProgress(playInstanceId) {
    let prog = this.playProgress.get(playInstanceId)
    if (!prog) {
      if (this.playProgress.size >= PLAY_PROGRESS_CAP) {
        const oldest = this.playProgress.keys().next().value
        this.playProgress.delete(oldest)
      }
      prog = { heardMs: 0, lastPos: null, lastAt: null, recorded: false }
      this.playProgress.set(playInstanceId, prog)
    }
    return prog
  }

  pausePlayProgress() {
    for (const prog of this.playProgress.values()) {
      prog.lastPos = null
      prog.lastAt = null
    }
  }

  syncPlayProgress(playInstanceId, positionMs) {
    if (!playInstanceId) return
    this.pausePlayProgress()
    const prog = this.ensurePlayProgress(playInstanceId)
    prog.lastPos = positionMs
    prog.lastAt = performance.now()
  }

  samplePlayProgress() {
    if (!this.here || !this.loaded || !this.loaded.playInstanceId) return
    const prog = this.ensurePlayProgress(this.loaded.playInstanceId)
    const now = performance.now()
    const pos = this.engine.positionMs
    if (prog.lastPos !== null && prog.lastAt !== null) {
      const dt = Math.max(0, now - prog.lastAt)
      const dp = pos - prog.lastPos
      if (dp > 0 && dp <= dt + PLAY_DELTA_SLACK_MS) prog.heardMs += dp
    }
    prog.lastPos = pos
    prog.lastAt = now
    if (!prog.recorded && prog.heardMs >= PLAY_THRESHOLD_MS) {
      prog.recorded = true
      this.enqueuePlay({
        playInstanceId: this.loaded.playInstanceId,
        songId: this.loaded.songId,
        queueId: this.loaded.queueId,
        playedAt: new Date().toISOString(),
      })
    }
  }

  stopLocal() {
    this.samplePlayProgress()
    this.pausePlayProgress()
    this.active = false
    this.playingEntryId = ''
    this.loaded = null
    this.turn++
    this.engine.stop()
  }

  halt(state = 'paused') {
    this.stopLocal()
    if (this.live?.queue && state) {
      this.live = { ...this.live, activePlayer: null, queue: { ...this.live.queue, state } }
    }
    this.emit('change')
  }

  beat() {
    if (!this.here || !this.loaded) return
    this.samplePlayProgress()
    if (performance.now() - this.lastWrite >= 30000) this.patchPlayback(false)
  }

  patchPlayback(finished, posOverride = null) {
    if (!this.here || !this.queue) return Promise.resolve()
    this.lastWrite = performance.now()
    const entry = this.entries[this.index]
    const payload = {
      queueId: this.queue.id,
      entryId: entry?.entryId,
      songId: entry?.songId,
      index: this.index,
      positionMs: Math.round(posOverride !== null ? posOverride : this.engine.positionMs),
      playInstanceId: this.playInstanceId,
      finished,
    }
    this.pendingPatches++
    const p = this.writes.then(async () => {
      try {
        const ack = await this.api.request('PATCH', '/live/playback', payload)
        if (ack?.itemsVersion > this.queue?.itemsVersion) {
          const full = await this.api.get(`/queues/${encodeURIComponent(payload.queueId)}`).catch(() => null)
          if (full?.entries && this.queue?.id === full.id) {
            this.queue = full
            this.entries = full.entries
            if (this.playingEntryId) {
              const relocated = this.entries.findIndex((e) => e.entryId === this.playingEntryId)
              if (relocated >= 0) this.index = relocated
            }
          }
        }
      } catch (e) {
        if (e instanceof ApiError && e.code === 'not_active') this.halt()
      } finally {
        this.pendingPatches = Math.max(0, this.pendingPatches - 1)
      }
    })
    this.writes = p
    return p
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
  }
}
