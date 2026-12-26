/** The style that puts a box, fixed to the window, at its button: above or below it, whichever is asked for first and fits.
 * It stays inside the chat's list, because Safari cuts off what leaves that. */
export function beside(box: HTMLElement, button: DOMRect, first: 'above' | 'below') {
  const view = (box.closest('.msgs') ?? document.documentElement).getBoundingClientRect(), gap = 8;
  const w = Math.min(box.offsetWidth, view.width - 2 * gap), h = Math.min(box.offsetHeight, view.height - 2 * gap);
  const above = button.top - 6 - h, below = button.bottom + 6, highest = view.top + gap, lowest = view.bottom - gap - h;
  const top = (first === 'above' ? [above, below] : [below, above]).find(y => y >= highest && y <= lowest) ?? lowest;
  const left = Math.max(view.left + gap, Math.min(button.right, view.right - gap) - w);
  return `top:${top}px;left:${left}px;max-width:${w}px;max-height:${h}px`;
}
