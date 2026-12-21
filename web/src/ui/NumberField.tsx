// Whole-number setting with − / + steppers, clamped to [min, max]. Steps and typed values show at once;
// the save waits until the value has been still for a moment, so clicking + ten times sends one request.
// Saves run one after another, a value equal to the last one sent is not sent again, and echoes of
// earlier saves don't overwrite a newer edit.
import { useEffect, useRef, useState } from 'preact/hooks';

export const NUMBER_SAVE_DELAY_MS = 600;

export function NumberField({ value, min, max, onChange, label, unit }: {
  value: number; min: number; max: number; onChange: (n: number) => Promise<boolean>; label: string; unit?: (n: number) => string;
}) {
  const [local, setLocal] = useState(value);
  const [text, setText] = useState(String(value));
  const pending = useRef<number | null>(null);
  const sent = useRef<number | null>(value);
  const confirmed = useRef(value);
  const saving = useRef(0);
  const queue = useRef<Promise<void>>(Promise.resolve());
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const save = useRef(onChange);
  save.current = onChange;
  const clamp = (n: number) => Math.min(max, Math.max(min, Math.round(n)));
  const flush = () => {
    clearTimeout(timer.current);
    const next = pending.current;
    pending.current = null;
    if (next === null || next === sent.current) return;
    sent.current = next;
    saving.current++;
    queue.current = queue.current.then(async () => {
      let saved = false;
      try {
        saved = await save.current(next);
        if (saved) confirmed.current = next;
      } finally {
        // Only the newest queued save can release its own duplicate guard.
        if (!saved && saving.current === 1) sent.current = null;
        saving.current--;
      }
    }).catch(() => undefined);
  };
  // A value saved elsewhere replaces the shown one only while no edit of ours is waiting or saving.
  useEffect(() => {
    if (pending.current !== null || saving.current || sent.current === null) return;
    sent.current = value;
    confirmed.current = value;
    setLocal(value);
    setText(String(value));
  }, [value]);
  useEffect(() => flush, []);
  const schedule = (v: number, now: boolean) => {
    pending.current = v;
    clearTimeout(timer.current);
    if (now) flush();
    else timer.current = setTimeout(flush, NUMBER_SAVE_DELAY_MS);
  };
  const set = (n: number, now = false) => {
    const v = clamp(n);
    setLocal(v);
    setText(String(v));
    schedule(v, now);
  };
  const type = (raw: string) => {
    const digits = raw.replace(/\D/g, '');
    setText(digits);
    if (digits) {
      const v = clamp(Number(digits));
      setLocal(v);
      schedule(v, false);
    } else {
      clearTimeout(timer.current);
      pending.current = null;
      setLocal(sent.current ?? confirmed.current);
    }
  };
  const commitText = () => {
    if (text === '') setText(String(local));
    else set(Number(text), true);
  };
  return <span class="numfield">
    <button type="button" class="nf-step" aria-label={`Fewer: ${label}`} disabled={local <= min} onClick={() => set(local - 1)}>−</button>
    <input aria-label={label} inputMode="numeric" value={text} onInput={e => type((e.target as HTMLInputElement).value)}
      onBlur={commitText} onKeyDown={e => {
        if (e.key === 'Enter') commitText();
        else if (e.key === 'ArrowUp') { e.preventDefault(); set(local + 1); }
        else if (e.key === 'ArrowDown') { e.preventDefault(); set(local - 1); }
        else if (e.key === 'Escape') {
          clearTimeout(timer.current);
          pending.current = null;
          const previous = sent.current ?? confirmed.current;
          sent.current = previous;
          setLocal(previous);
          setText(String(previous));
        }
      }} />
    {unit && <span class="nf-unit">{unit(Number(text) || local)}</span>}
    <button type="button" class="nf-step" aria-label={`More: ${label}`} disabled={local >= max} onClick={() => set(local + 1)}>+</button>
  </span>;
}
