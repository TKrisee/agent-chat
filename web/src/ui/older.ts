/** One page of older history. `joined` means the page came from a request another call had already
 * started: the caller should wait for it, not add it to the chat a second time. */
export interface OlderPage<T> { page: T[]; joined: boolean }

/**
 * Loads a chat's older history one page at a time. Scroll events fire many times while the list is
 * near the top, so a call made while a page is still loading shares that request instead of asking
 * for the same cursor again; the cursor then moves past the page so repeated calls keep going back.
 */
export function olderPager<T extends { id: string; seq?: number }>(fetchPage: (before: number) => Promise<T[]>) {
  let inflight: Promise<T[]> | undefined;
  let cursor: number | undefined;
  return async (first: number | undefined): Promise<OlderPage<T> | null> => {
    if (inflight) {
      const page = await inflight.catch(() => null);
      return page && { page, joined: true };
    }
    const before = cursor ?? first;
    if (!before) return null;
    inflight = fetchPage(before).then(page => {
      const seqs = page.map(m => m.seq).filter((seq): seq is number => typeof seq === 'number');
      if (seqs.length) cursor = Math.min(...seqs);
      return page;
    });
    try { return { page: await inflight, joined: false }; }
    finally { inflight = undefined; }
  };
}

/** Puts an older page in front of what is loaded, skipping any message already there. */
export function prependOlder<T extends { id: string }>(page: T[], loaded: T[]): T[] {
  const have = new Set(loaded.map(m => m.id));
  const seen = new Set<string>();
  return [...page.filter(m => !have.has(m.id) && !seen.has(m.id) && seen.add(m.id)), ...loaded];
}
