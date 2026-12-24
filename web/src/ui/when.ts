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

/** When a usage window resets, and when it was read if that is long ago. */
export function usageWindowNotes(fresh: boolean, resetsAt?: string, observedAt?: string, now = new Date()): string[] {
  const notes: string[] = [];
  if (resetsAt && Date.parse(resetsAt) > now.getTime()) notes.push(`Resets ${withDay(resetsAt, now)}`);
  if (!fresh && observedAt) notes.push(`Last seen ${withDay(observedAt, now)}`);
  return notes;
}
