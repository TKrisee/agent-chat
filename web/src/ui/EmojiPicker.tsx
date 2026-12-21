// Reaction picker: fixed to the window (the chat list would clip it), flips to stay visible,
// searchable by name, closes on outside click, Escape or scroll.
import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';

const GROUPS: [string, [string, string][]][] = [
  ['Common', [['👍', 'thumbs up yes ok'], ['👎', 'thumbs down no'], ['❤️', 'heart love'], ['🎉', 'party tada done'], ['👀', 'eyes looking'], ['✅', 'check done yes'], ['❌', 'cross no wrong'], ['🙏', 'thanks please'], ['🚀', 'rocket ship launch'], ['🔥', 'fire hot'], ['💯', 'hundred perfect'], ['⚠️', 'warning']]],
  ['Faces', [['😀', 'grin happy'], ['😄', 'smile happy'], ['😂', 'laugh tears'], ['🙂', 'slight smile'], ['😉', 'wink'], ['😍', 'love eyes'], ['🤩', 'star struck'], ['😎', 'cool sunglasses'], ['🤔', 'thinking hmm'], ['🤨', 'raised eyebrow doubt'], ['😐', 'neutral'], ['😅', 'sweat relief'], ['😬', 'grimace awkward'], ['😮', 'wow surprised'], ['😢', 'sad cry'], ['😭', 'sob'], ['😡', 'angry'], ['🤯', 'mind blown'], ['😴', 'sleep tired'], ['🤷', 'shrug']]],
  ['Hands', [['👏', 'clap'], ['🙌', 'raise hands hooray'], ['👌', 'ok perfect'], ['✌️', 'peace victory'], ['🤞', 'fingers crossed luck'], ['💪', 'strong muscle'], ['👋', 'wave hello bye'], ['🤝', 'handshake deal'], ['☝️', 'point up'], ['👉', 'point right']]],
  ['Things', [['⭐', 'star'], ['✨', 'sparkles'], ['💡', 'idea bulb'], ['🐛', 'bug'], ['🔧', 'wrench fix'], ['🧪', 'test'], ['📌', 'pin'], ['📝', 'note memo'], ['⏳', 'hourglass wait'], ['🎯', 'target goal'], ['🏁', 'finish flag'], ['🧹', 'cleanup broom']]],
  ['Symbols', [['➕', 'plus add'], ['➖', 'minus'], ['❓', 'question'], ['❗', 'exclamation important'], ['🔁', 'repeat again'], ['🆗', 'ok'], ['🆕', 'new'], ['🛑', 'stop'], ['🟢', 'green'], ['🟡', 'yellow'], ['🔴', 'red']]],
];

export function EmojiPicker({ anchor, onPick, onClose }: { anchor: DOMRect; onPick: (emoji: string) => void; onClose: () => void }) {
  const box = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const [q, setQ] = useState('');
  const [pos, setPos] = useState<{ top: number; left: number } | null>(null);
  useLayoutEffect(() => {
    const el = box.current!;
    const h = el.offsetHeight, w = el.offsetWidth;
    const above = anchor.top - 6 - h, below = anchor.bottom + 6;
    const top = above >= 8 ? above : Math.min(below, innerHeight - h - 8);
    setPos({ top: Math.max(8, top), left: Math.max(8, Math.min(anchor.right - w, innerWidth - w - 8)) });
    requestAnimationFrame(() => input.current?.focus());
  }, []);
  useEffect(() => {
    const outside = (e: MouseEvent) => { if (!box.current?.contains(e.target as Node)) onClose(); };
    const key = (e: KeyboardEvent) => { if (e.key === 'Escape') onClose(); };
    const scroll = (e: Event) => { if (!box.current?.contains(e.target as Node)) onClose(); };
    addEventListener('mousedown', outside); addEventListener('keydown', key); addEventListener('scroll', scroll, true); addEventListener('resize', onClose);
    return () => { removeEventListener('mousedown', outside); removeEventListener('keydown', key); removeEventListener('scroll', scroll, true); removeEventListener('resize', onClose); };
  }, []);
  const term = q.trim().toLowerCase();
  const groups = GROUPS.map(([name, list]) => [name, term ? list.filter(([e, words]) => words.includes(term) || e === term) : list] as const).filter(([, list]) => list.length);
  const first = groups[0]?.[1][0]?.[0];
  return <div ref={box} class="emoji-picker" role="dialog" aria-label="Add reaction" style={pos ? `top:${pos.top}px;left:${pos.left}px` : 'visibility:hidden'}>
    <input ref={input} class="field" placeholder="Search emoji" value={q} onInput={e => setQ((e.target as HTMLInputElement).value)}
      onKeyDown={e => { if (e.key === 'Enter' && first) { e.preventDefault(); onPick(first); } }} />
    <div class="ep-scroll">
      {groups.map(([name, list]) => <div class="ep-group"><div class="ep-head">{name}</div>
        <div class="ep-grid">{list.map(([e, words]) => <button type="button" class="ep-item" title={words.split(' ')[0]} aria-label={words.split(' ')[0]} onClick={() => onPick(e)}>{e}</button>)}</div></div>)}
      {groups.length === 0 && <p class="muted ep-none">No emoji match “{q}”.</p>}
    </div>
  </div>;
}
