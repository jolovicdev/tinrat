// Saves, watches and stays online over a connection that keeps dropping. client_test.go runs it.
import assert from 'node:assert/strict'
import { createHmac } from 'node:crypto'
import { setTimeout as sleep } from 'node:timers/promises'
import { Tinrat } from './tinrat.js'

const [url, secret] = process.argv.slice(2)
let tokenLife = 2000

// The client waits up to 30 seconds before it tries again. That is too long here.
const wait = globalThis.setTimeout
globalThis.setTimeout = (f, ms) => wait(f, ms > 2000 ? 500 : ms)

function token(read = ['/'], write = ['/'], life = tokenLife, user = 'test') {
  const body = Buffer.from(JSON.stringify({ user, read, write, expires: new Date(Date.now() + life) })).toString('base64url')
  return body + '.' + createHmac('sha256', secret).update(body).digest('base64url')
}

const pick = list => list[Math.floor(Math.random() * list.length)]
const names = ['a', 'a-b', 'a b', 'ab', '10', '9', '__proto__', '\uffee', '😀', 'x', 'y', 'z']
const queries = [
  ['/users'],
  ['/users', { limit: 3 }],
  ['/users', { limit: 1, desc: true }],
  ['/users', { where: [['city', '==', 'Paris']] }],
  ['/users', { where: [['city', '==', 'Paris']], sort: 'age', limit: 2 }],
  ['/users', { where: [['city', '==', 'Paris']], sort: 'age', desc: true, limit: 4 }],
  ['/users', { where: [['age', '>', 20]], limit: 5 }],
  ['/users/a'],
  ['/users/a/address/zip'],
]

const asObject = cards => Object.fromEntries([...cards].sort())

const saver = new Tinrat(url, async () => token())
const other = new Tinrat(url, () => token())
const online = new Tinrat(url, () => token())
await online.set('/private/leo/online', true, { whileConnected: true })

const seen = queries.map(([path, query], i) => {
  const watch = { path, query }
  const copy = new Map() // follows the changes alone
  watch.stop = (i % 2 ? saver : other).watch(path, query, (result, error, changes) => {
    for (const [name, card] of changes ?? []) {
      assert.notDeepEqual(card, copy.get(name) ?? null, 'nothing changed')
      card ? copy.set(name, structuredClone(card)) : copy.delete(name)
    }
    if (changes) assert.deepEqual(asObject(copy), asObject(result))
    Object.assign(watch, { result, error })
  })
  return watch
})

const model = new Map()
function save(count) {
  return Promise.all(Array.from({ length: count }, () => {
    const name = pick(names)
    const path = '/users/' + name
    if (Math.random() < 0.2) {
      model.delete(name)
      return saver.delete(path)
    }
    if (Math.random() < 0.4 && model.has(name)) {
      const age = pick([1, 20, 30, 'old', '\uffee', '😀', false])
      model.set(name, { ...model.get(name), age })
      return saver.update(path, { age })
    }
    const card = { city: pick(['Paris', 'Rome']), age: Math.floor(Math.random() * 40), address: { zip: pick([1, 2]) } }
    model.set(name, card)
    return saver.set(path, card)
  }))
}

// Every batch counts one up and leaves a note. When a reply got lost, the note tells whether the batch was saved.
let settling = false
let counted = 0
const lost = { saved: 0, not: 0 }
async function count(db, who) {
  for (let i = 0; !settling; i++) {
    const note = `/messages/count/${who}-${i}`
    for (;;) {
      const n = await db.get('/private/count/n')
      try {
        await db.batch([
          { do: 'update', path: '/private/count', value: { n: n + 1 } },
          { do: 'set', path: note, value: { n: n + 1 } },
        ], new Map([['/private/count/n', n], [note, undefined]]))
        break
      } catch (error) {
        if (error.code === 'unexpected') {
          assert.equal(error.path, '/private/count/n')
          continue
        }
        assert.equal(error.code, 'maybe-saved')
        const saved = await db.get(note)
        lost[saved ? 'saved' : 'not']++
        if (saved) break
      }
    }
    counted++
  }
}
const counting = [saver, other, saver, other].map(count)

