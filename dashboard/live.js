import { chance, colors, drawRat, fit, ratHeight, ratLength, unit } from './scene.js'
import { api, dataLink, el, every, number, plural } from './util.js'

const fewQueries = 7
const fewUsers = 6
const fewRequests = 6

// In units.
const shaft = 16 // width
const tunnel = 16 // height
const firstEyes = 26
const eyesApart = 8
const speed = 190 // a second

const rest = 2500 // ms between two rats in one tunnel
const awake = 1300 // ms that eyes stay wide open
const drowsy = 3200
const calm = matchMedia('(prefers-reduced-motion: reduce)')

// live draws every query as a tunnel. The eyes in it are the clients that share the query, and a rat brings them each update.
export function live(main) {
  const title = el('h1')
  const note = el('p', { className: 'note' })
  const pause = el('button', { textContent: 'Pause', className: 'quiet' })
  const walls = el('canvas')
  const life = el('canvas')
  const list = el('div', { className: 'tunnels' })
  const burrow = el('div', { className: 'burrow' }, walls, life, list)
  const more = el('button', { className: 'more', onclick: () => { all = !all; show(view) } })
  const users = el('ul')
  const usersTitle = el('h2')
  const requests = el('ul')
  main.append(
    el('div', { className: 'title' }, el('div', {}, title, note), pause),
    burrow, more,
    el('div', { className: 'chamber pair' },
      el('section', {}, usersTitle, users),
      el('section', {}, el('h2', { textContent: 'Latest requests' }), requests)),
  )

  const rows = new Map() // query as text => row
  let view
  let all = false
  let paused = false
  let share = 1 // how many clients one pair of eyes stands for
  let pen
  let frame

  pause.onclick = () => {
    paused = !paused
    pause.textContent = paused ? 'Resume' : 'Pause'
  }
  const resized = new ResizeObserver(dig)
  resized.observe(burrow)
  const stopPolling = every(1000, async () => {
    const next = paused || await api('api/activity')
    if (!paused) show(view = next)
  })
  return () => { stopPolling(); resized.disconnect(); cancelAnimationFrame(frame) }

  function show({ queries, queryCount, watchCount, latest, users: people, userCount, recent }) {
    title.textContent = watchCount
      ? `${plural(watchCount, 'watcher')} on ${plural(queryCount, 'query', 'queries')}`
      : 'Nobody is watching yet'
    showQueries(queries ?? [])
    note.textContent = watchCount
      ? `${plural(latest.saves.count, 'save')} in, ${plural(latest.sent, 'update')} out in the last second. A pair of eyes is ${plural(share, 'watcher')}.`
      : 'When a client watches a path or a filter, a tunnel opens here.'
    more.hidden = !(queries?.length > fewQueries)
    more.textContent = all ? 'Show fewer' : `Show ${queries?.length - fewQueries} more`

    usersTitle.textContent = userCount ? `Newest of ${plural(userCount, 'user')}` : 'No users connected'
    users.replaceChildren(...(people ?? []).slice(0, fewUsers).map(({ user, watches }) => line(user, plural(watches, 'watch', 'watches'))))
    requests.replaceChildren(...recent.slice(-fewRequests).reverse().map(({ user, do: what, path }) => line(`${what} ${path}`, user)))
  }

  function showQueries(queries) {
    const now = window.performance.now()
    const kept = queries.map(query => {
      const filter = describe(query)
      const key = `${query.path} ${filter}`
      const row = rows.get(key) ?? newRow(query, filter, now)
      const news = Math.max(0, query.updates - row.updates)
      row.rate += (news / Math.max(1, (now - row.at) / 1000) - row.rate) * 0.3
      Object.assign(row, { updates: query.updates, at: now, watches: query.watches })
      row.count.textContent = `${number(query.watches)} watching`
      row.pace.textContent = row.rate < 0.05 ? 'quiet' : `${row.rate < 10 ? row.rate.toFixed(1) : number(row.rate)} a second`
      if (news && !row.left && now > row.idleSince + rest) row.left = now + 700 * Math.random()
      return [key, row]
    })
    rows.clear()
    for (const [key, row] of kept) rows.set(key, row)
    const nodes = shown().map(row => row.node)
    if (nodes.length !== list.children.length || nodes.some((node, i) => node !== list.children[i])) {
      list.replaceChildren(...nodes)
      dig()
    }
    countEyes()
    cancelAnimationFrame(frame)
    frame = requestAnimationFrame(draw)
  }

  function shown() {
    return [...rows.values()].slice(0, all ? undefined : fewQueries)
  }

  function countEyes() {
    const room = Math.max(1, Math.floor((life.width - firstEyes - 8) / eyesApart))
    const most = Math.max(...shown().map(row => row.watches), 1)
    const shares = [1, 2, 5].flatMap(n => [0, 1, 2, 3, 4, 5].map(zeros => n * 10 ** zeros)).sort((a, b) => a - b)
    share = shares.find(n => most / n <= room) ?? shares.at(-1)
    for (const row of rows.values()) row.eyes = Math.min(room, Math.ceil(row.watches / share))
  }

  // dig draws the shaft and the tunnels, which only change with the list and the size of the page.
  function dig() {
    const visible = shown()
    burrow.hidden = !visible.length
    if (!visible.length) return
    const ground = fit(walls, burrow.clientWidth, burrow.clientHeight)
    pen = fit(life, burrow.clientWidth, burrow.clientHeight)
    for (const row of visible) row.top = Math.round(row.node.lastChild.offsetTop / unit)
    const bottom = visible.at(-1).top + tunnel
    const right = walls.width
    // Each edge is uneven by a pixel here and there.
    const carve = (x, y, w, h, color) => { ground.fillStyle = color; ground.fillRect(x, y, w, h) }
    const corner = [4, 2, 1, 1]
    for (const { top } of visible) {
      for (let y = 0; y < tunnel; y++) {
        const inset = corner[Math.min(y, tunnel - 1 - y)] ?? 0
        carve(0, top + y, right - inset, 1, colors.dark)
      }
      for (let x = shaft; x < right - 5; x++) {
        if (chance(x >> 2, top) < 0.2) carve(x, top - 1, 1, 1, colors.dark)
        if (chance(x >> 1, top + 1) < 0.35) carve(x, top + tunnel - 1, 1, 1, colors.floor)
      }
      carve(shaft, top + tunnel, right - shaft - 4, 1, colors.rim)
    }
    for (let y = 0; y < bottom; y++) {
      const inset = corner[bottom - 1 - y] ?? 0
      carve(inset, y, shaft - inset, 1, colors.dark)
      if (inset === 0 && chance(y >> 2, 3) < 0.2) carve(-1, y, 1, 1, colors.dark)
    }
    countEyes()
    cancelAnimationFrame(frame)
    frame = requestAnimationFrame(draw)
  }

  function draw(now) {
    if (!pen) return
    pen.clearRect(0, 0, life.width, life.height)
    let moving = false
    for (const row of shown()) {
      if (row.left && now >= row.left) {
        if (calm.matches) {
          row.woke.fill(now, 0, row.woke.length = row.eyes)
          finish(row, now)
        } else run(row, now)
      }
      for (let i = 0; i < row.eyes; i++) {
        const x = firstEyes + i * eyesApart
        const since = now - (row.woke[i] ?? -Infinity)
        if (since < drowsy) moving = true
        pen.fillStyle = since < awake ? '#e6ee95' : since < drowsy ? '#9da565' : '#59623f'
        const tall = since < drowsy ? 2 : 1
        pen.fillRect(x, row.top + 5 - tall, 1, tall)
        pen.fillRect(x + 3, row.top + 5 - tall, 1, tall)
      }
      if (row.left) moving = true
    }
    if (moving) frame = requestAnimationFrame(draw)
  }

  // run draws the rat of a tunnel where it is by now, and wakes the eyes it passes.
  function run(row, now) {
    const way = (now - row.left) / 1000 * speed
    const step = Math.floor(way / 7) % 2
    const floor = row.top + tunnel - 1
    const down = floor // way down, until its nose is on the floor
    if (way < down) {
      drawRat(pen, (shaft - ratHeight) / 2, way - ratLength, step, true)
      return
    }
    const x = way - down - ratLength / 2
    if (x > life.width) {
      finish(row, now)
      return
    }
    // It runs out of the dark on the left and into the dark on the right.
    pen.save()
    pen.beginPath()
    pen.rect(1, row.top, life.width - 3, tunnel)
    pen.clip()
    drawRat(pen, x, floor - ratHeight, step)
    pen.restore()
    const nose = x + ratLength
    for (let i = 0; i < row.eyes; i++) {
      const eyes = firstEyes + i * eyesApart
      if (eyes <= nose && eyes > x) row.woke[i] = now
    }
  }

  function finish(row, now) {
    row.left = 0
    row.idleSince = now
  }
}

function newRow(query, filter, at) {
  const count = el('span')
  const pace = el('span')
  const node = el('a', { href: dataLink(query.path, query) },
    el('p', {}, el('b', { textContent: query.path }), el('small', { textContent: filter }), count, pace), el('div'))
  return { node, count, pace, updates: query.updates, rate: 0, at, left: 0, idleSince: -Infinity, woke: [] }
}

const line = (what, about) => el('li', {}, el('span', { textContent: what, title: what }), el('small', { textContent: about }))

function describe({ where, sort, desc, limit }) {
  const parts = (where ?? []).map(([field, op, value]) => `${field} ${op} ${JSON.stringify(value)}`)
  if (sort) parts.push(`by ${sort}`)
  if (desc) parts.push('last first')
  if (limit) parts.push(`top ${number(limit)}`)
  return parts.join(', ')
}
