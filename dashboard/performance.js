import { api, bytes, el, every, millis, number } from './util.js'

const keep = 300 // samples, one a second
const maxCached = 64 * 2 ** 20

const count = (title, read, write = number) => ({ title, write, lines: [{ read, write }] })
const time = (title, timing) => ({
  title,
  write: millis,
  lines: [
    { name: 'typical', read: s => timing(s).count ? timing(s).typical : null, write: millis },
    { name: 'slowest 1%', read: s => timing(s).count ? timing(s).slow : null, write: millis },
  ],
})

const first = [
  count('Saves a second', s => s.saves.count),
  time('Time to save', s => s.saves),
  count('Updates sent a second', s => s.sent),
  count('Waiting for the writer', s => s.waiting),
]
const others = [
  count('Reads a second', s => s.reads.count),
  time('Time to read', s => s.reads),
  count('Connections', s => s.clients),
  count('Disk', s => s.disk, bytes),
  count(`Card cache, up to ${bytes(maxCached)}`, s => s.cached, bytes),
]

// performance shows the last five minutes. All charts share one time line, so pointing at one reads them all.
export function performance(main) {
  const when = el('p', { className: 'note' })
  const charts = [...first, ...others].map(chart)
  const group = some => el('div', { className: 'charts' }, ...some.map(c => c.node))
  main.append(
    el('div', { className: 'title' }, el('div', {}, el('h1', { textContent: 'Performance' }), when)),
    group(charts.slice(0, first.length)),
    el('details', {}, el('summary', { textContent: 'Reads, connections, disk and cache' }), group(charts.slice(first.length))),
  )

  let samples = []
  let picked // time of the sample being pointed at, undefined for the newest

  for (const { plot } of charts) {
    plot.onpointermove = event => {
      const box = plot.getBoundingClientRect()
      if (samples.length) pick(samples.at(-1).at - (box.right - event.clientX) / box.width * spanOf(samples))
    }
    plot.onpointerleave = () => pick(undefined)
    plot.onkeydown = event => {
      const step = { ArrowLeft: -1, ArrowRight: 1 }[event.key]
      if (!step || !samples.length) return
      event.preventDefault()
      const i = samples.indexOf(current()) + step
      pick(i >= samples.length - 1 ? undefined : samples[Math.max(0, i)].at)
    }
  }

  return every(2000, async () => {
    const after = samples.at(-1)?.at ?? 0
    samples = [...samples, ...await api(`api/samples?after=${after}`)].slice(-keep)
    show()
  })

  function pick(at) {
    picked = at
    show()
  }

  function current() {
    if (picked === undefined) return samples.at(-1)
    return samples.reduce((best, s) => Math.abs(s.at - picked) < Math.abs(best.at - picked) ? s : best)
  }

  function show() {
    if (!samples.length) return
    const now = current()
    when.textContent = picked === undefined ? 'Point at a chart to go back in time' : `At ${new Date(now.at).toLocaleTimeString()}`
    for (const { draw } of charts) draw(samples, now, picked !== undefined)
  }
}

// spanOf is the time that the charts cover, in milliseconds. It grows after a start until all samples are in.
const spanOf = samples => Math.max(60000, samples.at(-1).at - samples[0].at)

function chart({ title, lines, write }) {
  const values = lines.map(() => el('b'))
  const start = el('small')
  const top = el('small')
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg')
  svg.setAttribute('viewBox', '0 0 100 100')
  svg.setAttribute('preserveAspectRatio', 'none')
  svg.setAttribute('aria-hidden', 'true')
  const paths = lines.map(() => svg.appendChild(document.createElementNS(svg.namespaceURI, 'path')))
  const cursor = el('div', { className: 'cursor' })
  const plot = el('div', { className: 'plot', tabIndex: 0 }, svg, cursor)
  plot.setAttribute('role', 'group')
  plot.setAttribute('aria-label', `${title}, the last five minutes. Left and right arrow keys go through time.`)
  const node = el('section', { className: 'chamber' },
    el('h2', { textContent: title }),
    el('p', {}, ...lines.map(({ name = '' }, i) => el('span', {}, values[i], el('small', { textContent: name })))),
    plot,
    el('div', { className: 'scale' }, start, top, el('small', { textContent: 'now' })))

  function draw(samples, now, pointing) {
    const end = samples.at(-1).at
    const span = spanOf(samples)
    const x = at => 100 + (at - end) / span * 100
    start.textContent = `${Math.round(span / 60000)} min ago`
    const highest = Math.max(...samples.flatMap(s => lines.map(({ read }) => read(s) ?? 0)))
    top.textContent = highest ? `highest ${write(highest)}` : ''
    cursor.hidden = !pointing
    cursor.style.left = `${x(now.at)}%`
    lines.forEach(({ read, write }, i) => {
      const value = read(now)
      values[i].textContent = value === null ? 'none' : write(value)
      let path = '', last = -Infinity
      for (const s of samples) {
        const v = read(s)
        if (v === null) continue
        // After a gap in time there is nothing to connect to.
        path += `${s.at - last > 2500 ? 'M' : 'L'}${x(s.at).toFixed(2)} ${(98 - 96 * v / (highest || 1)).toFixed(1)}`
        last = s.at
      }
      paths[i].setAttribute('d', path)
    })
  }
  return { node, plot, draw }
}
