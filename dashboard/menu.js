import { el } from './util.js'

// menu is a select that can be styled. It has a selectedIndex and a value, and fires change.
export function menu(options, picked, name) {
  const list = el('div', { popover: 'auto', className: 'menu', role: 'listbox', ariaLabel: name })
  const button = el('button', { type: 'button', className: 'field', popoverTargetElement: list, ariaHasPopup: 'listbox', ariaLabel: name })
  const node = el('span', { selectedIndex: picked }, button, list)
  const items = options.map(([value, text], i) => {
    const item = el('button', { type: 'button', role: 'option', textContent: text })
    item.onclick = () => {
      const changed = i !== node.selectedIndex
      choose(i)
      list.hidePopover()
      if (changed) node.dispatchEvent(new Event('change'))
    }
    return item
  })
  list.append(...items)

  function choose(i) {
    node.selectedIndex = i
    node.value = options[i][0]
    button.textContent = options[i][1]
    items.forEach((item, j) => { item.ariaSelected = i === j })
  }
  choose(picked)

  list.ontoggle = event => {
    if (event.newState === 'open') items[node.selectedIndex].focus()
  }
  list.addEventListener('beforetoggle', () => {
    const box = button.getBoundingClientRect()
    Object.assign(list.style, { left: `${box.left}px`, top: `${box.bottom + 6}px`, minWidth: `${box.width}px` })
  })
  node.onkeydown = event => {
    const step = { ArrowDown: 1, ArrowUp: -1 }[event.key]
    if (!step) return
    event.preventDefault()
    if (event.target === button) list.showPopover()
    else items.at((items.indexOf(event.target) + step) % items.length).focus()
  }
  return node
}
