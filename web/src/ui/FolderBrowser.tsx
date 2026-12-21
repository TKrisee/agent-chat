import { useEffect, useRef, useState } from 'preact/hooks';
import type { Engine, FolderListing } from '../contract';

/** In-app folder chooser backed by the engine's folder listing (works on any OS). */
export function FolderBrowser({ engine, start, onPick, onClose, newFolder, onTypePath }: {
  engine: Engine; start?: string; onPick: (path: string) => void; onClose: () => void; newFolder?: boolean; onTypePath?: () => void;
}) {
  const [at, setAt] = useState<FolderListing | null>(null);
  const [problem, setProblem] = useState('');
  const [leaf, setLeaf] = useState('');
  const request = useRef(0);
  const open = async (path?: string, fallback = false) => {
    const id = ++request.current;
    try {
      const listing = await engine.listFolders(path);
      if (id === request.current) { setAt(listing); setProblem(''); }
    } catch (error) {
      if (id !== request.current) return;
      if (path && fallback) { void open(); return; }
      setProblem(error instanceof Error ? error.message : 'Could not open that folder');
    }
  };
  useEffect(() => { void open(start?.replace(/^~(?=\/|$)/, '') ? start : undefined, true); return () => { request.current++; }; }, []);
  useEffect(() => { const esc = (e: KeyboardEvent) => e.key === 'Escape' && onClose(); addEventListener('keydown', esc); return () => removeEventListener('keydown', esc); }, []);
  const crumbs = at ? crumbsOf(at.path) : [];
  const name = leaf.trim();
  const windows = Boolean(at && /^(?:[A-Za-z]:|\\\\)/.test(at.path));
  const duplicate = at?.dirs.some(d => d.name.toLowerCase() === name.toLowerCase());
  const invalid = !name || name === '.' || name === '..' || /[\\/<>:"|?*\x00-\x1f]/.test(name) ||
    windows && (/^(?:con|prn|aux|nul|com[1-9]|lpt[1-9])(?:\.|$)/i.test(name) || /[. ]$/.test(name));
  const selected = at && newFolder && !invalid && !duplicate ? `${at.path.replace(/[\\/]$/, '')}${windows ? '\\' : '/'}${name}` : undefined;
  return <div class="overlay" onMouseDown={e => e.target === e.currentTarget && onClose()}>
    <div class="folder-browser" role="dialog" aria-label="Choose a folder">
      <div class="pop-head"><b>Choose a folder</b><button type="button" class="x" aria-label="Close" onClick={onClose}>✕</button></div>
      <div class="fb-path">
        {at && <button type="button" class="bt" onClick={() => void open(at.home)}>Home</button>}
        {at?.parent && <button type="button" class="bt" aria-label="Up one folder" onClick={() => void open(at.parent)}>↑ Up</button>}
        <span class="fb-crumbs">{crumbs.map((c, i) => <><button type="button" class="link-btn" onClick={() => void open(c.path)}>{c.name}</button>{i < crumbs.length - 1 && c.path !== '/' && <span class="muted">/</span>}</>)}</span>
      </div>
      {problem && <p class="send-error" role="alert">{problem}</p>}
      <div class="fb-list" role="listbox" aria-label="Folders">
        {!at && !problem && <p class="muted">Loading…</p>}
        {at && at.dirs.length === 0 && <p class="muted">No folders here.</p>}
        {at?.dirs.map(d => <button type="button" role="option" class="fb-item" onDblClick={newFolder ? undefined : () => onPick(d.path)} onClick={() => void open(d.path)}>
          <span class="fb-ico" aria-hidden="true">📁</span>{d.name}</button>)}
      </div>
      {newFolder && <div class="fb-foot">
        <label>New folder name <input class="field" aria-label="New folder name" value={leaf} maxLength={120}
          onInput={e => setLeaf(e.currentTarget.value)} /></label>
        {duplicate && <span class="muted" role="status">A folder with that name already exists here.</span>}
      </div>}
      <div class="fb-foot"><span class="muted fb-current" title={at?.path}>{at?.path}</span>
        {onTypePath && <button type="button" class="bt" onClick={onTypePath}>Type a path</button>}
        <button type="button" class="bt" onClick={onClose}>Cancel</button>
        <button type="button" class="btn pri" disabled={newFolder ? !selected : !at}
          onClick={() => { const path = newFolder ? selected : at?.path; if (path) onPick(path); }}>{newFolder ? 'Use new folder' : 'Use this folder'}</button></div>
    </div>
  </div>;
}

function crumbsOf(path: string): { name: string; path: string }[] {
  const win = /^[A-Za-z]:[\\/]/.test(path);
  const sep = win ? '\\' : '/';
  const parts = path.split(/[\\/]/).filter(Boolean);
  const out: { name: string; path: string }[] = win ? [] : [{ name: '/', path: '/' }];
  parts.forEach((name, i) => out.push({ name, path: (win ? '' : '/') + parts.slice(0, i + 1).join(sep) + (win && i === 0 ? sep : '') }));
  return out;
}
