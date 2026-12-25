import { useEffect, useState } from 'preact/hooks';
import type { Activity } from '../contract';

/** What is being done, with the minutes once it takes more than one. Next to a worker's name the line leaves that name out. */
export function Doing({ activity: { text, since, others }, beside }: { activity: Activity; beside?: string }) {
  const [, tick] = useState(0);
  useEffect(() => { const timer = setInterval(() => tick(n => n + 1), 10_000); return () => clearInterval(timer); }, []);
  const minutes = since ? Math.floor((Date.now() - Date.parse(since)) / 60_000) : 0;
  const own = beside && [': ', ' is ', ' '].map(joint => beside + joint).find(start => text.startsWith(start));
  const shown = own ? text[own.length].toUpperCase() + text.slice(own.length + 1) : text;
  return <span class="doing-now">{shown.replace(/`/g, '')}{minutes > 0 && <span class="muted"> ({minutes} min)</span>}{others && <span class="muted"> · {others} more at work</span>}</span>;
}
