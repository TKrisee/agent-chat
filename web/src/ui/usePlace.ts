import { useEffect, useLayoutEffect, useRef } from 'preact/hooks';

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
 * first one that starts in view. Pictures get their height only once they are loaded, and older messages come in above. Safari
 * doesn't make up for that by itself, so the style of the list turns it off in the others (`overflow-anchor`).
 * What the operator writes (`sent` is its number) takes them to the end. `follows` hears whether the list is there. */
export function usePlace(sent: number, follows?: (end: boolean) => void) {
  const list = useRef<HTMLDivElement>(null), rows = useRef<HTMLDivElement>(null);
  const place = useRef<{ at: 'end' | 'jump' | 'message'; held?: string; y?: number }>({ at: 'end' });
  const top = useRef(0);
  /** What a jump goes to, until it is there and the pictures around it had time to load. `loaded` once it can start. */
  const target = useRef<{ id: string; loaded?: boolean }>();
  const aim = () => target.current ? document.getElementById(`msg-${target.current.id}`) : null;
  const seen = (x: Element) => {
    const view = list.current!.getBoundingClientRect(), box = x.getBoundingClientRect();
    return box.bottom > view.top && box.top < view.bottom;
  };
  /** Where the held message is. By its ID: once older ones are loaded, it can be shown in the row of an earlier copy. */
  const y = () => document.getElementById(place.current.held ?? '')?.getBoundingClientRect().top;
  /** Notes where the list and the held message are now. */
  const note = () => { top.current = list.current!.scrollTop; place.current.y = y(); };
  /** Takes back how far the held message moved, apart from what the operator scrolled since. */
  const hold = () => {
    const el = list.current!, now = place.current, at = y();
    if (at === undefined || now.y === undefined) return;
    now.y -= el.scrollTop - top.current;
    el.scrollTop += at - now.y;
    top.current = el.scrollTop;
  };
  /** Notes the place after a scroll. */
  const look = () => {
    const el = list.current, now = place.current, to = aim();
    if (!el) return; // closed
    const moved = el.scrollTop !== top.current;
    if (!to) hold(); // what grew above since the list was last looked at isn't a scroll
    const end = el.scrollHeight - el.scrollTop - el.clientHeight < 80;
    const there = to && seen(to) ? to : undefined;
    if (now.at === 'jump' && target.current && !there) return follows?.(end); // still on the way
    if (end && !there) place.current = { at: 'end' };
    else if (now.at !== 'end' || moved) { // a list that only grew is still at its end
      const inView = [...rows.current!.children].filter(x => x.id && seen(x)), edge = el.getBoundingClientRect().top;
      place.current = { at: 'message', held: (there ?? inView.find(x => x.getBoundingClientRect().top >= edge) ?? inView[0])?.id };
    }
    note();
    follows?.(end || place.current.at === 'end');
  };
  /** Goes back to the place after the rows or the list changed their height. */
  const keep = () => {
    const el = list.current, now = place.current, to = aim();
    if (!el) return;
    if (now.at === 'end') el.scrollTop = el.scrollHeight;
    else if (to && (now.at === 'jump' || now.held === to.id)) to.scrollIntoView({ block: 'center' });
    else return hold();
    note();
  };
  /** The operator scrolls away from where a jump takes them. */
  const leave = () => { if (target.current?.loaded) { target.current = undefined; look(); } };
  /** What the operator opens, such as Details, stays where they clicked, also at the end of the list. */
  const press = (e: Event) => {
    const row = (e.target as Element).closest('.rows > [id]');
    if (!row || target.current && !target.current.loaded) return;
    target.current = undefined;
    place.current = { at: 'message', held: row.id }; note();
    requestAnimationFrame(look);
  };
  useLayoutEffect(() => {
    const sizes = new ResizeObserver(keep);
    sizes.observe(rows.current!); sizes.observe(list.current!);
    return () => sizes.disconnect();
  }, []);
  const toEnd = () => { place.current = { at: 'end' }; keep(); };
  const wrote = useRef(0);
  useEffect(() => {
    if (sent > wrote.current) toEnd();
    wrote.current = Math.max(sent, wrote.current);
  }, [sent]);
  /** Shows a message, however far back it is. */
  const jump = async (id: string, load: (until: string) => Promise<unknown>) => {
    const before = place.current, now: { id: string; loaded?: boolean } = target.current = { id };
    place.current = { at: 'jump' };
    if (!document.getElementById(`msg-${id}`)) await load(id);
    requestAnimationFrame(() => {
      if (!list.current || target.current !== now) return; // closed, or on the way to another one
      now.loaded = true;
      const over = () => { if (target.current === now) target.current = undefined; };
      if (jumpTo(id)) { look(); setTimeout(() => { over(); look(); }, 2000); }
      else { over(); place.current = before; keep(); } // not in this list
    });
  };
  return { list, rows, look, on: { onWheel: leave, onTouchMove: leave, onClickCapture: press }, toEnd, jump };
}
