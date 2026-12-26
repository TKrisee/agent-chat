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
 * doesn't make up for that by itself, so the style of the list turns it off in the others (`overflow-anchor`).
 * What the operator writes (`sent` is its number) takes them to the end. */
export function usePlace(list: RefObject<HTMLElement>, sent: number) {
  const place = useRef<{ at: 'end' | 'jump' | 'message'; held?: Element; y?: number }>({ at: 'end' });
  const top = useRef(0);
  /** What a jump goes to, until it is there and the pictures around it had time to load. */
  const target = useRef<{ id: string }>();
  const aim = () => target.current ? document.getElementById(`msg-${target.current.id}`) : null;
  const seen = (x: Element) => {
    const view = list.current!.getBoundingClientRect(), box = x.getBoundingClientRect();
    return box.bottom > view.top && box.top < view.bottom;
  };
  const y = () => place.current.held?.getBoundingClientRect().top ?? 0;
  /** Notes where the list and the held message are now. */
  const note = () => { top.current = list.current!.scrollTop; place.current.y = y(); };
  /** Takes back how far the held message moved, apart from what the operator scrolled since. */
  const hold = () => {
    const el = list.current!, now = place.current;
    if (!now.held?.isConnected) return;
    now.y! -= el.scrollTop - top.current;
    el.scrollTop += y() - now.y!;
    top.current = el.scrollTop;
  };
  /** Notes the place after a scroll, and says whether it is the end. */
  const look = () => {
    const el = list.current, now = place.current, to = aim();
    if (!el) return true; // closed
    const moved = el.scrollTop !== top.current;
    if (!to) hold(); // a picture above can have its height before it says that it is loaded
    const end = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
    const there = to && seen(to) ? to : undefined;
    if (now.at === 'jump' && target.current && !there) return end; // still on the way
    if (end && !there) place.current = { at: 'end' };
    else if (now.at !== 'end' || moved) { // a list that only grew is still at its end
      place.current = { at: 'message', held: there ?? [...el.children].find(x => x.id && seen(x)) };
    }
    note();
    return end || place.current.at === 'end';
  };
  /** Goes back to the place after something changed its height. */
  const keep = () => {
    const el = list.current, now = place.current, to = aim();
    if (!el) return;
    if (now.at === 'end') el.scrollTop = el.scrollHeight;
    else if (to && (now.at === 'jump' || now.held === to)) to.scrollIntoView({ block: 'center' });
    else return hold();
    note();
  };
  const toEnd = () => { place.current = { at: 'end' }; keep(); };
  const wrote = useRef(0);
  useEffect(() => {
    if (sent > wrote.current) toEnd();
    wrote.current = Math.max(sent, wrote.current);
  }, [sent]);
  /** Shows a message, however far back it is. */
  const jump = async (id: string, load: (until: string) => Promise<unknown>) => {
    const before = place.current, now = target.current = { id };
    place.current = { at: 'jump' };
    if (!document.getElementById(`msg-${id}`)) await load(id);
    requestAnimationFrame(() => {
      if (!list.current || target.current !== now) return; // closed, or on the way to another one
      const over = () => { if (target.current === now) target.current = undefined; };
      if (jumpTo(id)) { look(); setTimeout(() => { over(); look(); }, 2000); }
      else { over(); place.current = before; keep(); } // not in this list
    });
  };
  return { look, keep, toEnd, jump };
}