for (let i = 0; i < 60; i++) {
  await save(20)
  await sleep(50)
}
settling = true
console.log('settling')
tokenLife = 1e6

async function until(check) {
  for (let i = 0; ; i++) {
    try {
      return await check()
    } catch (error) {
      if (i === 200) throw error
      await sleep(50)
    }
  }
}

await Promise.all(counting)
assert.equal(await other.get('/private/count/n'), counted)
assert.equal((await other.get('/messages/count')).size, counted)
assert(lost.saved + lost.not > 0)
await other.delete('/private/count')

// Reconnecting restarts every watch, which hides mistakes in the updates. Go on without it for a while.
for (let i = 0; i < 200; i++) {
  await save(1)
  assert.deepEqual(asObject(await saver.get('/users')), asObject(model))
  for (const watch of seen) {
    const want = await saver.get(watch.path, watch.query)
    await until(() => {
      assert.ifError(watch.error)
      assert.deepEqual(watch.result, want)
      if (want instanceof Map) assert.deepEqual([...watch.result.keys()], [...want.keys()])
    })
  }
}
for (const watch of seen) watch.stop()

let calls = 0
const steady = new Tinrat(url, () => token(['/'], ['/'], 1500))
steady.watch('/private/steady', {}, () => calls++)

await until(async () => assert.equal(await other.get('/private/leo/online'), true))
online.close()
await until(async () => assert.equal(await other.get('/private/leo'), null))

// The token runs out before the last delete, so the client reconnects, well before its session ends.
tokenLife = 500
let tokenTime = 0
const brief = new Tinrat(url, () => sleep(tokenTime).then(() => token()))
await brief.set('/private/a/online', true, { whileConnected: true })
await brief.update('/private/a', { online: 'away' })
await brief.set('/private/b/online', true, { whileConnected: true })
await brief.delete('/private/b')
await assert.rejects(brief.set('/private/a/online', 1n), TypeError)
await assert.rejects(brief.set('/private/a/online', 'x'.repeat(3e6)), { code: 'message-too-big' })
await sleep(600)
await brief.delete('/private/b')
assert.deepEqual(asObject(await brief.get('/private')), { a: { online: 'away' } })

// Now the token takes so long that the session ends. What it still holds has to come back, and nothing else.
await brief.set('/private/d/cursor/x', 1, { whileConnected: true })
await brief.set('/private/d/cursor', { x: 2 }, { whileConnected: false })
await other.delete('/private/d')
await brief.set('/private/a', { city: 'Rome' }) // keeps the held field
const big = 'x'.repeat(1.5e6)
await brief.set('/private/e/online', true, { whileConnected: true })
await assert.rejects(brief.set('/private/e/online', big, { whileConnected: true }), /card is over/)
await brief.set('/private/f/online', true, { whileConnected: true })
const [tooBig, deleted] = await Promise.allSettled([
  brief.set('/private/f/online', big, { whileConnected: true }),
  brief.delete('/private/f/online'),
])
assert.deepEqual([tooBig.status, deleted.status], ['rejected', 'fulfilled'])
tokenTime = 1500
await sleep(600)
await brief.delete('/private/b')
assert.deepEqual(asObject(await brief.get('/private')), { a: { city: 'Rome', online: true }, e: { online: true } })
brief.close()
tokenLife = 1e6

const eager = new Tinrat(url, () => token())
const card = { n: 1 }
const saved = eager.set('/private/c', card)
card.n = 2
await saved
assert.deepEqual(await eager.get('/private/c'), { n: 1 })
eager.close()

// The token was renewed a few times by now, and the watch never had to start again.
assert.equal(calls, 1)
steady.close()

