import { useEffect, useState } from 'preact/hooks';
import type { Activity } from '../contract';

/** What is being done, and after it the minutes once it takes more than one. Next to a worker's name the line leaves that name out. */
export function doingText({ text, since, others }: Activity, beside?: string) {
  const minutes = since ? Math.floor((Date.now() - Date.parse(since)) / 60_000) : 0;
  const own = beside && [': ', ' is ', ' '].map(joint => beside + joint).find(start => text.startsWith(start));
  const what = own ? text[own.length].toUpperCase() + text.slice(own.length + 1) : text;
  return [what.replace(/`/g, ''), (minutes > 0 ? ` (${minutes} min)` : '') + (others ? ` · ${others} more at work` : '')];
}

export function Doing({ activity, beside }: { activity: Activity; beside?: string }) {
  const [, tick] = useState(0);
  useEffect(() => { const timer = setInterval(() => tick(n => n + 1), 10_000); return () => clearInterval(timer); }, []);
  const [what, rest] = doingText(activity, beside);
  return <span class="doing-now">{what}{rest && <span class="muted">{rest}</span>}</span>;
}
