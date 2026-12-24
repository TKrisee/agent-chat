/** The app's own commands in a project chat, with their help; a skill with one of these names is not offered as a command. */
export const BUILTIN = new Map([
  ['stop', 'Stop running turns now (no model turn)'],
  ['pause', 'Let running turns finish and start nothing new'],
  ['resume', 'Continue the project'],
  ['model', 'Change the models this project uses'],
  ['open', 'Open or start the delivered app'],
]);

/** `/name rest` → the skill name and the rest, when name is a library skill (and not an app command). */
export function parseSkillCommand(text: string, skills: { name: string }[]): { skill: string; rest: string } | null {
  const m = /^\/([a-z0-9][a-z0-9-]*)(?:\s+([\s\S]*))?$/i.exec(text.trim());
  if (!m || BUILTIN.has(m[1].toLowerCase())) return null;
  const skill = skills.find(s => s.name.toLowerCase() === m[1].toLowerCase());
  return skill ? { skill: skill.name, rest: (m[2] ?? '').trim() } : null;
}
