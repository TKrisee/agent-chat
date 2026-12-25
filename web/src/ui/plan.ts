// How the right panel sorts a project's parts.
import type { Milestone, Part, Project, Snapshot } from '../contract';

/** The milestone a project is at, and how many there are. */
export function milestoneOf(s: Pick<Snapshot, 'milestones'>, project?: Project): (Milestone & { total: number }) | undefined {
  const all = s.milestones.filter(m => m.projectId === project?.id);
  const now = all.find(m => m.index === project?.milestone?.index);
  return now && { ...now, total: all.length };
}

/** The parts somebody works on at this moment. A part stays "running" while the project is paused or stopped. */
export function partsAtWork(s: Pick<Snapshot, 'members' | 'parts'>): Part[] {
  const running = new Set(s.members.filter(m => m.state === 'running').map(m => m.id));
  return s.parts.filter(p => running.has(`worker:${p.id}`));
}

/** What needs a look comes first, what is over last. */
const states: [Part['status'], string][] = [['blocked', 'Stopped'], ['running', 'In progress'], ['queued', 'Up next'], ['merged', 'Done'], ['cancelled', 'Dropped']];

export const partGroups = (parts: Part[]) => states
  .map(([status, label]) => ({ status, label, parts: parts.filter(p => p.status === status) }))
  .filter(group => group.parts.length > 0);

/** How many of the parts are done. Those the plan has dropped don't count. */
export function partsDone(parts: Part[]): { done: number; all: number; percent: number } {
  const done = parts.filter(p => p.status === 'merged').length;
  const all = parts.filter(p => p.status !== 'cancelled').length;
  return { done, all, percent: all ? Math.round(done / all * 100) : 0 };
}