// What the app does with its cards or its query is no business of the client.
const query = { where: [['age', '<', 0]], limit: 2 }
let newest
let last
const messy = other.watch('/users', query, (cards, _, changes) => {
  newest = [...cards.keys()]
  last = asObject(structuredClone(changes))
  for (const card of [...cards.values(), ...changes.values()]) if (card) card.age = new Date()
})
query.limit = 9
for (const [name, age] of [['m1', -5], ['m2', -4], ['m3', -3], ['m0', -6]]) await saver.set('/users/' + name, { age })
await until(() => assert.deepEqual(newest, ['m0', 'm1']))
await saver.delete('/users/m0')
await until(() => assert.deepEqual(newest, ['m1', 'm2']))
await saver.delete('/users/m1')
await until(() => assert.deepEqual(newest, ['m2', 'm3']))
assert.deepEqual(last, { m1: null, m3: { age: -3 } })
messy()
assert.equal((await other.get('/users', { where: null, sort: 'age', limit: 1 })).size, 1)

const reused = { where: [['age', '<', 0]], desc: true }
const answer = other.get('/users', reused)
reused.desc = false
assert.deepEqual([...(await answer).keys()], ['m3', 'm2'])

// The second token is for another user, so the client connects again and asks for a third.
let tokens = 0
let unanswered
const changing = new Tinrat(url, () => {
  if (++tokens === 3) unanswered = assert.rejects(changing.set('/private/late', { n: 1 }), { code: 'user-changed' })
  return token(['/'], ['/'], 1500, tokens === 1 ? 'one' : 'two')
})
await changing.set('/private/one/online', true, { whileConnected: true })
await until(() => assert(unanswered))
await unanswered
await changing.set('/private/two', { n: 2 })
assert.equal(await changing.get('/private/late'), null)
await until(async () => assert.equal(await changing.get('/private/one'), null))
changing.close()

const guest = new Tinrat(url, () => token(['/users/a'], []))
await guest.get('/users/a')
await assert.rejects(guest.get('/users/ab'), { code: 'not-allowed' })
await assert.rejects(guest.set('/users/a', {}), /not allowed/)
const refused = await new Promise(resolve => guest.watch('/users', {}, (_, error) => resolve(error)))
assert.equal(refused.code, 'not-allowed')

const stranger = new Tinrat(url, () => 'nonsense')
const unknown = new Promise(resolve => stranger.watch('/users', {}, (_, error) => resolve(error)))
await assert.rejects(stranger.get('/users/a'), /bad token/)
assert.equal((await unknown).code, 'bad-token')

await assert.rejects(other.set('/private/e/online', 'ж'.repeat(1_050_000)), { code: 'message-too-big' })
await assert.rejects(other.set('/private/e/online', '😀'.repeat(1_050_000)), { code: 'message-too-big' })
await assert.rejects(other.set('/private/e/online', '€'.repeat(699_000)), /card is over/)
await assert.rejects(other.set('/private/e/online', '€'.repeat(698_000)), { code: 'card-too-big' })

for (const db of [saver, other, guest]) db.close()
await assert.rejects(saver.get('/users'), { code: 'closed' })

