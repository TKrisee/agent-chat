import { useEffect, useRef, useState } from 'preact/hooks';
import type { JSX } from 'preact';
import type { Engine, Rule } from '../contract';

/** The right panel's list of what holds for all work on the project. */
export function RulesTab({ engine, projectId, rules, tabs }: { engine: Engine; projectId: string; rules: Rule[]; tabs: JSX.Element }) {
  const [editing, setEditing] = useState('');
  const [problem, setProblem] = useState('');
  const change = async (id: string, text: string) => {
    try {
      if (rules.some(rule => rule.text === text && rule.id !== id)) throw new Error('That rule is there already.');
      await engine.changeRule(projectId, id, text);
      setProblem('');
    } catch (e) {
      setProblem(e instanceof Error ? e.message : 'Could not save the rule');
      throw e;
    }
  };
  return <aside class="right" aria-label="Project rules"><div class="rh">Rules {tabs}</div><div class="rb">
    <p class="pm">What always holds in this project. Every agent gets these rules with its work. Tell the Lead a new one in the chat, or write it here.</p>
    {rules.map(rule => editing === rule.id
      ? <RuleField key={rule.id} label="Change the rule" text={rule.text} save={text => change(rule.id, text).then(() => setEditing(''))} close={() => setEditing('')} />
      : <div key={rule.id} class="rule">
        <button type="button" class="rule-text" title="Change" onClick={() => setEditing(rule.id)}>{rule.text}</button>
        <button type="button" class="x" aria-label={`Remove the rule: ${rule.text}`} title="Remove" onClick={e => { if (e.detail < 2) void change(rule.id, '').catch(() => {}); /* the next rule is under a second click */ }}>×</button>
      </div>)}
    <RuleField label="Add a rule" text="" save={text => change('', text)} />
    {problem && <p class="send-error" role="alert">{problem}</p>}
  </div></aside>;
}

function RuleField({ label, text, save, close }: { label: string; text: string; save: (text: string) => Promise<void>; close?: () => void }) {
  const [draft, setDraft] = useState(text);
  const [saving, setSaving] = useState(false);
  const field = useRef<HTMLTextAreaElement>(null);
  useEffect(() => { if (close) field.current?.focus(); }, []);
  const ready = draft.trim() !== '' && draft.trim() !== text;
  const submit = async () => {
    if (!ready || saving) return;
    setSaving(true);
    try { await save(draft.trim()); setDraft(''); } catch { /* the list says why, and the text stays */ } finally { setSaving(false); }
  };
  return <form class="edit-box rule-field" onSubmit={e => { e.preventDefault(); void submit(); }}>
    <textarea aria-label={label} placeholder={label} rows={close ? 4 : 2} maxLength={300} value={draft} ref={field}
      onInput={e => setDraft(e.currentTarget.value)}
      onKeyDown={e => { if (e.key === 'Escape') close?.(); if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); void submit(); } }} />
    {(close || draft.trim()) && <div class="rule-acts"><button type="submit" class="btn pri" disabled={!ready || saving}>{close ? 'Save' : 'Add'}</button>
      {close && <button type="button" class="btn" onClick={close}>Cancel</button>}</div>}
  </form>;
}
