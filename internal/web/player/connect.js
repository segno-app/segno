// Segno Connect (contract §7.9): the live queue all of the user's devices share, and this browser as one of its players.
// Segno decides where music plays. This class shows what Segno says (`live`), sends what the user does, and plays when
// told. It knows neither the page nor how the sound is made: `engine` plays one song at a time (engine.js).

import { ApiError } from './api.js'

const id = () => 'c_' + Array.from(crypto.getRandomValues(new Uint8Array(12)), (b) => b.toString(16).padStart(2, '0')).join('')

export class Connect {
  constructor({ api, engine, deviceId }) {
    Object.assign(this, { api, engine, deviceId })
    this.live = null // the live view as Segno last sent it (§7.9.3)
    this.liveAt = 0 // when, on this browser's clock
    this.lease = null // Segno's permission to play here; null while nothing plays here
    this.queue = null // the queue this browser plays, with this.index its current item
    this.index = 0
    this.songs = new Map()
    this.turn = 0 // counts starts, so that a start overtaken by another one ends quietly
    this.starting = null // the start under way, until its first sound: {songId, positionMs, cause, commandId}
    this.unsaid = null // a start Segno has not confirmed yet
    this.stopped = [] // leases Segno ended lately: a stop can come before the answer that brings its lease
    this.orders = Promise.resolve() // orders, from here and from other devices, are carried out one after the other
    this.failures = 0 // songs in a row that could not be played
    this.writes = Promise.resolve() // playback writes go out one after the other
    this.lastWrite = 0
    this.lastGrant = '' // when the newest lease was given: an older one that comes late is not valid any more
    this.sent = new Map() // commands under way, by id: the name of the device that carries one out
    this.listeners = {}
    engine.onended = () => this.ended()
    engine.onplaying = () => {
      this.began()
      this.emit('change')
    }
    engine.onpaused = () => this.here && this.pause() // by the system: a call, headphones pulled out
    engine.onblocked = () => this.here && this.refused()
    engine.onerror = (lost) => this.unplayable(lost)
    setInterval(() => this.beat(), 1000)
  }

  on(name, fn) { (this.listeners[name] ??= []).push(fn) }
  emit(name, ...data) { for (const fn of this.listeners[name] || []) fn(...data) }
  /** action: {label, act} for a button in the message. */
  say(text, action) { this.emit('message', text, action) }

  // ---- What plays ----

  get here() { return !!this.lease }

  get playing() { return this.here || this.live?.queue?.state === 'playing' }

  /** The current song's display block, like the live view's `now`. */
  get now() {
    const song = this.here && this.songs.get(this.queue.items[this.index])
    if (!song) return this.live?.queue?.now || null
    const theirs = this.live?.queue?.now
    return { songId: song.id, title: song.title, artistName: song.artistName, artistId: song.artists?.[0]?.id, albumId: song.albumId,
      albumName: song.albumName, cover: song.cover, durationMs: song.durationMs, year: song.year,
      albumRating: theirs?.albumId === song.albumId ? theirs.albumRating : 0 }
  }

  get currentIndex() { return this.here ? this.index : this.live?.queue?.currentIndex ?? 0 }

  get positionMs() {
    if (this.here) return this.engine.positionMs
    const q = this.live?.queue
    if (!q) return 0
    const at = q.positionMsAt + (q.state === 'playing' ? performance.now() - this.liveAt : 0)
    return Math.min(at, q.now?.durationMs ?? Infinity)
  }

  /** The device the music is on or was on last: {deviceId, deviceName, kind, online, state}. */
  get player() {
    if (this.here) return { deviceId: this.deviceId, state: 'playing', kind: 'web', online: true }
    return this.live?.lastPlayer || null
  }

  // ---- Start, events ----