// A late message from a replaced socket must not reset liveness for the new socket.
const realWebSocket = globalThis.WebSocket
const realSetInterval = globalThis.setInterval
const realClearInterval = globalThis.clearInterval
const sockets = []
const ticks = []
const cleared = []
globalThis.WebSocket = class {
  closed = false
  constructor() { sockets.push(this) }
  send() {}
  close() { this.closed = true }
}
globalThis.setInterval = f => ({ id: ticks.push(f) })
globalThis.clearInterval = h => h?.id === undefined ? realClearInterval(h) : cleared.push(h)
let staleClient
let batchClient
try {
  staleClient = new Tinrat('ws://unused', () => 'tok')
  await until(() => assert.equal(sockets.length, 1))
  const [first] = sockets
  first.onopen()
  first.onmessage({ data: JSON.stringify({ id: 0, user: 'test', expiresIn: 60000 }) })
  staleClient.get('/users').catch(() => {})
  first.onclose()
  await until(() => assert.equal(sockets.length, 2))
  const [, second] = sockets
  second.onopen()
  second.onmessage({ data: JSON.stringify({ id: 0, user: 'test', expiresIn: 60000 }) })
  first.onmessage({ data: JSON.stringify({ id: 999 }) })
  ticks[1]()
  ticks[1]()
  assert.equal(second.closed, true)
  assert.equal(cleared.some(h => h?.id === 1), true)
  assert.equal(cleared.some(h => h?.id === 2), true)

  // What the client does with batches that got no reply.
  staleClient.close()
  sockets.length = 0
  const texts = []
  globalThis.WebSocket.prototype.send = text => texts.push(JSON.parse(text))
  const connected = async count => {
    await until(() => assert.equal(sockets.length, count))
    texts.length = 0
    const socket = sockets.at(-1)
    socket.receive = message => socket.onmessage({ data: JSON.stringify(message) })
    socket.receive({ id: 0, user: 'test', expiresIn: 60000 })
    return socket
  }
  const resent = () => texts.filter(text => text.do !== 'unwatch').map(text => text.path ?? text.saves[0].path)
  const write = (path, what = 'set') => [{ do: what, path, value: 1 }]
  batchClient = new Tinrat('ws://unused', () => 'tok')
  const socket = await connected(1)
  for (const path of ['/a/1/x', '/a/2/x', '/a/3/x']) {
    const held = batchClient.set(path, 1, { whileConnected: true })
    socket.receive({ id: texts.at(-1).id, ok: true })
    await held
  }
  const released = batchClient.batch(write('/a/1/x'))
  socket.receive({ id: texts.at(-1).id, ok: true, released: ['/a/1/x'] })
  await released
  batchClient.set('/b/before', 1).catch(() => {})
  const failed = [
    batchClient.set('/c/1/other', 0), // only the next one is in its way
    batchClient.set('/c/1', { state: 'checking', other: 1 }),
    batchClient.set('/c/1/state', 'ready'),
    batchClient.batch([...write('/a/2', 'delete'), ...write('/c/1/state')], { '/a/2/x': undefined }),
    batchClient.batch(write('/a/3'), { '/a/3/y': null }),
  ].map(save => assert.rejects(save, { code: 'maybe-saved' }))
  assert.deepEqual(texts.at(-2).expect, { '/a/2/x': null })
  batchClient.batch(write('/a/3/y'), {}).catch(() => {})
  batchClient.batch(write('/b/resent')).catch(() => {})
  const refused = batchClient.batch(write('/b/refused'), { '/b/refused': null })
  socket.receive({ id: texts.at(-1).id, error: 'token expired' })
  batchClient.batch(write('/b/later'), { '/b/later': null }).catch(() => {})
  await connected(2)
  await Promise.all(failed)
  assert.deepEqual(resent(), ['/a/3/x', '/b/before', '/a/3/y', '/b/resent', '/b/refused', '/b/later'])
  sockets.at(-1).onclose()
  await Promise.all([assert.rejects(refused, { code: 'maybe-saved' }), connected(3)])
  assert.deepEqual(resent(), ['/a/3/x', '/b/before', '/a/3/y', '/b/resent'])

  // The server refused the first save, but the second came after a new token and may be there.
  const overtaken = [
    batchClient.set('/d/1/state', 'queued'),
    batchClient.batch(write('/d/1/state'), { '/d/1/state': null }),
  ].map(save => assert.rejects(save, { code: 'maybe-saved' }))
  sockets.at(-1).receive({ id: texts.at(-2).id, error: 'token expired' })
  await connected(4)
  await Promise.all(overtaken)
  assert.deepEqual(resent(), ['/a/3/x', '/b/before', '/a/3/y', '/b/resent'])
  const closing = [
    assert.rejects(batchClient.set('/e/1', 1), { code: 'maybe-saved' }),
    assert.rejects(batchClient.get('/e/1'), { code: 'closed' }),
  ]
  batchClient.close()
  await Promise.all(closing)
} finally {
  staleClient?.close()
  batchClient?.close()
  globalThis.WebSocket = realWebSocket
  globalThis.setInterval = realSetInterval
  globalThis.clearInterval = realClearInterval
}
