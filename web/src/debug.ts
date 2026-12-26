// In a debug build the page tells the app's log how it is doing: its errors, how long it took to load, when it
// comes back into view, when it stood still, which an operator only sees as a page that doesn't react, and where
// the focus was when an emoji or anything else that isn't plain typing came in.
export function reportPage() {
  const say = (what: string, more: object = {}) =>
    void fetch('/api/debug', { method: 'POST', keepalive: true, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ what, at: new Date().toISOString(), ...more }) }).catch(() => {});
  addEventListener('error', e => say('error', { message: e.message, where: `${e.filename}:${e.lineno}:${e.colno}`, stack: e.error?.stack }));
  addEventListener('unhandledrejection', e => say('unhandled rejection', { message: String(e.reason), stack: e.reason?.stack }));
  const complain = console.error;
  console.error = (...words) => { complain(...words); say('console.error', { message: words.map(String).join(' ') }); };

  const focus = () => { const at = document.activeElement; return `${at?.tagName} ${at?.getAttribute('aria-label') ?? ''}`.trim(); };
  for (const type of ['blur', 'focus']) addEventListener(type, () => say(`window ${type}`, { focus: focus() }));
  for (const type of ['beforeinput', 'input', 'paste', 'compositionstart', 'compositionend']) addEventListener(type, event => {
    const e = event as InputEvent;
    if (e.target instanceof HTMLMediaElement) return; // the slider of a video
    if (/^delete|^insertLineBreak/.test(e.inputType ?? '') || (e.inputType === 'insertText' && /^[\x20-\u024f]$/.test(e.data ?? ''))) return;
    // A longer text can be a secret, so only its length.
    const data = e.data && e.data.length > 8 ? `${e.data.length} characters` : e.data;
    setTimeout(() => say(type, { how: e.inputType, data, into: (e.target as Element)?.tagName, focus: focus(), stopped: e.defaultPrevented,
      length: (e.target as HTMLTextAreaElement)?.value?.length }), 100);
  }, true);

  let hidden = 0, last = performance.now(), shown = !document.hidden;
  document.addEventListener('visibilitychange', () => {
    if (document.hidden) { hidden = Date.now(); return say('hidden'); }
    const back = last = performance.now(); // a hidden page's timers rest
    // Two frames later the page has been drawn.
    requestAnimationFrame(() => requestAnimationFrame(() => say('visible again', { hiddenSeconds: Math.round((Date.now() - hidden) / 1000), drawnAfterMs: Math.round(performance.now() - back) })));
  });
  addEventListener('pageshow', e => setTimeout(() => {
    const load = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined;
    say('loaded', { how: load?.type, fromCache: e.persisted, answeredMs: Math.round(load?.responseEnd ?? 0), readyMs: Math.round(load?.domComplete ?? 0), userAgent: navigator.userAgent });
  }, 0));
  setInterval(() => {
    // Browsers run the timer of a window nobody uses only once a second, and rest a hidden page.
    const late = performance.now() - last - 1000;
    if (late > 1000 && shown && !document.hidden) say('stood still', { ms: Math.round(late) });
    last = performance.now();
    shown = !document.hidden;
  }, 1000);
}
