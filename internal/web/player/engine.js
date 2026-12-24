// The sound: plays one song at a time in the browser. This is the one part another shell replaces (a desktop player's own
// engine): the class's public methods and the callbacks onplaying, onpaused, onended, onblocked and onerror(lost) are all
// the rest of the player uses.

const TYPES = {
  flac: 'audio/flac', mp3: 'audio/mpeg', aac: 'audio/mp4; codecs="mp4a.40.2"', alac: 'audio/mp4; codecs="alac"',
  opus: 'audio/ogg; codecs="opus"', vorbis: 'audio/ogg; codecs="vorbis"', pcm: 'audio/wav',
}
const SILENCE = 'data:audio/wav;base64,UklGRrQBAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YZABAACA' + 'gICA'.repeat(133) + '' // 50 ms
const OPUS = 192000

const IOS = /iP(hone|ad|od)/.test(navigator.userAgent) || (navigator.platform === 'MacIntel' && navigator.maxTouchPoints > 1)

export class BrowserEngine {
  /** stream(songId, {opus, offsetMs}) gives the address of a song's audio; reachable() says whether the server answers. */
  constructor(stream, reachable) {
    this.stream = stream
    this.reachable = reachable
    this.audio = new Audio()
    this.audio.preload = 'auto'
    this.song = null
    this.base = 0 // the song's position at the start of what is loaded (a transcode from an offset)
    this.opus = 0 // the bit rate of what is loaded, 0 for the stored file
    this.quality = 0 // the bit rate asked for by the user, 0 for the stored file where the browser can play it
    this.volume = 1
    this.gainDb = 0
    this.loading = false // from open() until the browser knows what it got: events and times before that are the last song's
    this.at = 0 // where the loading one starts
    this.wanted = false // it should sound: play() was asked for, and no pause since
    this.tries = 0 // turns of loading again after an error
    this.onplaying = this.onpaused = this.onended = this.onblocked = this.onerror = () => {}
    const { audio } = this
    audio.addEventListener('loadedmetadata', () => {
      if (!this.loading || !this.song) return
      this.loading = false
      if (!this.base && this.at > 0) audio.currentTime = this.at / 1000
    })
    audio.addEventListener('playing', () => {
      if (!this.song || this.loading) return
      this.tries = 0
      this.onplaying()
    })
    audio.addEventListener('ended', () => this.song && !this.loading && this.onended())
    audio.addEventListener('pause', () => this.song && !this.loading && audio.paused && !audio.ended && this.onpaused())
    audio.addEventListener('error', () => this.song && this.wanted && this.failed()) // after a pause, play() loads again
  }

  /** iPhone and iPad let no page set the volume. */
  get hasVolume() { return !IOS }

  /** Browsers play sound only after a click or key in the page. Call it in one: it frees the player for later starts. */
  unlock() {
    if (this.unlocked) {
      this.context?.resume()
      return
    }
    this.unlocked = true
    this.connect()
    if (!this.song) {
      this.audio.src = SILENCE
      this.audio.play().catch(() => {})
    }
  }

  // Volume and ReplayGain go through Web Audio, which can also raise a quiet album. iOS stops such sound when the screen
  // locks, so there the element plays alone, at the system's volume and without gain.
  connect() {
    if (IOS || !window.AudioContext) return
    this.context = new AudioContext({ latencyHint: 'playback' })
    this.gain = this.context.createGain()
    this.context.createMediaElementSource(this.audio).connect(this.gain).connect(this.context.destination)
    this.context.resume()
    this.applyVolume()
  }

  canPlayFile(song) {
    const type = TYPES[song.file?.codec]
    return !!type && this.audio.canPlayType(type) !== ''
  }

  load(song, positionMs, gainDb) {
    this.opus = this.quality || (this.canPlayFile(song) ? 0 : OPUS)
    this.song = song
    this.tries = 0
    this.gainDb = gainDb
    this.applyVolume()
    this.open(positionMs)
  }

  open(positionMs) {
    clearTimeout(this.timer)
    this.turn = (this.turn || 0) + 1
    this.loading = true
    this.at = positionMs
    // A transcode that is still being made cannot be sought in, so it starts at the place itself.
    this.base = this.opus ? positionMs : 0
    this.audio.src = this.stream(this.song.id, { opus: this.opus, offsetMs: this.base })
  }

  /** Rejects when the browser refuses to start sound (no click in the page yet). */
  play() {
    this.wanted = true
    this.context?.resume()
    if (this.audio.error) this.open(this.positionMs)
    return this.audio.play()
  }

  pause() {
    this.wanted = false
    clearTimeout(this.timer)
    this.turn++
    this.audio.pause()
  }

  stop() {
    this.pause()
    this.song = null
    this.audio.removeAttribute('src')
    this.audio.load()
  }

  seek(positionMs) {
    if (!this.song) return
    if (!this.opus && this.loading) this.at = positionMs
    else if (!this.opus || (!this.loading && this.base === 0 && Number.isFinite(this.audio.duration))) this.audio.currentTime = positionMs / 1000
    else {
      const playing = !this.audio.paused
      this.open(positionMs)
      if (playing) this.play().catch(() => {})
    }
  }

  get playing() { return !!this.song && !this.audio.paused && !this.audio.ended }

  get positionMs() {
    if (!this.song) return 0
    if (this.loading) return this.at
    return Math.min(this.base + Math.round(this.audio.currentTime * 1000), this.song.durationMs || Infinity)
  }

  setVolume(volume) {
    this.volume = volume
    this.applyVolume()
  }

  setGain(gainDb) {
    this.gainDb = gainDb
    this.applyVolume()
  }

  applyVolume() {
    const level = this.volume ** 2 * 10 ** (this.gainDb / 20) // squared: the slider's steps sound even
    if (this.gain) this.gain.gain.value = level
    else this.audio.volume = Math.min(1, level)
  }

  // Without a connection the song is tried again for a minute; a file the browser cannot decode after all, once as Opus.
  async failed() {
    const { turn } = this
    const at = this.positionMs
    const online = await this.reachable()
    if (turn !== this.turn || !this.song) return // paused, or another song meanwhile
    const again = () => {
      this.open(at)
      this.play().catch((e) => e.name === 'NotAllowedError' && this.onblocked())
    }
    if (!online || this.audio.error?.code === MediaError.MEDIA_ERR_NETWORK) {
      if (++this.tries > 6) this.onerror(true)
      else this.timer = setTimeout(again, Math.min(1000 * 2 ** this.tries, 16000))
    } else if (!this.opus) {
      this.opus = OPUS
      again()
    } else {
      this.onerror(false)
    }
  }
}