  async start() {
    this.server = await this.api.get('/server')
    this.api.coverVersion = this.server.covers.version
    this.setLive(await this.api.get('/live'))
    const lease = this.live.queue?.lease
    if (lease?.leaseId && lease.deviceId === this.deviceId) {
      // The page was reloaded or closed while it played, and a page never starts music by itself: say it is paused.
      await this.write('state', { state: 'paused', positionMs: this.live.queue.positionMsAt }, { lease, queueId: this.live.queue.id })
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
      if (e.code === 4001) { // this browser's device connected in another tab
        this.closed = true
        this.halt()
        this.emit('replaced')
        return
      }
      this.wait = Math.min((this.wait || 500) * 2, 60000)
      this.retry = setTimeout(() => this.connect(), this.wait * (0.75 + Math.random() / 2))
      this.emit('change')
      if (e.code === 1008) { // signed out: the 401 leads to the sign-in; or in as someone else, in another tab
        this.api.get('/me').then((me) => me.device?.id === this.deviceId || location.reload(), () => {})
      }
    }
  }

  reconnect() {
    if (this.closed || this.socket?.readyState <= WebSocket.OPEN) return
    this.wait = 0
    this.connect()
  }

  /** Gives the player up before the page goes, or another tab takes over. */
  quit() {
    if (this.closed) return
    this.closed = true
    clearTimeout(this.retry)
    if (this.lease) {
      const position = this.engine.positionMs
      this.write('state', { state: 'paused', positionMs: position }, { keepalive: true, now: true })
      this.halt()
    }
    this.socket?.close(4000, 'quit')
  }

  setLive(live) {
    this.live = live
    this.liveAt = performance.now()
    if (this.here && live.queue?.id === this.queue.id) this.adopt(live.queue)
    this.emit('change')
  }

