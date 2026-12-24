import { useEffect, useLayoutEffect, useRef, useState } from 'preact/hooks';
import { type Attachment, type ControlAction, type Engine, type Member, type Message as M, type SendCommand, UPLOAD_MAX_BYTES, UPLOAD_MAX_FILES } from '../contract';
import { BUILTIN, parseSkillCommand } from './skillCommand';
import { isGrant } from './Message';
import { bytes } from './format';
import { draftId, type DraftId } from './draft';

interface Pending { key: string; name: string; size: number; progress: number; attachment?: Attachment; error?: string }

function loadSkills(engine: Engine) {
  return engine.skills().then(skills => skills.filter(s => !s.archived).map(s => ({ name: s.name, description: s.description, menu: s.command })))
    .catch(() => []);
}
/** When a message to this agent reaches it. */
function reaches(m: Member) {
  if (m.kind !== 'lead' && m.state === 'offline') return 'has finished, so the Lead answers';
  return m.kind !== 'lead' && m.state === 'waiting' ? 'gets it when it starts' : 'gets it right away';
}

// Questions already offered as the reply target, for the whole session, so a
// closed reply bar stays closed when the operator comes back to the chat.
const offeredReplies = new Set<string>();

export function Composer({ engine, channelId, projectId, members, placeholder, replyTo, setReplyTo, offerReplyTo, target, setTarget, onLocal, focusKey }: {
  engine: Engine; channelId: string; projectId?: string; members: Member[]; placeholder: string;
  replyTo: M | null; setReplyTo: (m: M | null) => void;
  /** A current question a typed answer should go to. Offered once, only into an empty composer; closing the reply bar sends a new message instead. */
  offerReplyTo?: M;
  target: Member | null; setTarget: (m: Member | null) => void;
  onLocal?: (command: 'model' | 'open') => void; focusKey?: unknown;
}) {
  const [text, setText] = useState('');
  const [ping, setPing] = useState(true);
  const [files, setFiles] = useState<Pending[]>([]);
  const [sending, setSending] = useState(false);
  const [problem, setProblem] = useState('');
  const [dropping, setDropping] = useState(false);
  const [suggest, setSuggest] = useState(0);
  const list = useRef<HTMLDivElement>(null);
  const input = useRef<HTMLTextAreaElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const draft = useRef<DraftId>();
  const [skills, setSkills] = useState<{ name: string; description?: string; menu: boolean }[]>([]);
  useEffect(() => { void loadSkills(engine).then(setSkills); }, [engine]);
  // The same members feed typed addresses and suggestion choices.
  const mentionable = [...members].sort((a, b) => Number(b.kind === 'lead') - Number(a.kind === 'lead'));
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
  const addressed = [...mentionable].sort((a, b) => b.name.length - a.name.length)
    .map(matchTag).find(match => match !== undefined);
  const recipient = target ?? addressed?.member;
  const skillText = addressed?.rest ?? trimmed;
  const skillCommand = parseSkillCommand(skillText, skills);

  useEffect(() => { input.current?.focus(); }, [focusKey, replyTo?.id, target?.id]);
  // A file dragged into the window can be dropped anywhere in it. The browser
  // calls a picture dragged from the chat itself a file too.
  useEffect(() => {
    let own = false;
    const listen = new AbortController(), { signal } = listen;
    addEventListener('dragstart', () => { own = true; }, { signal });
    addEventListener('dragend', () => { own = false; }, { signal });
    addEventListener('dragenter', e => { if (!own && e.dataTransfer?.types.includes('Files')) setDropping(true); }, { signal });
    return () => listen.abort();
  }, []);
  // Fit the box to its text on every change, including the ones the app makes
  // itself, such as clearing it after a send.
  useLayoutEffect(() => {
    const box = input.current;
    if (!box) return;
    box.style.height = 'auto';
    box.style.height = `${Math.min(box.scrollHeight, 200)}px`;
  }, [text]);
  useEffect(() => { if (replyTo) setPing(replyTo.author.kind !== 'app' && replyTo.author.kind !== 'operator'); }, [replyTo?.id]);
  useEffect(() => {
    if (!offerReplyTo || offeredReplies.has(offerReplyTo.id)) return;
    offeredReplies.add(offerReplyTo.id);
    if (!replyTo && !target && !sending && !text.trim() && files.length === 0) setReplyTo(offerReplyTo);
  }, [offerReplyTo?.id]);

  const sameName = (m: Member) => mentionable.filter(x => x.name === m.name).length > 1;
  // @mention / slash suggestions for the word being typed at the end.
  const word = /(^|\s)([@/][\w-]*)$/.exec(text)?.[2] ?? '';
  const options = word.startsWith('@')
    ? mentionable.filter(m => m.name.toLowerCase().replace(/\s/g, '').startsWith(word.slice(1).toLowerCase()))
        .map(m => ({ key: m.id, label: `@${m.name}`, help: [m.kind === 'worker' && m.doing ? m.doing : sameName(m) ? m.model : '', m.state === 'offline' ? 'finished' : m.state].filter(Boolean).join(', '), member: m }))
    : word.startsWith('/') && (text.trim() === word || skillText === word)
      ? [...(projectId ? [...BUILTIN] : []).filter(([name]) => `/${name}`.startsWith(word)).map(([name, help]) => ({ key: `/${name}`, label: `/${name}`, help, member: undefined as Member | undefined })),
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
    const builtin = projectId && message.startsWith('/') ? message.slice(1).toLowerCase() : '';
    if (builtin === 'model' || builtin === 'open') { onLocal?.(builtin); setText(''); return; }
    if (projectId && BUILTIN.has(builtin)) {
      setSending(true);
      try { await engine.control(projectId, builtin as ControlAction); setText(''); setProblem(''); }
      catch (error) { setProblem(error instanceof Error ? error.message : 'Could not run the command'); }
      finally { setSending(false); }
      return;
    }
    const invoked = skillCommand;
    const commandName = /^\/([a-z0-9][a-z0-9-]*)(?:\s|$)/i.exec(skillText)?.[1].toLowerCase();
    if (commandName && !(projectId && BUILTIN.has(commandName)) && !invoked) {
      setProblem('Choose an active skill from the command menu');
      return;
    }
    const body = invoked ? invoked.rest : message;
    const reply = replyTo?.id;
    const shouldPing = Boolean(reply && ping);
    const question = !invoked && !recipient && replyTo?.card?.type === 'question' && !replyTo.card.answered && !isGrant(replyTo) && ready.length === 0 ? replyTo : undefined;
    const fields = { channelId, text: body, replyTo: reply, ping: shouldPing, attachmentIds: ready, targetMemberId: recipient?.id, ...(invoked ? { skill: invoked.skill } : {}) };
    draft.current = draftId(draft.current, { answers: Boolean(question), ...fields });
    const command: SendCommand = { clientId: draft.current.id, ...fields };
    setSending(true);
    setProblem('');
    try {
      if (question) {
        await engine.answer(question.id, message, undefined, command.clientId);
      } else {
        await engine.send(command);
      }
      setText(''); setReplyTo(null); setTarget(null); setFiles([]);
      draft.current = undefined;
    } catch (error) {
      setProblem(error instanceof Error ? error.message : 'Could not send the message');
    } finally {
      setSending(false);
      requestAnimationFrame(() => input.current?.focus());
    }
  };

  return <>
    {/* The mouse only moves again once the drag is over. */}
    {dropping && <div class="dropping" onMouseMove={() => setDropping(false)} onDragOver={e => e.preventDefault()} onDragLeave={() => setDropping(false)}
      onDrop={e => { e.preventDefault(); setDropping(false); if (e.dataTransfer?.files.length) addFiles(e.dataTransfer.files); input.current?.focus(); }}>
      <div class="dropcard">
        <svg viewBox="0 0 132 84" width="132" height="84" aria-hidden="true">
          <g transform="rotate(-20 34 48)"><rect x="12" y="18" width="44" height="58" rx="5" /><path d="M21 34h26M21 44h26M21 54h16" /></g>
          <g transform="rotate(20 98 48)"><rect x="76" y="18" width="44" height="58" rx="5" /><path d="m92 38-7 8 7 8M104 38l7 8-7 8" /></g>
          <rect x="42" y="6" width="48" height="62" rx="5" /><circle cx="57" cy="24" r="4.5" /><path d="m49 55 12-15 8 9 5-6 9 12z" />
        </svg>
        <b>Add to your message for {recipient?.name ?? (projectId ? 'the lead' : 'the Shop')}</b>
        <span>Drop it anywhere. You can still write something before you send it.</span>
      </div>
    </div>}
    <div class="comp">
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
      {target && <div class={`replybar${replyTo ? ' stacked' : ''}`}>To <b>{target.name}</b><span class="muted">{reaches(target)}</span>
        <button type="button" class="x" aria-label="Cancel direct message" onClick={() => setTarget(null)}>✕</button></div>}
      {skillCommand && <div class="skillbar">Runs skill <b>/{skillCommand.skill}</b> for <b>{recipient ? recipient.name : projectId ? 'the lead' : 'Shop'}</b>
        {!recipient && projectId && <span class="muted">. Type @ to send it to a specific agent.</span>}</div>}
      <form class={`box tall${replyTo || target ? ' joined' : ''}`} onSubmit={e => { e.preventDefault(); void send(); }}>
        {files.length > 0 && <div class="upchips">{files.map(f => <div class="upchip" key={f.key}>
          {f.attachment?.kind === 'image' && <img src={f.attachment.url} alt={f.name} />}
          {f.attachment?.kind === 'video' && <video src={`${f.attachment.url}#t=0.001`} controls playsInline preload="metadata" aria-label={f.name} />}
          {f.attachment?.kind === 'audio' && <audio src={f.attachment.url} controls preload="metadata" aria-label={f.name} />}
          <div class="fn">{f.name}</div><div class="t2">{f.error ? f.error : f.attachment ? `Ready, ${bytes(f.size)}` : `Uploading, ${Math.round(f.progress * 100)} %`}</div>
          {!f.attachment && !f.error && <div class="bar" style="margin-top:5px"><i style={`width:${Math.round(f.progress * 100)}%`}></i></div>}
          <button type="button" class="x" aria-label={`Remove ${f.name}`} onClick={() => setFiles(x => x.filter(y => y.key !== f.key))}>✕</button></div>)}</div>}
        <div class="row">
          <button type="button" class="plus" aria-label="Attach files" title="Attach files" onClick={() => picker.current?.click()}>+</button>
          <input ref={picker} type="file" multiple hidden onChange={e => { const t = e.target as HTMLInputElement; if (t.files) addFiles(t.files); t.value = ''; }} />
          <textarea ref={input} rows={1} value={text} disabled={sending} aria-label={placeholder} placeholder={`${placeholder.replace(/…$/, '')} (${projectId ? '@ to mention, / for commands and skills' : '/ for skills'})`}
            onInput={e => setText((e.target as HTMLTextAreaElement).value)}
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
          <button class="btn pri" type="submit" disabled={sending || uploading || (!text.trim() && !files.some(f => f.attachment))}>{sending ? 'Sending…' : uploading ? 'Uploading…' : 'Send'}</button>
        </div>
      </form>
    </div>
  </>;
}
