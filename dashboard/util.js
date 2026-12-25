export function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props)
  node.append(...children)
  return node
}

// api returns the JSON of an answer. A lost login sends the page back to the password.
export async function api(path, options) {
  const response = await fetch(path, options)
  if (response.status === 401) location.reload()
  if (!response.ok) throw new Error((await response.text()).trim())
  return response.json()
}

// every runs work now and again after each pause, while the page is visible. It returns a function that stops it.
export function every(ms, work) {
  let stopped = false
  const run = async () => {
    while (!stopped) {
      if (!document.hidden) await work().catch(error => console.error(error))
      await new Promise(resolve => setTimeout(resolve, ms))
    }
  }
  run()
  return () => { stopped = true }
}

export const number = n => Math.round(n).toLocaleString('en-US')

export const plural = (n, one, many = one + 's') => `${number(n)} ${n === 1 ? one : many}`

export function bytes(n) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let unit = 0
  for (; n >= 1024 && unit < units.length - 1; unit++) n /= 1024
  return `${n.toLocaleString('en-US', { maximumFractionDigits: n < 10 && unit ? 1 : 0 })} ${units[unit]}`
}

export function millis(ms) {
  if (ms >= 1000) return `${(ms / 1000).toFixed(1)} s`
  return `${ms.toLocaleString('en-US', { maximumFractionDigits: ms < 1 ? 2 : ms < 10 ? 1 : 0 })} ms`
}

export function duration(ms) {
  const minutes = Math.floor(ms / 60000)
  if (minutes < 1) return 'less than a minute'
  if (minutes < 60) return plural(minutes, 'minute')
  if (minutes < 48 * 60) return plural(Math.floor(minutes / 60), 'hour')
  return plural(Math.floor(minutes / 1440), 'day')
}

// dataLink opens a watched path or filter in the data browser.
export function dataLink(path, { index, where, sort, desc } = {}) {
  const link = '#/data' + path.split('/').map(encodeURIComponent).join('/')
  return index || where?.length || sort || desc ? `${link}?${encodeURIComponent(JSON.stringify({ index, where, sort, desc }))}` : link
}
