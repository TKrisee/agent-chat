import type { Project } from '../contract';

/** What Remove does to each folder of the project, in plain words. */
export function removeEffects(project: Pick<Project, 'folders' | 'createdFolder' | 'backupBranch'>): string[] {
  return project.folders.map(({ path }, i) => i === 0 && project.createdFolder
    ? `Deletes the folder ${path}.`
    : `Puts ${path} back to the version from when you added it. Files you haven't committed stay. Everything you did there since is saved on the branch ${project.backupBranch}.`);
}
