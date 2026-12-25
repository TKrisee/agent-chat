import { useEffect, useRef } from 'preact/hooks';
import type { RefObject } from 'preact';

export function jumpTo(id: string) {
  const el = document.getElementById(`msg-${id}`);
  if (!el) return false;
  for (let parent = el.parentElement; parent; parent = parent.parentElement) {
    if (parent instanceof HTMLDetailsElement) parent.open = true;
  }
  el.scrollIntoView({ block: 'center', behavior: 'smooth' });
  el.classList.remove('flash'); void el.offsetWidth; el.classList.add('flash');
  return true;
}

/** Keeps what the operator looks at where it is: the end of the list, the message they are being taken to, or the
 * first one in view. Pictures get their height only once they are loaded, and older messages come in above. Safari
 * doesn't make up for that by itself. What the operator writes (`sent` is its number) takes them to the end. */
export function usePlace(list: RefObject<HTMLElement>, sent: number) {
  const place = useRef<{ at: 'end' | 'jump' | 'message'; held?: Element; y?: number }>({ at: 'end' });
  const top = useRef(0);
  const target = useRef<{ id: string; at: number }>();
  /** A jump lasts until its message is loaded, and then for as long as the scrolling takes. */
  const jumping = () => target.current !== undefined && Date.now() - target.current.at < 2000;
  const aim = () => jumping() ? document.getElementById(`msg-${target.current!.id}`) : null;
  const seen = (x: Element) => {
    const view = list.current!.getBoundingClientRect(), box = x.getBoundingClientRect();
    return box.bottom > view.top && box.top < view.bottom;
  };
  /** Notes the place after a scroll, and says whether it is the end. */
  const look = () => {
    const el = list.current, now = place.current, to = aim();
    if (!el) return true; // closed
    const end = el.scrollHeight - el.scrollTop - el.clientHeight < 80, moved = el.scrollTop !== top.current;
    const there = to && seen(to) ? to : undefined;
    if (now.at === 'jump' && jumping() && !there) return end; // still on the way
    if (end) place.current = { at: 'end' };
    else if (now.at !== 'end' || moved) { // a list that only grew is still at its end
      const held = there ?? [...el.children].find(x => x.id && seen(x));
      place.current = { at: 'message', held, y: held?.getBoundingClientRect().top };
    }
    return place.current.at === 'end';
  };
  /** Goes back to the place after something changed its height. */
  const keep = () => {
    const el = list.current, to = aim();
    if (!el) return;
    if (place.current.at === 'jump' && !jumping()) look(); // the operator scrolled away from it
    const now = place.current;
    if (now.at === 'end') el.scrollTop = el.scrollHeight;
    else if (to && (now.at === 'jump' || now.held === to)) to.scrollIntoView({ block: 'center' });
    else if (now.held?.isConnected) el.scrollTop += now.held.getBoundingClientRect().top - now.y!;
    top.current = el.scrollTop;
  };
  const toEnd = () => { place.current = { at: 'end' }; keep(); };
  const wrote = useRef(0);
  useEffect(() => {
    if (sent > wrote.current) toEnd();
    wrote.current = Math.max(sent, wrote.current);
  }, [sent]);
  /** Shows a message, however far back it is. */
  const jump = async (id: string, load: (until: string) => Promise<unknown>) => {
    const before = place.current, now = target.current = { id, at: Infinity };
    place.current = { at: 'jump' };
    if (!document.getElementById(`msg-${id}`)) await load(id);
    requestAnimationFrame(() => {
      if (!list.current || target.current !== now) return; // closed, or on the way to another one
      now.at = Date.now();
      if (jumpTo(id)) { look(); return; }
      target.current = undefined; // not in this list
      place.current = before; keep();
    });
  };
  return { look, keep, toEnd, jump };
}
