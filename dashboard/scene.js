// Everything drawn sits on a grid of big pixels, this many CSS pixels wide.
export const unit = 3

export const colors = {
  dark: '#0b110e',
  floor: '#182219',
  rim: '#395543',
  fur: '#b7beb6',
  belly: '#8f988f',
  skin: '#dca79f',
}

// One letter is one pixel: b fur, d belly, e ear, i its inside, k eye, n nose, t tail, f feet.
const body = [
  '...................ee.......',
  '..................eiie......',
  '..........bbbbbb..eiiebb....',
  '........bbbbbbbbbbbeebbbbb..',
  '.......bbbbbbbbbbbbbbbbkbbb.',
  'tt.....bbbbbbbbbbbbbbbbbbbbn',
  '..tt..bbbbbbbbbbbbbbbbbbbb..',
  '....ttbbbbbbddddddbbbbdd....',
]
const steps = [
  '.......ff..f......ff..f.....',
  '......f...ff.......f.ff.....',
]
const ink = { b: colors.fur, d: colors.belly, e: colors.belly, i: colors.skin, k: colors.dark, n: colors.skin, t: colors.skin, f: colors.skin }

export const ratLength = body[0].length
export const ratHeight = body.length + 1

// drawRat puts the top left corner of a rat at x, y. It runs to the right, or down if it is told to.
export function drawRat(pen, x, y, step, down) {
  x = Math.round(x)
  y = Math.round(y)
  for (const [row, line] of [...body, steps[step]].entries()) {
    for (let i = 0; i < line.length; i++) {
      if (line[i] === '.') continue
      pen.fillStyle = ink[line[i]]
      if (down) pen.fillRect(x + ratHeight - 1 - row, y + i, 1, 1)
      else pen.fillRect(x + i, y + row, 1, 1)
    }
  }
}

// chance is always the same for the same place, so nothing moves when the page is drawn again.
export function chance(x, y) {
  const n = Math.sin(x * 127.1 + y * 311.7) * 43758.5453
  return n - Math.floor(n)
}

// fit gives a canvas one pixel per unit and returns its pen.
export function fit(canvas, width, height) {
  canvas.width = Math.ceil(width / unit)
  canvas.height = Math.ceil(height / unit)
  canvas.style.width = `${canvas.width * unit}px`
  canvas.style.height = `${canvas.height * unit}px`
  return canvas.getContext('2d')
}

// drawLand paints the night sky, the grass where the horizon is, and the earth below it. Sizes are in CSS pixels.
// Stars and stones stay out of the clear boxes, so they are never behind text. The grass is open above the hole.
export function drawLand(canvas, { width, height, horizon, clear, rat, hole = [0, 0] }) {
  const pen = fit(canvas, width, height)
  const w = canvas.width, h = canvas.height, ground = Math.round(horizon / unit)
  const isClear = (x, y) => clear.some(box => x > box.left / unit - 6 && x < box.right / unit + 3 && y > box.top / unit - 4 && y < box.bottom / unit + 3)
  pen.fillStyle = '#0d1514'
  pen.fillRect(0, 0, w, ground)
  for (let y = 0; y < ground - 8; y += 9) {
    for (let x = 0; x < w; x += 9) {
      if (chance(x, y) > 0.07) continue
      const sx = x + Math.floor(chance(x, y + 1) * 9), sy = y + Math.floor(chance(x + 1, y) * 9)
      if (isClear(sx, sy)) continue
      pen.fillStyle = chance(y, x) < 0.3 ? '#5b7068' : '#2c3b37'
      pen.fillRect(sx, sy, 1, 1)
    }
  }

  // The earth gets darker in layers. Where they meet, the edge is uneven.
  const layers = ['#263c2f', '#22362a', '#1e3026', '#1a2a21']
  const depth = 75
  pen.fillStyle = layers.at(-1)
  pen.fillRect(0, ground, w, h - ground)
  for (let i = layers.length - 2; i >= 0; i--) {
    pen.fillStyle = layers[i]
    for (let x = 0; x < w; x += 3) pen.fillRect(x, ground, 3, (i + 1) * depth + Math.round(3 * Math.sin(x / 19 + i) + 2 * chance(x, i)))
  }
  for (let y = ground + 8; y < h; y += 14) {
    for (let x = 0; x < w; x += 14) {
      if (chance(x, y) > 0.2) continue
      const px = x + Math.floor(chance(x + 1, y) * 10), py = y + Math.floor(chance(x, y + 1) * 10)
      if (isClear(px, py)) continue
      pen.fillStyle = chance(y, x) < 0.5 ? '#2f4838' : '#17251d'
      pen.fillRect(px + 1, py, 2, 1)
      pen.fillRect(px, py + 1, 4, 1)
    }
  }

  for (let x = 0; x < w; x++) {
    if (x * unit >= hole[0] && x * unit < hole[1]) continue
    const blade = chance(x, 7)
    pen.fillStyle = blade < 0.5 ? '#4d8f5b' : '#5fa86c'
    const tall = blade < 0.12 ? 3 : blade < 0.4 ? 2 : 1
    pen.fillRect(x, ground - tall, 1, tall + 2)
    pen.fillStyle = '#34623f'
    pen.fillRect(x, ground + 2, 1, blade > 0.6 ? 2 : 1)
  }
  if (rat !== undefined) drawRat(pen, rat / unit - ratLength, ground - ratHeight, 0)
}
