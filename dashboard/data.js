import { menu } from './menu.js'
import { Tinrat } from './tinrat.js'
import { api, dataLink, el, number } from './util.js'

const page = 100
const mostCards = 1000 // the server cuts longer lists only once
const mostColumns = 7
const pageOfFolders = 200
const ranges = [['>', '>'], ['>=', '≥'], ['<', '<'], ['<=', '≤']]

// data shows folders, the cards in one, and one card. The address says which, so links and the back button work.
export function data(main) {
  const db = new Tinrat(new URL('db', location.href.replace(/^http/, 'ws')), () => api('api/token'))
  const folders = el('nav', { className: 'folders chamber', ariaLabel: 'Folders' })
  const path = el('input', { name: 'path', spellcheck: false, autocomplete: 'off', placeholder: '/folder/card', ariaLabel: 'Path' })
  const go = el('form', { className: 'path' }, path)
  const filter = el('form', { className: 'filter' })
  const status = el('p', { className: 'note', role: 'status' })
  const table = el('table')
  const more = el('button', { textContent: `Show ${page} more`, hidden: true, className: 'quiet' })
  const card = el('aside', { hidden: true, className: 'chamber' })
  main.append(folders, el('section', { className: 'cards chamber' }, go, filter, status, el('div', { className: 'scroll' }, table), more), card)

  let schema = []
  let shown = {} // what the watches are on
  let stopCards = () => {}
  let stopCard = () => {}
  let rows = new Map() // name => row in the table
  let columns = []

  go.onsubmit = event => {
    event.preventDefault()
    location.hash = dataLink('/' + path.value.split('/').filter(Boolean).join('/'))
  }
  filter.onsubmit = event => event.preventDefault()
  more.onclick = () => watchCards(shown.limit + page)
  addEventListener('hashchange', follow)
  api('api/server').then(view => {
    schema = view.folders.map(({ pattern, indexes }) => ({ pattern, names: pattern.split('/').slice(1), indexes: indexes.map(x => x.fields) }))
    folders.append(...schema.map(folder => folder.pattern.includes('*') ? group(folder) : folderLink(folder.pattern, folder.pattern)))
    follow()
  }, error => { status.textContent = error.message })
  return () => { removeEventListener('hashchange', follow); db.close() }

  function follow() {
    const [, address, rest] = location.hash.match(/^#\/data([^?]*)\??(.*)/) ?? []
    if (address === undefined) return
    const names = address.split('/').slice(1).map(decodeURIComponent).filter(Boolean)
    const place = locate(names)
    path.value = names.length ? '/' + names.join('/') : ''
    if (!place) {
      closeCards()
      closeCard()
      status.textContent = names.length ? `No folder in the schema holds ${path.value}.` : 'Pick a folder, or type a path and press Enter.'
      return
    }
    const asked = rest ? JSON.parse(decodeURIComponent(rest)) : {}
    const query = JSON.stringify(asked)
    if (shown.dir !== place.dir || shown.query !== query) {
      closeCards()
      shown = { ...place, query, asked }
      showFilter()
      watchCards(page)
    }
    for (const link of folders.querySelectorAll('a')) link.toggleAttribute('aria-current', link.title === place.dir)
    if (place.card === undefined) closeCard()
    else openCard(place)
    markRow(place.card)
  }

  // locate cuts a path up the way the server does.
  function locate(names) {
    const folder = schema.find(({ names: own }) => own.length <= names.length && own.every((name, i) => name === '*' || name === names[i]))
    if (!folder) return
    const depth = folder.names.length
    return { folder, dir: '/' + names.slice(0, depth).join('/'), card: names[depth], field: names.slice(depth + 1).join('/') }
  }

  function folderLink(dir, textContent) {
    return el('a', { href: dataLink(dir), textContent, title: dir })
  }

  // group lists the folders that a pattern matches, a page at a time.
  function group({ pattern }) {
    const list = el('div')
    const next = el('button', { textContent: 'Show more', hidden: true, className: 'quiet' })
    const load = async () => {
      const after = list.lastChild?.title ?? ''
      const dirs = await api('api/folders?' + new URLSearchParams({ pattern, after }))
      list.append(...dirs.map(dir => folderLink(dir, dir.slice(pattern.indexOf('*')))))
      next.hidden = dirs.length < pageOfFolders
      if (!list.children.length) list.textContent = 'No cards in here yet'
      for (const link of list.querySelectorAll('a')) link.toggleAttribute('aria-current', link.title === shown.dir)
    }
    next.onclick = load
    const node = el('details', {}, el('summary', { textContent: pattern }), list, next)
    node.ontoggle = () => { if (node.open && !list.childNodes.length) load() }
    node.open = true
    return node
  }

  // showFilter offers the indexes, because a filter only works with the exact fields of one.
  function showFilter() {
    const { folder, dir, asked } = shown
    const where = asked.where ?? []
    const fields = asked.index ?? [...new Set([...where.map(([field]) => field), ...asked.sort ? [asked.sort] : []])]
    const index = folder.indexes.findIndex(names => names.join() === fields.join())
    const choice = menu(['name', ...folder.indexes.map(names => names.join(', '))].map(text => [text, text]), index + 1, 'Index')
    choice.onchange = () => { location.hash = dataLink(dir, { index: folder.indexes[choice.selectedIndex - 1] }) }
    const order = menu([[false, 'Ascending'], [true, 'Descending']], asked.desc ? 1 : 0, 'Order')
    const last = fields.at(-1)
    const input = (name, value) => el('input', { className: 'field', value: write(value), placeholder: 'value', spellcheck: false, ariaLabel: name })
    const equal = fields.slice(0, -1).map(field => ({ field, input: input(field, where.find(([name]) => name === field)?.[2]) }))
    const limits = [['any', 'any'], ['no upper limit', 'and…']].map(([empty, text], i) => {
      const [, operator, value] = where.filter(([field]) => field === last)[i] ?? []
      const options = [[empty, text], ...i ? [] : [['==', '=']], ...ranges]
      return {
        operator: menu(options, Math.max(0, options.findIndex(([value]) => value === operator)), `How to compare ${last}`),
        input: input(last, value),
      }
    })
    const tidy = () => {
      const [first, second] = limits
      first.input.hidden = first.operator.selectedIndex === 0
      second.operator.hidden = first.input.hidden || first.operator.value === '=='
      second.input.hidden = second.operator.hidden || second.operator.selectedIndex === 0
    }
    tidy()
    const apply = () => {
      tidy()
      const next = { index: index < 0 ? undefined : fields, where: [], desc: order.value || undefined }
      for (const { field, input } of equal) if (input.value) next.where.push([field, '==', read(input.value)])
      for (const { operator, input } of limits) if (!input.hidden && input.value) next.where.push([last, operator.value, read(input.value)])
      if (last && !next.where.some(([field]) => field === last)) next.sort = last
      const link = dataLink(dir, next)
      if (link === location.hash) return
      // The form already says this, so it stays as it is and keeps the focus.
      history.pushState(null, '', link)
      closeCard()
      path.value = dir
      shown = { ...shown, card: undefined, asked: next, query: JSON.stringify(next) }
      clearCards()
      watchCards(page)
    }
    for (const node of [order, ...equal.map(e => e.input), ...limits.flatMap(l => [l.operator, l.input])]) node.onchange = apply
    filter.replaceChildren(
      part('Index', choice),
      ...equal.map(({ field, input }) => part(`${field} is`, input)),
      ...last ? [part(last, ...limits.flatMap(l => [l.operator, l.input]))] : [],
      part('Order', order),
    )
  }

  function watchCards(limit) {
    stopCards()
    shown.limit = limit
    const { dir, asked, folder } = shown
    const { index, where = [], sort, desc } = asked
    const missing = (index ?? []).slice(0, -1).filter(field => !where.some(([name]) => name === field))
    if (missing.length) {
      status.textContent = `Enter a value for ${missing.join(' and ')}. This index is sorted by ${missing[0]} first.`
      return
    }
    const fields = [...new Set([...where.map(([field]) => field), ...sort ? [sort] : []])]
    if (fields.length && !folder.indexes.some(names => names.join() === fields.join())) {
      status.textContent = `There is no index on ${fields.join(', ')}.`
      return
    }
    if (!rows.size) status.textContent = 'Loading…'
    stopCards = db.watch(dir, { where, sort, desc, limit }, (cards, error) => {
      if (error) {
        status.textContent = `Tinrat refused this: ${error.message}`
        return
      }
      showCards(cards, fields)
      more.hidden = cards.size < limit || limit >= mostCards
      status.textContent = cards.size < limit ? `${number(cards.size)} ${cards.size === 1 ? 'card' : 'cards'}, live`
        : `The first ${number(limit)} cards, live`
    })
  }

  function showCards(cards, fields) {
    const count = new Map(fields.map(field => [field.split('/')[0], Infinity]))
    for (const card of cards.values()) {
      for (const [field, value] of Object.entries(card)) {
        // Objects and lists don't fit in a cell. They show when the card is open.
        if (typeof value !== 'object') count.set(field, (count.get(field) ?? 0) + 1)
      }
    }
    const next = [...count.keys()].sort((a, b) => count.get(b) - count.get(a) || 0).slice(0, mostColumns)
    const fresh = !rows.size // nothing lights up when the list opens
    if (next.length !== columns.length || next.some(field => !columns.includes(field))) {
      columns = next
      rows = new Map()
      table.replaceChildren(el('thead', {}, el('tr', {}, el('th', { textContent: 'name' }), ...columns.map(field => el('th', { textContent: field, className: kind(field) })))), el('tbody'))
    }
    const quiet = fresh || !rows.size
    const kinds = columns.map(kind)
    const kept = new Map()
    for (const [name, value] of cards) {
      let row = rows.get(name)
      if (!row) {
        const link = el('a', { href: dataLink(`${shown.dir}/${name}`), textContent: name })
        link.onclick = event => { event.preventDefault(); select(name) }
        const cells = kinds.map(className => el('td', { className }))
        row = { node: el('tr', {}, el('th', { scope: 'row' }, link), ...cells), cells }
        row.node.onclick = () => select(name)
        if (!quiet) flash(row.node)
      }
      columns.forEach((field, i) => {
        const text = write(value[field]).slice(0, 200)
        const cell = row.cells[i]
        if (cell.textContent === text) return
        if (rows.has(name)) flash(cell)
        cell.textContent = text
      })
      kept.set(name, row)
    }
    rows = kept
    const nodes = [...rows.values()].map(row => row.node)
    const body = table.tBodies[0]
    if (nodes.length !== body.children.length || nodes.some((node, i) => node !== body.children[i])) body.replaceChildren(...nodes)
    markRow(shown.card)

    // kind lines numbers up on the right, if a column has nothing else.
    function kind(field) {
      return [...cards.values()].every(card => ['number', 'undefined'].includes(typeof card[field])) ? 'number' : ''
    }

    function select(name) {
      // The filter stays in the address, so closing the card leads back to it.
      history.pushState(null, '', dataLink(`${shown.dir}/${name}`, shown.asked))
      follow()
    }
  }

  function closeCards() {
    clearCards()
    filter.replaceChildren()
    shown = {}
  }

  function clearCards() {
    stopCards()
    stopCards = () => {}
    rows = new Map()
    columns = []
    table.replaceChildren()
    more.hidden = true
  }

  function markRow(name) {
    shown.card = name
    for (const [other, row] of rows) row.node.toggleAttribute('aria-current', other === name)
  }

  function openCard({ dir, card: name, field }) {
    const full = `${dir}/${name}`
    if (card.dataset.path === full) return
    closeCard()
    card.dataset.path = full
    card.hidden = false
    const fields = el('dl')
    const copy = el('button', { textContent: 'Copy JSON', className: 'plain' })
    const close = el('a', { textContent: 'Close', href: dataLink(dir, shown.asked) })
    card.replaceChildren(el('header', {}, el('h2', { textContent: name }), copy, close), fields)
    let texts
    stopCard = db.watch(full, {}, (value, error) => {
      if (error || value === null) {
        texts = undefined
        copy.hidden = true
        fields.replaceChildren(el('p', { textContent: error ? `Tinrat refused this: ${error.message}` : 'There is no card with this name.' }))
        return
      }
      copy.hidden = false
      copy.onclick = async () => {
        await navigator.clipboard.writeText(JSON.stringify(value, null, 2))
        copy.textContent = 'Copied'
        setTimeout(() => { copy.textContent = 'Copy JSON' }, 1500)
      }
      const before = texts
      texts = new Map()
      fields.replaceChildren(...flatten(value).map(({ path, name, depth, text, kind }) => {
        texts.set(path, text)
        const key = el('dt', { textContent: name })
        key.style.setProperty('--depth', depth)
        const node = el('div', {}, key, el('dd', { textContent: text, className: kind }))
        node.toggleAttribute('aria-current', path === field)
        if (before && before.get(path) !== text) flash(node)
        return node
      }))
    })
  }

  function closeCard() {
    stopCard()
    stopCard = () => {}
    card.hidden = true
    delete card.dataset.path
  }
}

// flatten gives every field a line. What is in an object or a list comes below it, one step deeper.
function flatten(object, above = '', depth = 0) {
  return Object.entries(object).flatMap(([name, value]) => {
    const path = above + name
    if (typeof value !== 'object' || value === null) return [{ path, name, depth, text: write(value), kind: typeof value }]
    const size = Object.keys(value).length
    const text = Array.isArray(value) ? size === 1 ? '1 item' : `${size} items` : ''
    return [{ path, name, depth, text, kind: 'object' }, ...flatten(value, path + '/', depth + 1)]
  })
}

const part = (name, ...controls) => el('div', {}, el('small', { textContent: name }), el('div', {}, ...controls))

function flash(node) {
  node.animate([{ background: '#e3ec8f38' }, {}], { duration: 1600, easing: 'ease-out' })
}

// read takes 25 for a number and true for a bool. Quotes make them text.
function read(text) {
  try {
    const value = JSON.parse(text)
    if (value !== null && typeof value !== 'object') return value
  } catch {}
  return text
}

// write is the opposite of read.
function write(value) {
  if (value === undefined) return ''
  return typeof value === 'string' && value && read(value) === value ? value : JSON.stringify(value)
}
