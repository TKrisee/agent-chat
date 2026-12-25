import { useRef, useState } from 'preact/hooks';
import type { Message } from '../contract';
import { olderPager, prependOlder } from './older';

/** What lies before a chat's live messages, loaded page by page. `from` is the number of the live message it
 * lies before. After an interruption the page gets the newest messages anew, which can start later: what was
 * loaded until then no longer joins on, so it is dropped, together with a page still on its way. */
export function useOlder(from: number | undefined, fetchPage: (before: number) => Promise<Message[]>) {
  const start = () => ({ from, pager: olderPager(fetchPage), older: [] as Message[], noMore: false });
  const held = useRef(start());
  const [, draw] = useState(0);
  if (held.current.from !== from) held.current = start();
  const now = held.current;
  /** Loads the page before what is loaded or, for a message further back, every page up to it. Says whether it added any. */
  const loadOlder = async (until?: string) => {
    const pages: Message[] = [];
    for (let done = now.noMore; !done;) {
      const got = await now.pager(from).catch(() => null);
      if (!got) break;
      // A page that another call already asked for (a scroll, then a jump) is added by that call.
      if (!got.joined) pages.unshift(...got.page);
      if (!got.joined && got.page.length === 0) now.noMore = true;
      done = !until || got.page.length === 0 || got.page.some(m => m.id === until);
    }
    now.older = prependOlder(pages, now.older);
    draw(n => n + 1);
    return pages.length > 0;
  };
  return { older: now.older, noMore: now.noMore, loadOlder };
}
