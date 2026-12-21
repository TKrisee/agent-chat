import { useEffect, useRef, useState } from 'preact/hooks';
import type { Attachment, ControlAction, Engine, Member, Message as M, SendCommand } from '../contract';
import { UPLOAD_MAX_BYTES, UPLOAD_MAX_FILES } from '../contract';
import { BUILTIN, parseSkillCommand, isOperatorSkill } from './skillCommand';

interface Pending { key: string; name: string; size: number; progress: number; attachment?: Attachment; error?: string }

const CONTROLS: ControlAction[] = ['stop', 'pause', 'resume'];
export const SLASH = [
  { cmd: '/stop', help: 'Stop running turns now (no model turn)' },
  { cmd: '/pause', help: 'Let running turns finish and start nothing new' },
  { cmd: '/resume', help: 'Continue the project' },
  { cmd: '/model', help: 'Change the models this project uses' },
  { cmd: '/open', help: 'Open or start the delivered app' },
];

function loadSkills(engine: Engine) {
  return engine.skills().then(v => v.skills.filter(s => s.state === 'active').map(s => ({ name: s.name, description: s.description, menu: isOperatorSkill(s) })))
    .catch(() => []);
}
export function Composer({ engine, channelId, projectId, threadOf, members, placeholder, replyTo, setReplyTo, target, setTarget, onLocal, focusKey }: {
  engine: Engine; channelId: string; projectId?: string; threadOf?: string; members: Member[]; placeholder: string;
  replyTo: M | null; setReplyTo: (m: M | null) => void;
  target: Member | null; setTarget: (m: Member | null) => void;
  onLocal?: (command: 'model' | 'open') => void; focusKey?: unknown;
}) {
  const [text, setText] = useState('');
  const [ping, setPing] = useState(true);
  const [files, setFiles] = useState<Pending[]>([]);
  const [sending, setSending] = useState(false);
  const [problem, setProblem] = useState('');
  const [suggest, setSuggest] = useState(0);
  const list = useRef<HTMLDivElement>(null);
  const draft = useRef<SendCommand | null>(null);
  const input = useRef<HTMLTextAreaElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const [skills, setSkills] = useState<{ name: string; description?: string; menu: boolean }[]>([]);
  useEffect(() => { void loadSkills(engine).then(setSkills); }, [engine]);
  // The same active members feed typed addresses and suggestion choices.
  const mentionable = members.filter(m => m.state !== 'offline').sort((a, b) => Number(b.kind === 'lead') - Number(a.kind === 'lead'));
  const trimmed = text.trim();
  const leading = /^(\/[a-z0-9][a-z0-9-]*)(?:\s+|$)/i.exec(trimmed);
  const matchTag = (member: Member) => {
    const tag = `@${member.name}`.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const before = new RegExp(`^${tag}(?=\\s|$)`, 'i').exec(trimmed);
    if (before) return { member, rest: trimmed.slice(before[0].length).trim() };
    const after = leading && new RegExp(`^${tag}(?=\\s|$)`, 'i').exec(trimmed.slice(leading[0].length));
    if (after && leading) return { member, rest: `${leading[1]} ${trimmed.slice(leading[0].length + after[0].length).trim()}` };
    const end = new RegExp(`\\s${tag}$`, 'i').exec(trimmed);
    if (end) return { member, rest: trimmed.slice(0, end.index).trim() };
  };
  const addressed = threadOf ? undefined : [...mentionable].sort((a, b) => b.name.length - a.name.length)
    .map(matchTag).find(match => match !== undefined);
  const unavailable = !threadOf && (target
    ? !mentionable.some(m => m.id === target.id)
    : !addressed && members.some(m => m.state === 'offline' && matchTag(m)));
  const recipient = target ?? addressed?.member;
  const skillText = addressed?.rest ?? trimmed;
  const skillCommand = threadOf ? null : parseSkillCommand(skillText, skills);

  useEffect(() => { input.current?.focus(); }, [focusKey, replyTo?.id, target?.id]);
  useEffect(() => { if (replyTo) setPing(replyTo.author.kind !== 'app' && replyTo.author.kind !== 'operator'); }, [replyTo?.id]);

  const sameName = (m: Member) => mentionable.filter(x => x.name === m.name).length > 1;
  // @mention / slash suggestions for the word being typed at the end.
  const word = /(^|\s)([@/][\w-]*)$/.exec(text)?.[2] ?? '';
  const options = word.startsWith('@')
    ? mentionable.filter(m => m.name.toLowerCase().replace(/\s/g, '').startsWith(word.slice(1).toLowerCase()))
        .map(m => ({ key: m.id, label: `@${m.name}`, help: [m.kind === 'worker' && m.doing ? m.doing : sameName(m) ? m.model : '', m.state].filter(Boolean).join(', '), member: m }))
    : word.startsWith('/') && (text.trim() === word || skillText === word) && !threadOf
      ? [...(projectId ? SLASH : []).filter(c => c.cmd.startsWith(word)).map(c => ({ key: c.cmd, label: c.cmd, help: c.help, member: undefined as Member | undefined })),
         ...skills.filter(s => s.menu && `/${s.name}`.startsWith(word.toLowerCase()) && !BUILTIN.has(s.name)).sort((a, b) => a.name.localeCompare(b.name))
           .map(s => ({ key: `skill:${s.name}`, label: `/${s.name}`, help: s.description ?? '', member: undefined as Member | undefined }))]
      : [];
  // Keep the highlighted suggestion visible while arrowing through a long list.
  useEffect(() => { list.current?.querySelector('.sg.sel')?.scrollIntoView({ block: 'nearest' }); }, [suggest, options.length]);
  const pick = (o: (typeof options)[number]) => {
    if (o.member) { setText(text.slice(0, text.length - word.length) + `@${o.member.name} `); setTarget(o.member); }
    else setText(o.key.startsWith('skill:') ? (trimmed.startsWith('@') && addressed ? `@${addressed.member.name} ${o.label} ` : `${o.label} `) : o.label);
    setSuggest(0);
    input.current?.focus();
  };

  const addFiles = (list: FileList | File[]) => {
    const incoming = Array.from(list);
    const room = UPLOAD_MAX_FILES - files.length;
    if (incoming.length > room) setProblem(`At most ${UPLOAD_MAX_FILES} files per message`);
    for (const file of incoming.slice(0, Math.max(0, room))) {
      const key = crypto.randomUUID();
      if (file.size > UPLOAD_MAX_BYTES) {
        setFiles(f => [...f, { key, name: file.name, size: file.size, progress: 0, error: 'Over 50 MB' }]);
        continue;
      }
      setFiles(f => [...f, { key, name: file.name, size: file.size, progress: 0 }]);
      engine.upload(channelId, file, p => setFiles(f => f.map(x => x.key === key ? { ...x, progress: p } : x)))
        .then(attachment => setFiles(f => f.map(x => x.key === key ? { ...x, progress: 1, attachment } : x)))
        .catch(error => setFiles(f => f.map(x => x.key === key ? { ...x, error: error instanceof Error ? error.message : 'Upload failed' } : x)));
    }
  };

  const uploading = files.some(f => !f.attachment && !f.error);
  const send = async () => {
    const message = text.trim();
    const ready = files.filter(f => f.attachment).map(f => f.attachment!.id);
    if ((!message && ready.length === 0) || sending || uploading) return;
    const exact = message.toLowerCase();
    if (projectId && CONTROLS.includes(exact.slice(1) as ControlAction) && exact.startsWith('/')) {
      setSending(true);
      try { await engine.control(projectId, exact.slice(1) as ControlAction); setText(''); setProblem(''); }
      catch (error) { setProblem(error instanceof Error ? error.message : 'Could not run the command'); }
      finally { setSending(false); }
      return;
    }
    if (projectId && (exact === '/model' || exact === '/open')) { onLocal?.(exact.slice(1) as 'model' | 'open'); setText(''); return; }
    if (unavailable) {
      setProblem('That agent is no longer available. Choose another recipient or remove the mention');
      return;
    }
    const invoked = skillCommand;
    const commandName = /^\/([a-z0-9][a-z0-9-]*)(?:\s|$)/i.exec(skillText)?.[1].toLowerCase();
    if (!threadOf && commandName && !BUILTIN.has(commandName) && !invoked) {
      setProblem('Choose an active skill from the command menu');
      return;
    }
    const body = invoked ? invoked.rest : message;
    const reply = replyTo?.id;
    const shouldPing = Boolean(reply && ping);
    const previous = draft.current;
    const command: SendCommand = previous && previous.text === body && previous.skill === invoked?.skill && previous.replyTo === reply && previous.ping === shouldPing &&
        previous.targetMemberId === (threadOf ? undefined : recipient?.id) && previous.attachmentIds.join() === ready.join()
      ? previous
      : { clientId: crypto.randomUUID(), channelId, text: body, replyTo: reply, ping: shouldPing, attachmentIds: ready, threadOf, targetMemberId: threadOf ? undefined : recipient?.id, ...(invoked ? { skill: invoked.skill } : {}) };
    draft.current = command;
    setSending(true);
    setProblem('');
    try {
      if (!invoked && !recipient && replyTo?.card?.type === 'question' && !replyTo.card.answered && ready.length === 0) {
        await engine.answer(replyTo.id, message);
      } else {
        await engine.send(command);
      }
      setText(''); setReplyTo(null); setTarget(null); setFiles([]);
      draft.current = null;
    } catch (error) {
      setProblem(error instanceof Error ? error.message : 'Could not send the message');
    } finally {
      setSending(false);
      requestAnimationFrame(() => input.current?.focus());
    }
  };

  return (
    <div class="comp" onDragOver={e => e.preventDefault()} onDrop={e => { e.preventDefault(); if (e.dataTransfer?.files.length) addFiles(e.dataTransfer.files); }}>
      {problem && <p class="send-error" role="alert">{problem}. Your draft is still here.</p>}
      {options.length > 0 && <div class="suggest" role="listbox" ref={list}>
        {options.map((o, i) => <>
          {o.key.startsWith('skill:') && (i === 0 || !options[i - 1].key.startsWith('skill:')) && <div class="sg-head">Skills</div>}
          <button type="button" role="option" aria-selected={i === suggest} title={o.help} class={`sg${i === suggest ? ' sel' : ''}`} onMouseDown={e => { e.preventDefault(); pick(o); }}>
            <b>{o.label}</b><span>{o.help}</span></button></>)}
      </div>}
      {replyTo && <div class="replybar">Replying to <b>{replyTo.author.name}</b>
        <button type="button" class={`ping${ping ? '' : ' off'}`} onClick={() => setPing(!ping)}>@ {ping ? 'ON' : 'OFF'}</button>
        <button type="button" class="x" aria-label="Cancel reply" onClick={() => setReplyTo(null)}>✕</button></div>}
      {target && <div class={`replybar${replyTo ? ' stacked' : ''}`}>Direct to <b>{target.name}</b><span class="muted">{target.state === 'running' ? 'steered into its running turn' : 'goes to its next turn'}</span>
        <button type="button" class="x" aria-label="Cancel direct message" onClick={() => setTarget(null)}>✕</button></div>}
      {skillCommand && <div class="skillbar">Runs skill <b>/{skillCommand.skill}</b> for <b>{recipient ? recipient.name : projectId ? 'the lead' : 'Shop'}</b>
        {!recipient && projectId && <span class="muted">. Type @ to send it to a specific agent.</span>}</div>}
      <form class={`box tall${replyTo || target ? ' joined' : ''}`} onSubmit={e => { e.preventDefault(); void send(); }}>
        {files.length > 0 && <div class="upchips">{files.map(f => <div class="upchip" key={f.key}>
          {f.name}<div class="t2">{f.error ? f.error : f.attachment ? `Ready, ${Math.round(f.size / 1000)} KB` : `Uploading, ${Math.round(f.progress * 100)} %`}</div>
          {!f.attachment && !f.error && <div class="bar" style="margin-top:5px"><i style={`width:${Math.round(f.progress * 100)}%`}></i></div>}
          <button type="button" class="x" aria-label={`Remove ${f.name}`} onClick={() => setFiles(x => x.filter(y => y.key !== f.key))}>✕</button></div>)}</div>}
        <div class="row">
          <button type="button" class="plus" aria-label="Attach files" title="Attach files" onClick={() => picker.current?.click()}>+</button>
          <input ref={picker} type="file" multiple hidden onChange={e => { const t = e.target as HTMLInputElement; if (t.files) addFiles(t.files); t.value = ''; }} />
          <textarea ref={input} rows={1} value={text} disabled={sending} aria-label={placeholder} placeholder={placeholder}
            onInput={e => { const t = e.target as HTMLTextAreaElement; setText(t.value); t.style.height = 'auto'; t.style.height = `${Math.min(t.scrollHeight, 200)}px`; }}
            onPaste={e => { const list = e.clipboardData?.files; if (list && list.length) { e.preventDefault(); addFiles(list); } }}
            onKeyDown={e => {
              if (options.length) {
                if (e.key === 'ArrowDown') { e.preventDefault(); setSuggest((suggest + 1) % options.length); return; }
                if (e.key === 'ArrowUp') { e.preventDefault(); setSuggest((suggest - 1 + options.length) % options.length); return; }
                if (e.key === 'Tab' || (e.key === 'Enter' && !text.trim().startsWith('/'))) { e.preventDefault(); pick(options[Math.min(suggest, options.length - 1)]); return; }
              }
              if (e.key === 'Escape') { setReplyTo(null); setTarget(null); }
              if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); void send(); }
            }} />
          <span class="hint">{uploading ? 'Uploading…' : projectId ? '@ to mention, / for commands and skills' : '/ for skills, Enter to send'}</span>
          <button class="btn pri" type="submit" disabled={sending || uploading || (!text.trim() && !files.some(f => f.attachment))}>{sending ? 'Sending…' : 'Send'}</button>
        </div>
      </form>
    </div>
  );
}
