// Typed smileys show as emojis. The message keeps what was typed.
const EMOJIS: Record<string, string> = {
  ':)': '🙂', ':D': '😄', ';)': '😉', ':(': '🙁', ":'(": '😢', ':P': '😛', ':p': '😛', ':O': '😮', ':o': '😮', ':/': '😕', ':|': '😐', 'xD': '😆', '<3': '❤️',
};
// Only one that stands alone, so times, paths, versions and "<3 s" stay as they are.
const TYPED = /(?<!\S)(?::-?(?:\)+|\(+|D+|[PpOo/|])|;-?\)+|:'\(+|xD+|<3(?!\s*[\w%]|[.,]\d))(?![^\s.,!?)])/g;

export const smileys = (text: string) => text.replace(TYPED, typed => {
  const plain = typed.replace('-', '');
  return EMOJIS[Object.keys(EMOJIS).find(k => plain.startsWith(k))!];
});
