// A styled single-choice dropdown (shadcn/ui "Select" look) in plain Preact:
// a button trigger and a floating listbox with a check on the chosen item.
import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { Icon } from './icons';

interface SelectOption { value: string; label: string }

let nextId = 0;

export function Select({ value, options, onChange, label, class: className = '' }: {
  value: string; options: SelectOption[]; onChange: (value: string) => void;
  /** Accessible name when no visible label points at the trigger. */
  label?: string; class?: string;
}) {
  const [open, setOpen] = useState(false);
  const [active, setActive] = useState(-1);
  const [pos, setPos] = useState<{ left: number; top?: number; bottom?: number; width: number; maxHeight: number } | null>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const typed = useRef({ text: '', at: 0 });
  const id = useRef(`sel-${++nextId}`).current;
  const chosen = options.find(o => o.value === value);

  const place = () => {
    const r = trigger.current!.getBoundingClientRect();
    const below = innerHeight - r.bottom - 8, above = r.top - 8;
    const up = below < 220 && above > below;
    setPos({ left: r.left, width: r.width, maxHeight: Math.min(320, up ? above : below) - 4, ...(up ? { bottom: innerHeight - r.top + 4 } : { top: r.bottom + 4 }) });
  };
  const show = () => {
    place();
    setActive(options.length ? Math.max(0, options.findIndex(o => o.value === value)) : -1);
    setOpen(true);
  };
  const close = (focus = true) => { setOpen(false); if (focus) trigger.current?.focus(); };
  const pick = (i: number) => { if (!options[i]) return; close(); if (options[i].value !== value) onChange(options[i].value); };
  /** The option at `to`, or `from` when `to` is past either end. */
  const step = (from: number, to: number) => to >= 0 && to < options.length ? to : from;

  useLayoutEffect(() => { if (open) list.current?.focus(); }, [open]);
  useEffect(() => { if (open) list.current?.querySelector<HTMLElement>('[data-active]')?.scrollIntoView({ block: 'nearest' }); }, [open, active]);
  useEffect(() => {
    if (!open) return;
    const outside = (e: MouseEvent) => { if (!list.current?.contains(e.target as Node) && !trigger.current?.contains(e.target as Node)) close(false); };
    const away = (event: Event) => {
      if (event.type === 'scroll' && event.target instanceof Node && list.current?.contains(event.target)) return;
      close(false);
    };
    addEventListener('mousedown', outside); addEventListener('resize', away); addEventListener('scroll', away, true);
    return () => { removeEventListener('mousedown', outside); removeEventListener('resize', away); removeEventListener('scroll', away, true); };
  }, [open]);

  const onKey = (e: KeyboardEvent) => {
    if (!open) {
      if (['ArrowDown', 'ArrowUp', 'Enter', ' '].includes(e.key)) { e.preventDefault(); show(); }
      return;
    }
    if (e.key === 'ArrowDown') { e.preventDefault(); setActive(step(active, active + 1)); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); setActive(step(active, active - 1)); }
    else if (e.key === 'Home') { e.preventDefault(); setActive(step(-1, 0)); }
    else if (e.key === 'End') { e.preventDefault(); setActive(step(options.length, options.length - 1)); }
    else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); pick(active); }
    else if (e.key === 'Escape') { e.preventDefault(); close(); }
    else if (e.key === 'Tab') close(false);
    else if (e.key.length === 1 && !e.metaKey && !e.ctrlKey) {
      const now = Date.now();
      typed.current = { text: (now - typed.current.at < 700 ? typed.current.text : '') + e.key.toLowerCase(), at: now };
      const hit = options.findIndex(o => o.label.toLowerCase().startsWith(typed.current.text));
      if (hit >= 0) setActive(hit);
    }
  };

  return <>
    <button ref={trigger} type="button" class={`dd ${className}`} aria-label={label}
      aria-haspopup="listbox" aria-expanded={open} aria-controls={open ? id : undefined}
      onClick={() => open ? close() : show()} onKeyDown={onKey}>
      <span class={`sel-value${chosen ? '' : ' placeholder'}`}>{chosen?.label ?? 'Choose…'}</span>
      <Icon name="chevron" size={14} />
    </button>
    {open && pos && <div ref={list} id={id} class="sel-list" role="listbox" tabIndex={-1} aria-label={label}
      aria-activedescendant={active >= 0 ? `${id}-${active}` : undefined} onKeyDown={onKey}
      style={{ left: `${pos.left}px`, minWidth: `${pos.width}px`, maxHeight: `${pos.maxHeight}px`,
        ...(pos.top !== undefined ? { top: `${pos.top}px` } : { bottom: `${pos.bottom}px` }) }}>
      {options.map((o, i) => <div key={o.value} id={`${id}-${i}`} role="option" aria-selected={o.value === value}
        class={`sel-item${i === active ? ' active' : ''}`} data-active={i === active || undefined}
        onMouseMove={() => i !== active && setActive(i)} onMouseDown={e => e.preventDefault()} onClick={() => pick(i)}>
        <span>{o.label}</span>{o.value === value && <span class="sel-check"><Icon name="check" size={14} /></span>}
      </div>)}
    </div>}
  </>;
}
