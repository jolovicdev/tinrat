export class Tinrat {
  #url
  #token
  #session = [...crypto.getRandomValues(new Uint32Array(4))].map(n => n.toString(36)).join('')
  #user // whom the server last knew us as
  #socket
  #ready = false
  #alive = false // whether anything came in since the last #expect
  #closed // the reason, once there is one
  #timer // for the next try, or to check that the connection is alive
  #renewal
  #tries = 0
  #lastID = 0
  #asked = new Map() // id => request without a reply, oldest first
  #watches = new Map() // id => watch
  #owned = new Map() // path => text that sets the field again if the server lost it

  // token is a function that returns a fresh token, or a promise of one.
  constructor(url, token) {
    this.#url = url
    this.#token = token
    this.#connect()
  }

  async get(path, query) {
    query = JSON.parse(JSON.stringify(query ?? {})) // the caller may change theirs before the reply is in
    const reply = await this.#ask({ do: 'get', path, ...query })
    return 'value' in reply ? reply.value : new Map(sorted(Object.entries(reply.result), query))
  }

  // Saves resolve to the revision they are in.
  async set(path, value, { whileConnected = false } = {}) {
    const message = { do: 'set', path, value, whileConnected }
    const restore = whileConnected && encode({ id: ++this.#lastID, ...message, restore: true })
    return (await this.#ask(message, restore)).rev
  }

  async update(path, value) {
    return (await this.#ask({ do: 'update', path, value })).rev
  }

  async delete(path) {
    return (await this.#ask({ do: 'delete', path })).rev
  }

  // Makes all the saves or none, each of them like { do: 'set', path, value }. expect maps paths to the values
  // they must still have, or null for nothing. If one doesn't, nothing is saved and the error's code
  // is 'unexpected' and its path says which.
  async batch(saves, expect) {
    saves = saves.map(save => ({ ...save })) // the caller may change theirs before the reply is in
    // A field that isn't there reads as undefined, and JSON would leave that out.
    expect = [...expect instanceof Map ? expect : Object.entries(expect ?? {})].map(([path, value]) => [path, value ?? null])
    const message = expect.length ? { do: 'batch', saves, expect: Object.fromEntries(expect) } : { do: 'batch', saves }
    return (await this.#ask(message)).rev
  }

  // Calls back with the full result now and after every change: a Map of cards for a folder,
  // the value itself for a card or field. If the watch fails, it calls back with (undefined, error).
  // For a folder there is a third argument, a Map of the cards that are new or different since the last call,
  // with null for those that are gone. It is right after a reconnect too.
  watch(path, query, callback) {
    if (this.#closed) throw this.#closed
    const id = ++this.#lastID
    const text = encode({ id, do: 'watch', path, ...query })
    this.#expect()
    this.#watches.set(id, { text, query: JSON.parse(text), callback, cards: [], waiting: true })
    this.#send(text)
    return () => {
      if (this.#watches.delete(id)) this.#send(encode({ id, do: 'unwatch' }))
    }
  }

  close() {
    this.#end(failure('closed', { code: 'closed' }))
  }

  #end(reason) {
    if (this.#closed) return
    this.#closed = reason
    clearInterval(this.#timer)
    clearTimeout(this.#renewal)
    this.#socket?.close()
    this.#rejectAsked(reason)
    this.#watches.clear()
  }

  #rejectAsked(reason) {
    for (const { sent, do: what, reject } of this.#asked.values()) reject(sent && what !== 'get' ? maybeSaved() : reason)
    this.#asked.clear()
  }

  async #ask(message, restore) {
    if (this.#closed) throw this.#closed
    const id = ++this.#lastID
    const text = encode({ id, ...message })
    if (message.do === 'get') this.#expect()
    return new Promise((resolve, reject) => {
      this.#asked.set(id, { ...message, text, restore, resolve, reject, sent: this.#ready })
      this.#send(text)
    })
  }

  // #saved keeps #owned the same as what the server holds for this session.
  #saved({ do: what, path, restore }, reply) {
    for (const released of reply.released ?? []) this.#release(released)
    if (what !== 'delete' && what !== 'set' || reply.card) return
    this.#release(path)
    if (restore) this.#owned.set(path, restore)
  }

  #release(path) {
    for (const owned of this.#owned.keys()) {
      if (inside(owned, path)) this.#owned.delete(owned)
    }
  }

  #send(text) {
    if (this.#ready) this.#socket.send(text)
  }

  async #hello() {
    try {
      return encode({ id: 0, do: 'hello', token: await this.#token(), session: this.#session })
    } catch (error) {
      console.error('tinrat: no token:', error)
    }
  }

  async #connect() {
    const hello = await this.#hello()
    if (this.#closed) return
    if (!hello) return this.#retry()
    const socket = this.#socket = new WebSocket(this.#url)
    let quiet = 0 // checks since the last message
    socket.onopen = () => socket.send(hello)
    socket.onmessage = event => {
      if (socket !== this.#socket) return
      quiet = 0
      this.#alive = true
      this.#receive(JSON.parse(event.data))
    }
    socket.onclose = () => {
      if (socket === this.#socket) this.#retry()
    }
    // A connection can die without a close event, and browsers hide the server's pings.
    // So ask for something small now and then. Stopping a watch that isn't there will do.
    this.#timer = setInterval(() => {
      // A big result on a slow line only counts once all of it is here.
      if (quiet++ < (this.#alive && this.#loading() ? 8 : 1)) {
        this.#probe()
      } else {
        socket.close()
        this.#retry()
      }
    }, 40000)
  }

  #probe() {
    this.#send(encode({ id: ++this.#lastID, do: 'unwatch' }))
  }

  // #expect goes before a request with a possibly big answer. The probe shows whether the connection still
  // works, because only then it is worth waiting long for the rest.
  #expect() {
    if (this.#loading()) return
    this.#alive = false
    this.#probe()
  }

  #loading() {
    for (const asked of this.#asked.values()) if (asked.do === 'get') return true
    for (const watch of this.#watches.values()) if (watch.waiting) return true
    return false
  }

  // A new token on the same connection keeps the watches going. If this fails, the token expires and
  // the client connects again.
  async #renew() {
    const socket = this.#socket
    const hello = await this.#hello()
    if (hello && socket === this.#socket) this.#send(hello)
  }

  #retry() {
    clearInterval(this.#timer)
    clearTimeout(this.#renewal)
    this.#socket = undefined
    this.#ready = false
    if (this.#closed) return
    // Random, so that clients don't all come back at once after a server restart.
    this.#timer = setTimeout(() => this.#connect(), Math.random() * Math.min(30000, 500 * 2 ** this.#tries++))
  }

  #receive(message) {
    // A renewed token can be for another user, and that takes a new connection.
    if (message.error === 'token expired' || message.error && message.id === 0 && this.#ready) {
      const refused = this.#asked.get(message.id)
      if (refused) refused.sent = false
      this.#socket.close()
      this.#retry()
      return
    }
    if (message.id === 0) {
      if (message.error) return this.#refused(failure(message.error, message))
      if (!this.#ready) this.#resume(message.user)
      // Timers can't wait longer than 2^31 ms.
      this.#renewal = setTimeout(() => this.#renew(), Math.min(Math.max(1000, message.expiresIn * 0.8), 2 ** 31 - 1))
      return
    }
    const watch = this.#watches.get(message.id)
    if (watch) return this.#update(watch, message)
    const asked = this.#asked.get(message.id)
    if (!asked) return
    this.#asked.delete(message.id)
    if (message.error) return asked.reject(failure(message.error, message))
    this.#saved(asked, message)
    asked.resolve(message)
  }

  #refused(error) {
    const watches = [...this.#watches.values()]
    this.#end(error)
    for (const { callback } of watches) callback(undefined, error)
  }

  #resume(user) {
    // What one user asked for must not be done in the name of another.
    if (this.#user !== undefined && this.#user !== user) {
      this.#rejectAsked(failure('the user changed', { code: 'user-changed' }))
      this.#owned.clear()
    }
    this.#user = user
    this.#ready = true
    this.#tries = 0
    this.#alive = false
    this.#probe()
    this.#giveUp()
    // Unanswered saves go last, because they are newer.
    for (const text of this.#owned.values()) this.#send(text)
    for (const asked of this.#asked.values()) {
      asked.sent = true
      this.#send(asked.text)
    }
    for (const watch of this.#watches.values()) this.#restart(watch)
  }

  // A batch that expects something may have been saved without a reply. Sent again, it would fail on its own
  // changes or do them twice. An older save of the same fields can't be sent again either, or it would undo a part.
  // The server ignores the old connection by now, so the app can read what happened.
  #giveUp() {
    const lost = []
    for (const [id, asked] of [...this.#asked].reverse()) {
      if (asked.do === 'get') continue
      const saves = asked.saves ?? [asked]
      if (!(asked.sent && asked.expect) && !saves.some(({ path }) => lost.some(other => inside(path, other) || inside(other, path)))) continue
      lost.push(...saves.map(({ path }) => path))
      for (const { do: what, path } of saves) if (what === 'delete') this.#release(path)
      this.#asked.delete(id)
      asked.reject(maybeSaved())
    }
  }

  #restart(watch) {
    watch.waiting = true
    this.#send(watch.text)
  }

  #update(watch, message) {
    const { query, callback, cards: before } = watch
    if (message.error) {
      this.#watches.delete(message.id)
      return callback(undefined, failure(message.error, message))
    }
    if (message.again) return this.#restart(watch)
    if ('value' in message) {
      watch.waiting = false
      return callback(message.value)
    }
    if (message.result) {
      watch.cards = sorted(Object.entries(message.result), query)
      watch.waiting = false
    } else {
      if (watch.waiting) return
      const cards = new Map(watch.cards)
      for (const name of message.gone ?? []) cards.delete(name)
      for (const [name, card] of Object.entries(message.cards ?? {})) cards.set(name, card)
      const cmp = order(query)
      const next = [...cards].sort(cmp)
      const limit = query?.limit || Infinity
      if (watch.cards.length === limit) {
        // Past the end of a full list there may be cards the server never sent.
        const last = watch.cards.at(-1)
        if (next.length < limit || cmp(next[limit - 1], last) > 0) return this.#restart(watch)
      }
      watch.cards = next.slice(0, limit)
    }
    const result = new Map(structuredClone(watch.cards)) // the next result builds on ours
    callback(result, undefined, changes(new Map(before), watch.cards, result))
  }
}

// The code tells what went wrong, because the text may change.
const failure = (text, { code, path }) => Object.assign(new Error(text), { code, path })

const maybeSaved = () => failure('no reply came, so this may have been saved', { code: 'maybe-saved' })

const inside = (path, outer) => (path + '/').startsWith(outer + '/')

function encode(message) {
  const text = JSON.stringify(message)
  // The server hangs up on a longer message, and then it would be sent again forever.
  if (text.length > 2 ** 21 || text.length * 3 > 2 ** 21 && new Blob([text]).size > 2 ** 21) {
    throw failure('message is over 2 MB', { code: 'message-too-big' })
  }
  return text
}

// changes takes the cards from result, so that the app can do with them what it likes.
function changes(before, after, result) {
  const changed = new Map()
  for (const [name, card] of after) {
    const old = before.get(name)
    before.delete(name)
    // After a reconnect every card is a new object. The server always writes equal cards the same way.
    if (old !== card && JSON.stringify(old) !== JSON.stringify(card)) changed.set(name, result.get(name))
  }
  for (const name of before.keys()) changed.set(name, null)
  return changed
}

const sorted = (cards, query) => [...cards].sort(order(query))

// order compares [name, card] pairs the way the server sorts its keys.
function order({ where, sort, desc } = {}) {
  const field = sort || where?.find(([, op]) => op !== '==')?.[0]
  const parts = field?.split('/')
  // Without an index the server reads whole paths, where a slash follows the name.
  const end = field || where?.length ? '' : '/'
  const at = card => parts.reduce((value, name) => value[name], card)
  const sign = desc ? -1 : 1
  return ([a, cardA], [b, cardB]) =>
    sign * (field && compare(at(cardA), at(cardB)) || compareText(a + end, b + end))
}

const types = ['boolean', 'number', 'string']

function compare(a, b) {
  if (typeof a !== typeof b) return types.indexOf(typeof a) - types.indexOf(typeof b)
  return typeof a === 'string' ? compareText(a, b) : a - b
}

// The server sorts text by code point. < would sort by UTF-16 unit, which puts emoji before some letters.
function compareText(a, b) {
  let i = 0
  while (i < a.length && a[i] === b[i]) i++
  return (a.codePointAt(i) ?? -1) - (b.codePointAt(i) ?? -1)
}