  event({ id: eventId, type, data, serverTime }) {
    if (eventId > (this.since || 0)) this.since = eventId
    switch (type) {
      case 'hello':
        this.wait = 0
        this.beat(true)
        if (!data.resumed) this.emit('library')
        break
      case 'resync':
        this.emit('library')
        break
      case 'live.updated':
        this.setLive(data)
        break
      case 'queue.command':
        if (!data.expiresAt || data.expiresAt > serverTime) this.carryOut(data)
        break
      case 'command.done':
        this.sent.delete(data.commandId)
        break
      case 'command.failed': {
        if (!this.sent.has(data.commandId)) break
        const name = this.sent.get(data.commandId) || data.by?.deviceName || 'The other device'
        this.sent.delete(data.commandId)
        if (data.reason === 'superseded') break
        this.say(data.reason === 'song_unavailable' ? `${name} couldn’t play that song.`
          : data.reason === 'cannot_play' ? `${name} couldn’t start playback.` : `${name} didn’t respond.`)
        break
      }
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

  // ---- What the user does ----

  toggle() { return this.playing ? this.pause() : this.play() }

  play() {
    if (this.live?.queue?.finished) return this.jump(0) // played to its end: again from the start (§7.7)
    return this.command('play')
  }

  pause() {
    const { here } = this
    if (here) this.engine.pause() // silent at once, also while an order before this one still waits for Segno
    return this.inTurn(() => {
      if (!this.here) return here ? undefined : this.send('/live/command', { action: 'pause' }) // here: paused or taken over meanwhile
      this.engine.pause()
      this.write('state', { state: 'paused', positionMs: this.engine.positionMs })
      this.letGo('paused')
    })
  }

  next() {
    if (!this.here) return this.command('next')
    const i = this.step(this.index, 1, this.queue.repeat === 'all')
    return i >= 0 ? this.playItem(i, 0, 'next') : this.say('That’s the end of the queue.')
  }

  previous() {
    if (!this.here) return this.command('previous')
    const i = this.engine.positionMs > 3000 ? -1 : this.step(this.index, -1)
    return this.playItem(i < 0 ? this.index : i, 0, 'previous')
  }

  seek(positionMs) {
    positionMs = Math.round(positionMs)
    if (!this.here) return this.command('seek', { positionMs })
    this.engine.seek(positionMs)
    this.write('seek', { positionMs })
    this.emit('change')
  }

  /** Plays an item of the live queue. */
  jump(index) {
    if (this.here) return this.playItem(index, 0, 'jump')
    const q = this.live.queue
    return this.playing ? this.command('jump', { index, songId: q.items[index] })
      : this.command('switch', { queueId: q.id, index, positionMs: 0 })
  }

  /** what: albumId, playlistId, artistId, songIds or stationId, with their options (§7.9.5). */
  load(what) { return this.command('load', what) }

  switchTo(queueId) { return this.command('switch', { queueId }) }

  // A late paused write would end the lease that a command gets (§7.9.4), so commands wait for the writes, but not
  // for long: without a connection music must not start minutes after the click.
  async settled() {
    const late = new Promise((_, no) => setTimeout(() => no(new Error('no connection')), 5000))
    await Promise.race([this.writes, late])
  }

  // An order that reads or asks something first must not be overtaken by the next one: a pause right after a play would
  // find nothing to pause.
  inTurn(order) {
    const done = this.orders.then(order).catch((e) => this.problem(e))
    this.orders = done
    return done
  }

  command(action, body = {}) { return this.ask('/live/command', { action, ...body }) }

  transfer(toDeviceId) { return this.ask('/live/transfer', { toDeviceId }) }

  ask(path, body) { return this.inTurn(() => this.send(path, body)) }

  async send(path, body) {
    await this.settled()
    // Another device's failure can come before Segno's answer, so the command is known before it goes out.
    const commandId = id()
    this.sent.set(commandId, '')
    const result = await this.api.request('POST', path, { ...body, commandId }, {}, { signal: AbortSignal.timeout(8000) })
    if (result.outcome !== 'sent') this.sent.delete(commandId)
    else if (result.target && this.sent.has(commandId)) this.sent.set(commandId, result.target.deviceName)
    if (result.outcome === 'play_here') this.playHere(result.queue, result.lease)
    return result
  }

  /** op: append, playNext, insert, remove or move (§7.9.6). Answers whether it was done. */
  async edit(op, body) {
    try {
      const { queue } = await this.api.post('/live/edit', { op, ...body, commandId: id() })
      if (queue && this.here && queue.id === this.queue.id) this.adopt(queue)
      return true
    } catch (e) {
      this.problem(e)
      return false
    }
  }

  problem(e) {
    if (!(e instanceof ApiError)) {
      if (e?.name !== 'AbortError') this.say('Segno can’t be reached.')
      return
    }
    if (e.status === 401) return
    this.say({ empty_queue: 'There is nothing to play.', end_of_queue: 'That’s the end of the queue.', device_offline: 'That device is offline.',
      index_mismatch: 'The queue changed in the meantime. Try again.', nothing_to_play: 'There is nothing to play.',
      not_found: 'That no longer exists.' }[e.code] || 'That didn’t work. Try again.')
  }

  // ---- This browser as the player ----

  /** Plays queue with the lease Segno gave. start: another place than the queue's own; commandId: whose order it is. */
  playHere(queue, lease, start = {}, commandId) {
    if (this.closed || this.stopped.includes(lease.leaseId) || lease.grantedAt < this.lastGrant) return // no longer valid
    this.lastGrant = lease.grantedAt
    const index = start.index ?? queue.currentIndex
    const positionMs = start.positionMs ?? queue.positionMs
    const at = this.engine.positionMs
    const same = this.queue?.id === queue.id && this.engine.song?.id === queue.items[index] && Math.abs(at - positionMs) < (positionMs ? 2000 : 500)
    const going = same && this.here && this.engine.playing && !this.starting
    Object.assign(this, { lease, queue, index })
    this.lastWrite = performance.now()
    this.failures = 0
    if (!going) {
      this.playItem(index, positionMs, 'resume', { commandId, loaded: same })
      return
    }
    this.engine.setGain(this.gain(index))
    this.emit('change')
    if (commandId) this.write('heartbeat', { positionMs: at }, { commandId })
  }

  async playItem(index, positionMs, cause, { commandId, loaded } = {}) {
    const turn = ++this.turn
    const songId = this.queue.items[index]
    this.starting = { songId, positionMs, cause, commandId }
    this.unsaid = null
    if (!loaded && !this.songs.has(songId)) this.engine.stop() // the song before must not end, or fail, as this one
    try {
      await this.need([songId])
    } catch (e) {
      if (turn !== this.turn || !this.here) return
      this.giveUp('cannot_play')
      return this.problem(e)
    }
    if (turn !== this.turn || !this.here) return
    const at = this.indexOf(songId, index) // an edit may have come meanwhile
    if (at < 0) return commandId ? this.giveUp('song_unavailable') : this.playItem(Math.min(index, this.queue.items.length - 1), 0, cause)
    this.index = at
    const song = this.songs.get(songId)
    if (!song) return this.unplayable() // removed or hidden
    if (loaded) this.engine.setGain(this.gain(this.index))
    else this.engine.load(song, positionMs, this.gain(this.index))
    this.emit('change')
    try {
      await this.engine.play()
    } catch (e) {
      if (turn === this.turn && e.name === 'NotAllowedError') this.refused()
      return // anything else was overtaken, or the engine tries again or gives up (onplaying, onerror)
    }
    if (turn === this.turn) this.began()
  }

  // The first sound of a start: only now Segno hears of it, which also confirms a hand-off.
  began() {
    const start = this.starting
    if (!start || !this.here) return
    this.starting = null
    this.failures = 0
    this.unsaid = start
    this.sayStart()
    this.need(this.queue.items.slice(this.index + 1, this.index + 3)).catch(() => {}) // so that the next song starts without a question
  }

  // Tells Segno which song plays. It is repeated until Segno has it: heartbeats carry no song, so plays would count for the
  // one before.
  sayStart() {
    const start = this.unsaid
    if (!start || start.going) return
    start.going = true
    this.write('track', { cause: start.cause, currentIndex: this.index, songId: start.songId, positionMs: this.engine.positionMs, state: 'playing' },
      { commandId: start.commandId }).then((done) => {
      start.going = false
      if (this.unsaid !== start) return
      if (done) this.unsaid = null
      else if (done === false) { // the queue had changed (adopt)
        if ((start.tries = (start.tries || 0) + 1) < 4) this.sayStart()
        else this.unsaid = null
      }
    })
  }

  // The browser lets a page make sound only after a click in it, and the click on Play Here is one. The music stayed where
  // it was.
  refused() {
    this.giveUp('cannot_play')
    this.say('The browser needs a click before it plays.', { label: 'Play Here', act: () => this.transfer(this.deviceId) })
  }

  // Ends a start that made no sound: paused, and the device that asked for it is told why.
  giveUp(error) {
    const { commandId, positionMs = this.engine.positionMs } = this.starting || {}
    this.write('state', { state: 'paused', positionMs }, commandId ? { commandId, error } : {})
    this.halt()
  }

  /** The current song cannot play. lost: there is no connection, so the next one could not either. */
  unplayable(lost = false) {
    if (!this.here) return
    if (this.starting?.commandId) return this.giveUp(lost ? 'cannot_play' : 'song_unavailable')
    const next = this.step(this.index, 1, this.queue.repeat === 'all')
    if (!lost && ++this.failures < 5 && next >= 0) return this.playItem(next, 0, 'auto')
    this.giveUp()
    this.say(lost ? 'Segno can’t be reached.' : 'These songs can’t be played.')
  }

  ended() {
    if (!this.here) return
    if (this.queue.repeat === 'one') return this.playItem(this.index, 0, 'repeat')
    const next = this.step(this.index, 1, this.queue.repeat === 'all')
    if (next >= 0) return this.playItem(next, 0, 'auto')
    this.write('state', { state: 'stopped', finished: true, release: true, positionMs: this.engine.positionMs })
    this.halt('stopped')
  }

  /** The next item in a direction that can play, or -1. */
  step(from, by, wrap = false) {
    const { items, albumIds } = this.queue
    for (let n = 1; n <= items.length; n++) {
      let i = from + by * n
      if (wrap) i = (i + items.length) % items.length
      if (i < 0 || i >= items.length) return -1
      if (!albumIds || albumIds[i]) return i // no album: the song was removed or is hidden
    }
    return -1
  }

  // Lets the lease go: this browser is no longer the player. The live view follows; until then it shows what is known.
  letGo(state) {
    const at = this.engine.positionMs
    const q = this.live?.queue
    if (q?.id === this.queue?.id && state) {
      this.live = { ...this.live, queue: { ...q, now: this.now, currentIndex: this.index, state, positionMs: at, positionMsAt: at, lease: null } }
      this.liveAt = performance.now()
    }
    this.lease = null
    this.turn++
    this.starting = this.unsaid = null
    this.emit('change')
  }

  halt(state = 'paused') {
    this.letGo(state)
    this.engine.stop()
  }

  // Takes over the queue's items after an edit. The song that plays here stays current.
  adopt(queue) {
    if (!this.here || queue.id !== this.queue.id || queue.version <= this.queue.version) return
    const song = this.queue.items[this.index]
    this.queue = queue
    if (queue.items[this.index] === song) {
      this.engine.setGain(this.gain(this.index))
      return
    }
    const index = queue.items[queue.currentIndex] === song ? queue.currentIndex : this.indexOf(song, this.index)
    if (index >= 0) {
      this.index = index
      this.engine.setGain(this.gain(index))
    } else if (queue.items.length) {
      this.playItem(queue.currentIndex, 0, 'resume') // its song was taken out
    } else {
      this.write('state', { state: 'stopped', release: true, positionMs: 0 })
      this.halt('stopped')
    }
  }

  /** Where songId is in the queue, nearest to near, or -1. */
  indexOf(songId, near) {
    let index = -1
    this.queue.items.forEach((x, i) => {
      if (x === songId && (index < 0 || Math.abs(i - near) < Math.abs(index - near))) index = i
    })
    return index
  }

  carryOut(order) {
    const { action, args = {} } = order
    if (action !== 'stop') return this.inTurn(() => this.follow(order))
    if (args.leaseId) this.stopped = [args.leaseId, ...this.stopped].slice(0, 20)
    if (this.here && (!args.leaseId || args.leaseId === this.lease.leaseId)) this.halt()
  }

  // Carries out another device's order. It is done when the start is under way: the next order can end it.
  async follow({ commandId, queueId, action, args = {}, lease, playback }) {
    const read = () => this.api.request('GET', `/queues/${encodeURIComponent(queueId)}`, undefined, {}, { signal: AbortSignal.timeout(8000) })
    if (lease) { // play, load, switch, takeover
      const to = playback || args
      this.playHere(await read(), lease, { index: to.currentIndex ?? to.index, positionMs: to.positionMs }, commandId)
      return
    }
    const mine = () => this.here && queueId === this.queue.id
    if (!mine()) return
    const { positionMs } = this.engine
    switch (action) {
      case 'items':
        this.adopt(await read())
        break
      case 'load':
      case 'switch':
      case 'play': {
        const queue = await read()
        if (mine()) this.playHere(queue, this.lease, action === 'play' ? { index: this.index, positionMs: this.engine.positionMs } : args, commandId)
        break
      }
      case 'pause':
        this.engine.pause()
        this.write('state', { state: 'paused', positionMs }, { commandId })
        this.letGo('paused')
        break
      case 'next': {
        const i = this.step(this.index, 1, this.queue.repeat === 'all')
        if (i >= 0) this.playItem(i, 0, 'next', { commandId })
        else this.write('heartbeat', { positionMs }, { commandId, error: 'song_unavailable' })
        break
      }
      case 'previous': {
        const i = positionMs > 3000 ? -1 : this.step(this.index, -1)
        this.playItem(i < 0 ? this.index : i, 0, 'previous', { commandId })
        break
      }
      case 'seek':
        this.engine.seek(args.positionMs)
        this.write('seek', { positionMs: args.positionMs }, { commandId })
        this.emit('change')
        break
      case 'jump':
        if (args.songId && this.queue.items[args.index] !== args.songId) this.adopt(await read())
        if (mine()) this.playItem(args.index, args.positionMs || 0, 'jump', { commandId })
    }
  }

  // Keeps the lease while this browser plays, or tries to.
  beat(now = false) {
    if (!this.here || this.starting?.commandId) return // the first write of a hand-off says that it plays
    const since = performance.now() - this.lastWrite
    if (this.unsaid && !this.unsaid.going && (now || since >= 5000)) {
      this.sayStart()
    } else if (now || since >= (this.lease.renewMs || 30000)) this.write('heartbeat', { positionMs: this.engine.positionMs })
  }

  /**
   * A playback write (§7.6). Every one goes out after the one before it was answered. Answers true when Segno has it, false
   * when the queue had changed, undefined otherwise.
   */
  write(kind, body, { commandId, error, lease = this.lease, queueId = this.queue?.id, keepalive = false, now = false } = {}) {
    if (!lease) return this.writes
    this.lastWrite = performance.now()
    const headers = { 'Segno-Lease': lease.leaseId, ...(commandId && { 'Segno-Command': commandId }), ...(error && { 'Segno-Command-Error': error }) }
    const send = async (tries = 0) => {
      try {
        await this.api.request('PATCH', `/queues/${encodeURIComponent(queueId)}/playback`, { kind, ...body }, headers, { keepalive })
        return true
      } catch (e) {
        if (!(e instanceof ApiError)) { // no connection: a pause is repeated until Segno has it, the rest the next write says
          if (kind !== 'state' || keepalive || tries > 30) return
          await new Promise((done) => setTimeout(done, 2000))
          return send(tries + 1)
        }
        if (this.lease?.leaseId !== lease.leaseId) return
        if (e.code === 'lease_lost' || e.status === 404) this.halt()
        else if (e.code === 'index_mismatch') {
          this.adopt(e.body.current)
          return false
        }
      }
    }
    this.writes = now ? send() : this.writes.then(() => send())
    return this.writes
  }

  // ReplayGain (§7.9.15): the album's gain inside an album run, else the song's; the peak never passes full scale.
  gain(index) {
    const { items, albumIds = [] } = this.queue
    const rg = this.songs.get(items[index])?.replayGain || {}
    const album = albumIds[index]
    const inRun = !!album && (albumIds[index - 1] === album || albumIds[index + 1] === album)
    const byAlbum = inRun && Number.isFinite(rg.albumGainDb)
    const gain = byAlbum ? rg.albumGainDb : rg.trackGainDb
    const peak = byAlbum ? rg.albumPeak : rg.trackPeak
    if (!Number.isFinite(gain)) return -9
    return peak > 0 ? Math.min(gain, -20 * Math.log10(peak)) : gain
  }

  /** Reads the songs with these ids that are not known yet; answers all known songs. */
  async need(ids) {
    const missing = [...new Set(ids)].filter((x) => x && !this.songs.has(x))
    for (let i = 0; i < missing.length; i += 100) {
      const { items } = await this.api.get('/songs?ids=' + missing.slice(i, i + 100).map(encodeURIComponent).join(','))
      for (const song of items) this.songs.set(song.id, song)
    }
    return this.songs
  }
}
