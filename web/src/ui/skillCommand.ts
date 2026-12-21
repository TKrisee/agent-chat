/** App commands handled by the composer itself; a skill with one of these names is not offered as a command. */
export const BUILTIN = new Set(['stop', 'pause', 'resume', 'model', 'open']);

/** Skills the operator sends themselves, used until the engine marks skills with `command`. */
export const OPERATOR_SKILLS = new Set(['status', 'bro', 'ketchup', 'sharpen', 'reframe', 'in-your-own-words', 'tdd', 'unslop']);

/** Whether a skill belongs in the composer's / menu: the engine's flag, else the default operator set. */
export function isOperatorSkill(skill: { name: string; command?: boolean }): boolean {
  return skill.command ?? OPERATOR_SKILLS.has(skill.name);
}

/** `/name rest` → the skill name and the rest, when name is a library skill (and not an app command). */
export function parseSkillCommand(text: string, skills: { name: string }[]): { skill: string; rest: string } | null {
  const m = /^\/([a-z0-9][a-z0-9-]*)(?:\s+([\s\S]*))?$/i.exec(text.trim());
  if (!m || BUILTIN.has(m[1].toLowerCase())) return null;
  const skill = skills.find(s => s.name.toLowerCase() === m[1].toLowerCase());
  return skill ? { skill: skill.name, rest: (m[2] ?? '').trim() } : null;
}
