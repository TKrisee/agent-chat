/** An on/off switch: a button with the switch role, labelled for screen readers. */
export function Switch({ on, set, label }: { on: boolean; set: (v: boolean) => void; label: string }) {
  return <button type="button" role="switch" aria-checked={on} aria-label={label} class={`sw${on ? '' : ' off'}`} onClick={() => set(!on)} />;
}
