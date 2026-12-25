import { live } from './live.js'
import { data } from './data.js'
import { performance } from './performance.js'
import { server } from './server.js'
import { drawLand } from './scene.js'
import { every } from './util.js'

const pages = { live, data, performance, server }
const main = document.querySelector('main')
const login = document.querySelector('#login')

const app = document.querySelector('#app')
let shown
let close = () => {}

function route() {
  const page = location.hash.match(/^#\/(\w+)/)?.[1]
  if (!pages[page]) return location.replace('#/live')
  if (page === shown) return // what comes after the page's name is its own business
  shown = page
  close()
  main.replaceChildren()
  main.className = page
  for (const link of document.querySelectorAll('nav a')) {
    link.toggleAttribute('aria-current', link.hash === `#/${page}`)
  }
  close = pages[page](main)
}

// land draws the ground so that the title stands above it and everything else is in the earth.
function land() {
  const canvas = document.querySelector('#land')
  const width = document.documentElement.clientWidth
  if (app.hidden) {
    const box = login.getBoundingClientRect()
    return drawLand(canvas, { width, height: innerHeight, horizon: innerHeight * 0.74, clear: [box], rat: box.right })
  }
  const boxOf = node => {
    const { left, right, top, bottom } = node.getBoundingClientRect()
    return { left, right, top: top + scrollY, bottom: bottom + scrollY }
  }
  const title = main.querySelector('.title')
  const header = document.querySelector('header')
  const horizon = boxOf(title ?? header).bottom
  const { left, right } = boxOf(title ?? header.firstElementChild)
  const burrow = main.querySelector('.burrow:not([hidden])')
  drawLand(canvas, {
    width,
    height: Math.max(innerHeight, app.offsetHeight),
    horizon,
    clear: [...header.children, ...title?.children ?? []].map(boxOf).concat(title ? { left, right, top: horizon, bottom: Infinity } : []),
    rat: title ? right : undefined,
    hole: burrow ? [left, left + 48] : undefined,
  })
}

async function checkHealth() {
  const health = document.querySelector('#health')
  const text = await fetch('health').then(r => r.ok ? 'Healthy' : 'The writer is stuck', () => 'No connection to Tinrat')
  if (health.textContent !== text) health.textContent = text
  health.classList.toggle('bad', text !== 'Healthy')
}

login.onsubmit = async event => {
  event.preventDefault()
  const button = login.querySelector('button')
  button.disabled = true
  const response = await fetch('login', { method: 'POST', body: new URLSearchParams(new FormData(login)) })
  if (response.ok) return location.reload()
  button.disabled = false
  login.querySelector('[role=alert]').textContent = 'That password is wrong. It is the one in TINRAT_ADMIN_PASSWORD.'
  login.password.select()
}

document.querySelector('#logout').onclick = async () => {
  await fetch('logout', { method: 'POST' })
  location.reload()
}

new ResizeObserver(land).observe(app)
addEventListener('resize', land)

const { status } = await fetch('api/token')
if (status === 401) {
  login.hidden = false
  login.password.focus()
  land()
} else {
  app.hidden = false
  addEventListener('hashchange', route)
  route()
  every(5000, checkHealth)
}
