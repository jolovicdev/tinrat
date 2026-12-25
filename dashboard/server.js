import { api, bytes, dataLink, duration, el, every, number, plural } from './util.js'

// server shows the schema with its indexes, the backups, and what is running.
export function server(main) {
  const up = el('p', { className: 'note' })
  const facts = el('dl')
  const schema = el('tbody')
  const backups = el('div')
  const backupNow = el('button', { textContent: 'Back up now' })
  const result = el('p', { role: 'status' })
  main.append(
    el('div', { className: 'title' }, el('div', {}, el('h1', { textContent: 'Server' }), up)),
    section('Running', facts),
    section('Schema', el('table', {},
      el('thead', {}, el('tr', {}, ...['Folder', 'Indexes', 'Size'].map(textContent => el('th', { textContent })))), schema)),
    section('Backups', backups),
  )
  let listed = false

  backupNow.onclick = async () => {
    backupNow.disabled = true
    result.textContent = 'Backing up…'
    try {
      await api('api/backup', { method: 'POST' })
      result.textContent = 'Backed up.'
      show(await api('api/server'))
    } catch (error) {
      result.textContent = `The backup failed: ${error.message}`
    }
    backupNow.disabled = false
  }

  return every(2000, async () => show(await api('api/server')))

  function show(view) {
    up.textContent = `Up for ${duration(Date.now() - new Date(view.started))}`
    facts.replaceChildren(...Object.entries({
      'Revision': number(view.revision),
      'Disk': bytes(view.disk),
      'Memory': bytes(view.memory),
      'Data directory': view.dir,
      'Version': view.version || 'unknown',
      'Built with': view.go,
    }).map(([name, value]) => el('div', {}, el('dt', { textContent: name }), el('dd', { textContent: value }))))

    schema.replaceChildren(...view.folders.map(({ pattern, size, indexes }) => {
      const all = indexes.reduce((sum, x) => sum + x.size, size)
      return el('tr', {},
        el('td', {}, pattern.includes('*') ? pattern : el('a', { href: dataLink(pattern), textContent: pattern })),
        el('td', {}, ...indexes.length ? indexes.map(x => el('div', {}, x.fields.join(', '), ...x.ready ? [] : [building(x)])) : [el('small', { textContent: 'none' })]),
        el('td', {}, all ? bytes(all) : el('small', { textContent: 'still in the log', title: 'Tinrat writes new saves to a log first and sorts them into place later.' })))
    }))

    if (!view.backups) {
      backups.replaceChildren(el('p', {}, 'Backups are off. Start Tinrat with ', el('code', { textContent: '-backups DIR' }), ' to copy the database there every hour.'))
      return
    }
    if (!listed) {
      listed = true
      backups.append(el('p'), el('div', { className: 'row' }, backupNow, result), el('ol'))
    }
    backups.querySelector('p').textContent = `One every hour in ${view.backupTo}. Only the newest ${view.keep} are kept, so each new one can push the oldest out.`
    backups.querySelector('ol').replaceChildren(...view.backups.map(at =>
      el('li', {}, new Date(at).toLocaleString(), el('small', { textContent: `${duration(Date.now() - new Date(at))} ago` }))))
  }
}

const section = (title, ...content) => el('section', { className: 'chamber' }, el('h2', { textContent: title }), ...content)

const building = ({ built }) => el('span', { className: 'building' },
  el('progress', { max: 1, value: built }), el('small', { textContent: `building, ${Math.floor(built * 100)}%` }))
