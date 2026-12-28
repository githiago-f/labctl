// SVAR starts a drag at the first touch, so a finger could not scroll the board. Here a touch
// reaches it only after being held still for a moment; until then the browser scrolls.
const HOLD_MS = 350, SLOP_PX = 8

export function holdToDrag(node: HTMLElement): () => void {
  let timer = 0, x = 0, y = 0, held = false
  const stop = () => { clearTimeout(timer); timer = 0; held = false }
  const down = (e: PointerEvent) => {
    if (e.pointerType !== 'touch' || !e.isTrusted || !(e.target as Element).closest('.zb-card')) return
    e.stopPropagation()
    stop(); x = e.clientX; y = e.clientY
    const target = e.target as Element, again = new PointerEvent('pointerdown', e)
    timer = window.setTimeout(() => { held = true; navigator.vibrate?.(15); target.dispatchEvent(again) }, HOLD_MS)
  }
  const move = (e: PointerEvent) => { if (!held && Math.hypot(e.clientX - x, e.clientY - y) > SLOP_PX) stop() }
  const scroll = (e: TouchEvent) => { if (held) e.preventDefault() }
  const menu = (e: Event) => { if (timer) e.preventDefault() } // a long press is a drag, not a menu
  node.addEventListener('pointerdown', down, true); node.addEventListener('contextmenu', menu)
  node.addEventListener('touchmove', scroll, { passive: false })
  addEventListener('pointermove', move); addEventListener('pointerup', stop); addEventListener('pointercancel', stop)
  return () => {
    stop(); node.removeEventListener('pointerdown', down, true); node.removeEventListener('contextmenu', menu); node.removeEventListener('touchmove', scroll)
    removeEventListener('pointermove', move); removeEventListener('pointerup', stop); removeEventListener('pointercancel', stop)
  }
}
