/** An exact date and time: "Sun 20 Dec, 23:35" (the year only when it differs from now). */
export function withDay(iso: string, now = new Date()): string {
  const at = new Date(iso);
  const date = at.toLocaleDateString('en-GB', { weekday: 'short', day: 'numeric', month: 'short', ...(at.getFullYear() !== now.getFullYear() ? { year: 'numeric' } : {}) });
  const clock = at.toLocaleTimeString('en-GB', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
  return `${date.replace(/,/g, '')}, ${clock}`;
}

/** "weekly", "5 h window", or a provider's own window name. */
export function windowName(name: string): string {
  return name === 'week' ? 'weekly' : /window$/i.test(name) ? name : `${name} window`;
}

export function usageWindowRemaining(usedPct: number, reservePct: number) {
  const left = Math.max(0, Math.min(100, 100 - usedPct));
  const atReserve = usedPct >= 100 - reservePct;
  const rounded = Math.round(left);
  if (rounded !== reservePct || usedPct === 100 - reservePct) {
    return { left, atReserve, label: String(rounded) };
  }
  const decimal = Number(left.toFixed(2));
  const label = decimal === reservePct ? `${atReserve ? '<' : '>'}${reservePct}` : String(decimal);
  return { left, atReserve, label };
}

/** Hover text for a usage window: when it resets, when it was last seen if stale, and where new work pauses. */
export function usageWindowTip(fresh: boolean, reservePct: number, resetsAt?: string, observedAt?: string, now = new Date()): string {
  const lines: string[] = [];
  if (resetsAt && Date.parse(resetsAt) > now.getTime()) lines.push(`Resets ${withDay(resetsAt, now)}`);
  if (!fresh) lines.push(observedAt && Number.isFinite(Date.parse(observedAt)) ? `Last seen ${withDay(observedAt, now)}` : 'Not seen recently');
  if (reservePct > 0) lines.push(`New worker runs and consultations pause at ${reservePct} % left`);
  return lines.join('\n');
}

export function usageWindowTiming(fresh: boolean, resetsAt?: string, observedAt?: string, now = new Date()): string {
  const parts: string[] = [];
  if (!fresh) parts.push(observedAt && Number.isFinite(Date.parse(observedAt)) ? `Last seen ${withDay(observedAt, now)}` : 'Last seen');
  if (resetsAt && Date.parse(resetsAt) > now.getTime()) parts.push(`resets ${withDay(resetsAt, now)}`);
  return parts.map(part => `. ${part[0].toUpperCase()}${part.slice(1)}`).join('');
}
