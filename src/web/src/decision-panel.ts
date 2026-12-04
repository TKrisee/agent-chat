import './decision-panel.css';

// Outstanding decisions panel: pending approvals (binary Approve/Deny) and
// pending product questions (structured choices or free-text replies).
// The server is authoritative; local state only holds drafts, in-flight locks,
// frozen retry payloads, and short-lived outcome notices.

export type HistoricalChoice = {option_a:string; option_b:string; status:'approved'|'denied'; at:string; note?:string};
export type ChoiceOption = {id:string; label:string};
export type Choice = {mode:'single'|'multiple'; options:ChoiceOption[]; min_selections:number; max_selections:number; selected_ids?:string[]};
type DecisionMessage = {id:string; room_id?:string; approval_id?:string; at?:string;};
export type ProductQuestion = {message_id:string; project_id:string; task_id:string; sender:string; room_id?:string; title:string; body:string; choice?:Choice; answerable:boolean; unavailable_reason:string};
export type PanelApproval = {id:string; status:string; retired?:boolean; title?:string; body?:string; project_id?:string; position?:number; room_id?:string; message_id?:string;};

export type DecisionHost = {
 messages:()=>DecisionMessage[];
 activeRoom:()=>string;
 approvals:()=>PanelApproval[];
 projectName:(id:string)=>string;
 jumpToDecision:(target:{messageId:string;roomId:string})=>boolean|Promise<boolean>;
 refreshState:()=>Promise<void>;
 rerender:()=>void;
};

type ChoicePayload = {selected_ids:string[]; note?:string};
type ChoiceDraft = {selected:string[]; note:string};
type Notice = {text:string; createdGen:number; room:string};

const esc = (s:unknown) => String(s ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]!));
const domId = (prefix:string, id:string) => prefix + '-' + id.replace(/[^A-Za-z0-9_-]/g, '_');
const bytes = (text:string) => new TextEncoder().encode(text).length;

// ---- Session-backed storage -------------------------------------------------
const memory = new Map<string,string>();
function readStore(key:string):string|undefined {
 try { return sessionStorage.getItem(key) ?? undefined; } catch { return memory.get(key); }
}
function writeStore(key:string, value:string|undefined):void {
 try { if(value===undefined)sessionStorage.removeItem(key); else sessionStorage.setItem(key,value); }
 catch { if(value===undefined)memory.delete(key); else memory.set(key,value); }
}
function storeKeys(prefix:string):string[] {
 const keys:string[] = [];
 try { for(let i=0;i<sessionStorage.length;i++){const key=sessionStorage.key(i);if(key?.startsWith(prefix))keys.push(key);} }
 catch { for(const key of memory.keys())if(key.startsWith(prefix))keys.push(key); }
 return keys;
}

const approvalNotePrefix = 'agent-chat.approval-note:';
const choiceDraftPrefix = 'agent-chat.choice-draft:';
const choiceFrozenPrefix = 'agent-chat.choice-frozen:';

/** Approval note drafts, shared by inline and panel cards and kept for the browser session. */
export const approvalDrafts = {
 get:(id:string):string|undefined => readStore(approvalNotePrefix+id),
 set:(id:string, value:string):void => writeStore(approvalNotePrefix+id, value ? value : undefined),
 delete:(id:string):void => writeStore(approvalNotePrefix+id, undefined),
};
/** One lock per approval, shared by the inline buttons and the panel. */
export const approvalBusy = new Set<string>();
export const approvalErrors = new Map<string,string>();

function choiceDraft(id:string):ChoiceDraft {
 try {
  const value = JSON.parse(readStore(choiceDraftPrefix+id) || 'null') as Partial<ChoiceDraft>|null;
  return {selected:Array.isArray(value?.selected)?value!.selected.filter((x):x is string=>typeof x==='string'):[], note:typeof value?.note==='string'?value.note:''};
 } catch { return {selected:[],note:''}; }
}
function saveChoiceDraft(id:string, draft:ChoiceDraft):void {
 writeStore(choiceDraftPrefix+id, draft.selected.length || draft.note ? JSON.stringify(draft) : undefined);
}
function frozenPayload(id:string):ChoicePayload|undefined {
 try {
  const value = JSON.parse(readStore(choiceFrozenPrefix+id) || 'null') as ChoicePayload|null;
  if(!value || !Array.isArray(value.selected_ids))return undefined;
  return value.note===undefined ? {selected_ids:value.selected_ids} : {selected_ids:value.selected_ids, note:String(value.note)};
 } catch { return undefined; }
}
const setFrozen = (id:string, payload:ChoicePayload|undefined) => writeStore(choiceFrozenPrefix+id, payload ? JSON.stringify(payload) : undefined);
function clearChoice(id:string):void { writeStore(choiceDraftPrefix+id, undefined); setFrozen(id, undefined); choiceErrors.delete(id); }

// ---- State -------------------------------------------------------------------
let host:DecisionHost|undefined;
let questions:ProductQuestion[] = [];
let questionsLoaded = false;
let questionsUnsupported = false;
let questionsError = '';
let completedGen = 0;
const choiceBusy = new Set<string>();
const availability = new Map<string,string>();
const choiceErrors = new Map<string,string>();
const notices = new Map<string,Notice>();
const localChoices = new Map<string,Choice>();
let knownApprovals = new Map<string,string>();
let lastMessages:unknown; let lastApprovals:unknown; let lastOk = false;
let lastMarkup = '';
let focusKey = '';

const panel = document.createElement('section');
panel.className = 'decision-panel';
panel.setAttribute('aria-labelledby','decision-panel-heading');
panel.hidden = true;
const live = document.createElement('div');
live.id = 'decision-live';
live.className = 'sr-only';
live.setAttribute('role','status');
live.setAttribute('aria-live','polite');

function announce(text:string):void {
 live.textContent = '';
 window.setTimeout(()=>{live.textContent = text;}, 30);
}

// ---- Data normalisation --------------------------------------------------------
export function normalizeChoice(raw:unknown):Choice|undefined {
 if(!raw || typeof raw!=='object')return undefined;
 const value = raw as Record<string,unknown>;
 const seen = new Set<string>();
 const options = (Array.isArray(value.options)?value.options:[]).flatMap(option=>{
  const o = option as Record<string,unknown>|null;
  if(!o || typeof o.id!=='string' || !o.id || seen.has(o.id))return [];
  seen.add(o.id);
  return [{id:o.id, label:typeof o.label==='string' && o.label ? o.label : o.id}];
 });
 if(!options.length)return undefined;
 const mode = value.mode==='multiple' ? 'multiple' : 'single';
 const int = (x:unknown, fallback:number) => typeof x==='number' && Number.isInteger(x) ? x : fallback;
 let max = mode==='single' ? 1 : Math.max(1, Math.min(int(value.max_selections, options.length), options.length));
 let min = Math.max(0, Math.min(int(value.min_selections, 1), max));
 if(mode==='single'){min = Math.min(min,1);max = 1;}
 const selected = Array.isArray(value.selected_ids) ? value.selected_ids.filter((x):x is string=>typeof x==='string') : undefined;
 return {mode, options, min_selections:min, max_selections:max, ...(selected?{selected_ids:selected}:{})};
}
function normalizeQuestions(raw:unknown):ProductQuestion[] {
 const list = Array.isArray(raw) ? raw : raw && typeof raw==='object' && Array.isArray((raw as {questions?:unknown}).questions) ? (raw as {questions:unknown[]}).questions : [];
 const seen = new Set<string>();
 return list.flatMap(item=>{
  const q = item as Record<string,unknown>|null;
  if(!q || typeof q.message_id!=='string' || !q.message_id || seen.has(q.message_id))return [];
  seen.add(q.message_id);
  const str = (x:unknown) => typeof x==='string' ? x : '';
  const choice = normalizeChoice(q.choice);
  const answerable = q.answerable!==false;
  return [{message_id:q.message_id, project_id:str(q.project_id), task_id:str(q.task_id), sender:str(q.sender), room_id:str(q.room_id), title:str(q.title), body:str(q.body), ...(choice?{choice}:{}), answerable, unavailable_reason:answerable ? '' : str(q.unavailable_reason).trim() || 'This question cannot be answered right now.'}];
 });
}
async function errorText(response:Response):Promise<string> {
 let text = '';
 try { text = (await response.text()).trim(); } catch { /* Use the fallback. */ }
 if(text.startsWith('{')){
  try { const value = JSON.parse(text) as {error?:unknown}; if(typeof value.error==='string')text = value.error.trim(); } catch { /* Plain text. */ }
 }
 if(text.length>500)text = text.slice(0,500)+'…';
 return text || `The request was rejected (HTTP ${response.status}).`;
}

/** Adapter for pending approvals. Swap for a GET endpoint if one is added later. */
function loadApprovals():PanelApproval[] {
 return (host?.approvals() || []).filter(a=>a.status==='pending' && !a.retired);
}
/** First line or sentence of visible text, truncated at a word boundary. */
function leadLine(text:string):string {
 const line = text.split('\n').map(s=>s.trim()).find(Boolean) || '';
 const sentence = line.match(/^.+?[.?!](?=\s|$)/)?.[0] || line;
 const chars = Array.from(sentence);
 if(chars.length<=120)return sentence;
 const cut = chars.slice(0,120).join(''), space = cut.lastIndexOf(' ');
 return (space>60 ? cut.slice(0,space) : cut).trimEnd()+'…';
}
// The operator-facing rendition leads, except for the known historical transport header.
const questionTitle = (q:ProductQuestion) => (q.body.startsWith('Product question from ') ? leadLine(q.title) : leadLine(q.body)) || leadLine(q.title) || 'Open question';

function questionRoom(q:ProductQuestion):string {
 return q.room_id || host?.messages().find(m=>m.id===q.message_id)?.room_id || '';
}
function approvalMessage(a:PanelApproval):DecisionMessage|undefined {
 const messages = host?.messages() || [];
 if(a.message_id)return messages.find(m=>m.id===a.message_id);
 const linked = messages.filter(m=>m.approval_id===a.id);
 return linked.length===1 ? linked[0] : undefined;
}
function approvalRoom(a:PanelApproval):string {
 return a.room_id || approvalMessage(a)?.room_id || '';
}
const previousRooms = new Map<string,string>();
function visibleQuestions(room:string):ProductQuestion[] {
 return room ? questions.filter(q=>q.answerable && questionRoom(q)===room && !notices.has('question:'+q.message_id)) : [];
}
function visibleApprovals(room:string):PanelApproval[] {
 return room ? loadApprovals().filter(a=>!!(a.message_id || approvalMessage(a)?.id) && approvalRoom(a)===room && !notices.has('approval:'+a.id)) : [];
}
const collapsedDecisionRooms = new Set<string>();
let jumpFailureRoom = '';
function messageAt(id:string):string {
 const list = host?.messages();
 const found = Array.isArray(list) ? (list as {id?:unknown; at?:unknown}[]).find(m=>m?.id===id) : undefined;
 return typeof found?.at==='string' ? found.at : '';
}
function relativeTime(at:string):string {
 const time = Date.parse(at);
 if(Number.isNaN(time))return '';
 const seconds = Math.round((time-Date.now())/1000), abs = Math.abs(seconds);
 const format = new Intl.RelativeTimeFormat(undefined,{numeric:'auto'});
 if(abs<45)return 'just now';
 if(abs<3600)return format.format(Math.round(seconds/60),'minute');
 if(abs<86400)return format.format(Math.round(seconds/3600),'hour');
 return format.format(Math.round(seconds/86400),'day');
}
/** Short hints for pending questions whose headings are identical. */
function distinguishHints(list:ProductQuestion[]):Map<string,string> {
 const hints = new Map<string,string>();
 const groups = new Map<string,ProductQuestion[]>();
 for(const q of list){const key = questionTitle(q).toLowerCase();groups.set(key,[...(groups.get(key)||[]),q]);}
 for(const group of groups.values()){
  if(group.length<2)continue;
  const candidates = group.map((q,index)=>{
   const others = group.filter(x=>x!==q);
   const label = q.choice?.options.find(o=>others.every(x=>!x.choice?.options.some(p=>p.label===o.label)))?.label;
   if(label)return `option “${label}”`;
   const project = host?.projectName(q.project_id) || '';
   if(project && others.every(x=>(host?.projectName(x.project_id)||'')!==project))return project;
   const asked = relativeTime(messageAt(q.message_id));
   if(asked && others.every(x=>relativeTime(messageAt(x.message_id))!==asked))return `asked ${asked}`;
   return `${index+1} of ${group.length}`;
  });
  group.forEach((q,index)=>hints.set(q.message_id, candidates.filter(c=>c===candidates[index]).length>1 ? `${index+1} of ${group.length}` : candidates[index]));
 }
 return hints;
}
const pendingQuestion = (id:string) => questions.find(q=>q.message_id===id);
export function decisionCount():number {
 const room = host?.activeRoom() || '';
 return visibleApprovals(room).length + visibleQuestions(room).length;
}
export const decisionPanelBusy = () => choiceBusy.size>0;

// ---- Question list -------------------------------------------------------------
let fetchInFlight:Promise<void>|null = null; let fetchAgain = false;
export function fetchQuestions():Promise<void> {
 if(fetchInFlight){fetchAgain = true;return fetchInFlight;}
 fetchInFlight = (async()=>{do {fetchAgain = false;await loadQuestionsOnce();} while(fetchAgain);})().finally(()=>{fetchInFlight = null;});
 return fetchInFlight;
}
async function loadQuestionsOnce():Promise<void> {
 const before = new Set(questions.map(q=>q.message_id));
 const oldQuestions = questions;
 let next:ProductQuestion[];
 try {
  const response = await fetch('/api/product-questions',{cache:'no-store',signal:AbortSignal.timeout(8000)});
  if(response.status===404){questionsUnsupported = true;questionsError = '';next = [];}
  else if(!response.ok)throw new Error(String(response.status));
  else {questionsUnsupported = false;questionsError = '';next = normalizeQuestions(await response.json());}
 } catch {
  questionsError = 'Could not refresh questions. Showing the last loaded list.';
  completedGen++;expireNotices();renderPanel();
  return;
 }
 const changes:string[] = [];
 for(const q of next){
  const room = questionRoom(q);
  if(room)previousRooms.set('question:'+q.message_id, room);
  const previous = availability.get(q.message_id);
  const now = q.answerable ? '' : q.unavailable_reason;
  if(room && room===host?.activeRoom() && now && previous!==now)changes.push(`${questionTitle(q)}: ${now}`);
  else if(room && room===host?.activeRoom() && !now && previous)changes.push(`${questionTitle(q)} can be answered again.`);
  availability.set(q.message_id, now);
 }
 for(const id of [...availability.keys()])if(!next.some(q=>q.message_id===id))availability.delete(id);
 if(changes.length)announce(changes.join(' '));
 questions = next;
 questionsLoaded = true;
 completedGen++;
 const pending = new Set(next.map(q=>q.message_id));
 for(const id of before){
  if(pending.has(id) || choiceBusy.has(id) || notices.has('question:'+id))continue;
  const draft = choiceDraft(id);
  if(draft.selected.length || draft.note || frozenPayload(id) || choiceErrors.has(id))noteGone('question:'+id, id);
 }
 if(!questionsUnsupported){
  for(const prefix of [choiceDraftPrefix, choiceFrozenPrefix])for(const key of storeKeys(prefix)){
   const id = key.slice(prefix.length);
   if(!pending.has(id) && !choiceBusy.has(id))writeStore(key, undefined);
  }
 }
 expireNotices();
 const changed = JSON.stringify(oldQuestions)!==JSON.stringify(next);
 if(changed)host?.rerender(); else renderPanel();
}
function noteGone(key:string, id:string):void {
 notices.set(key,{text:key.startsWith('approval:')?'This approval is no longer pending.':'This question is no longer pending.', createdGen:completedGen, room:previousRooms.get(key)||''});
 if(key.startsWith('question:'))clearChoice(id);
 if(previousRooms.get(key)===host?.activeRoom())announce(key.startsWith('approval:')?'This approval is no longer pending.':'This question is no longer pending.');
}
function expireNotices():void {
 for(const [key,notice] of notices)if(completedGen>=notice.createdGen+2)notices.delete(key);
}

// ---- Approvals -----------------------------------------------------------------
export function setApprovalNote(id:string, value:string, source?:HTMLTextAreaElement):void {
 approvalDrafts.set(id, value);
 document.querySelectorAll<HTMLTextAreaElement>('textarea[data-approval-note],textarea[data-panel-approval-note]').forEach(el=>{
  if(el!==source && (el.dataset.approvalNote===id || el.dataset.panelApprovalNote===id))el.value = value;
 });
}
export function submitApproval(id:string, decision:string):void {
 if(!host || (decision!=='approved' && decision!=='denied') || approvalBusy.has(id) || !loadApprovals().some(a=>a.id===id))return;
 const note = (approvalDrafts.get(id) || '').trim();
 if(bytes(note)>4096){approvalErrors.set(id,'The note must be at most 4096 UTF-8 bytes.');announce('The note must be at most 4096 UTF-8 bytes.');host.rerender();return;}
 approvalBusy.add(id);approvalErrors.delete(id);host.rerender();
 const currentHost = host;
 void (async()=>{
  let outcome:'ok'|'rejected'|'uncertain' = 'uncertain'; let text = '';
  try {
   const body = note ? JSON.stringify({decision,note}) : JSON.stringify({decision});
   const response = await fetch(`/api/approvals/${encodeURIComponent(id)}`,{method:'POST',headers:{'Content-Type':'application/json'},body,signal:AbortSignal.timeout(15000)});
   if(response.ok)outcome = 'ok';
   else if(response.status<500){outcome = 'rejected';text = await errorText(response);}
  } catch { /* Outcome unknown: refresh before offering a retry. */ }
  try { await currentHost.refreshState(); } catch { /* Keep the last known state. */ }
  const stillPending = loadApprovals().some(a=>a.id===id);
  if(outcome==='ok'){approvalDrafts.delete(id);announce(decision==='approved'?'Approval recorded.':'Denial recorded.');}
  else if(!stillPending){approvalDrafts.delete(id);approvalErrors.delete(id);noteGone('approval:'+id, id);}
  else {
   const message = text || 'Could not record the decision. Please try again.';
   approvalErrors.set(id, message);announce(message);
  }
  approvalBusy.delete(id);
  knownApprovals = new Map(loadApprovals().map(a=>[a.id, a.title || '']));
  currentHost.rerender();
 })();
}

// ---- Choices -------------------------------------------------------------------
function selectedIn(choice:Choice, ids:string[]):string[] { return choice.options.map(o=>o.id).filter(id=>ids.includes(id)); }
function ruleText(choice:Choice):string {
 if(choice.mode==='single')return choice.min_selections===0 ? 'Choose at most one option.' : 'Choose one option.';
 const {min_selections:min, max_selections:max} = choice;
 if(min===max)return `Choose ${max} ${max===1?'option':'options'}.`;
 if(min===0)return `Choose up to ${max} options.`;
 return `Choose ${min} to ${max} options.`;
}
function submitChoice(id:string):void {
 const q = pendingQuestion(id);
 if(!host || !q?.choice || questionRoom(q)!==host.activeRoom() || !q.answerable || choiceBusy.has(id) || notices.has('question:'+id))return;
 let payload = frozenPayload(id);
 if(!payload){
  const draft = choiceDraft(id);
  const ids = selectedIn(q.choice, draft.selected);
  if(ids.length<q.choice.min_selections || ids.length>q.choice.max_selections){
   const message = ruleText(q.choice);
   choiceErrors.set(id, message);announce(message);host?.rerender();
   document.querySelector<HTMLInputElement>(`.chat-choice[data-choice-form="${CSS.escape(id)}"] input:not(:disabled)`)?.focus();
   return;
  }
  const note = draft.note.trim();
  if(bytes(note)>4096){choiceErrors.set(id,'The comment must be at most 4096 UTF-8 bytes.');announce('The comment must be at most 4096 UTF-8 bytes.');host?.rerender();return;}
  payload = note ? {selected_ids:ids, note} : {selected_ids:ids};
  setFrozen(id, payload);
 }
 const frozen = payload;
 choiceBusy.add(id);choiceErrors.delete(id);host?.rerender();
 const currentHost = host;
 void (async()=>{
  let outcome:'ok'|'conflict'|'rejected'|'uncertain' = 'uncertain'; let text = ''; let canonical:Choice|undefined;
  try {
   const response = await fetch(`/api/messages/${encodeURIComponent(id)}/choose`,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(frozen),signal:AbortSignal.timeout(15000)});
   if(response.ok){outcome = 'ok';try {canonical = normalizeChoice(((await response.json()) as {choice?:unknown})?.choice);} catch { /* Use the sent selection. */ }}
   else if(response.status===409){outcome = 'conflict';text = await errorText(response);}
   else if(response.status>=400 && response.status<500){outcome = 'rejected';text = await errorText(response);}
  } catch { /* Outcome unknown. */ }
  if(outcome==='ok'){
   const choice:Choice = canonical?.selected_ids ? {...q.choice!, selected_ids:canonical.selected_ids} : {...q.choice!, selected_ids:frozen.selected_ids};
   localChoices.set(id, choice);
   clearChoice(id);
   const labels = labelsFor(choice);
   notices.set('question:'+id,{text:`Answered: ${labels}`, createdGen:completedGen, room:questionRoom(q)});
   if(questionRoom(q)===host?.activeRoom())announce(`Answer recorded: ${labels}.`);
   choiceBusy.delete(id);
   currentHost.rerender();
   await Promise.all([currentHost.refreshState().catch(()=>undefined), fetchQuestions()]);
   return;
  }
  if(outcome==='rejected'){
   setFrozen(id, undefined);choiceErrors.set(id, text);announce(text);
   choiceBusy.delete(id);host?.rerender();
   return;
  }
  // Conflict or unknown outcome: refetch before showing the result.
  await Promise.all([currentHost.refreshState().catch(()=>undefined), fetchQuestions()]);
  choiceBusy.delete(id);
  if(!questionsError && !pendingQuestion(id)){noteGone('question:'+id, id);host?.rerender();return;}
  if(outcome==='conflict'){setFrozen(id, undefined);choiceErrors.set(id, text);announce(text);}
  else {
   const message = 'Could not confirm the answer. Retry sends the same answer.';
   choiceErrors.set(id, message);announce(message);
  }
  host?.rerender();
 })();
}
function labelsFor(choice:Choice):string {
 const ids = choice.selected_ids || [];
 return ids.map(id=>choice.options.find(o=>o.id===id)?.label || id).join(', ') || 'No options selected';
}

/** Render controls only inside the exact operator-visible source message. */
export function choiceMarkup(message:{id:string; room_id?:string; choice?:unknown}):string {
 const choice = normalizeChoice(message.choice);
 const resolved = choice?.selected_ids!==undefined ? choice : localChoices.get(message.id);
 if(resolved)return `<div class="choice-summary" role="status">Selected: ${esc(labelsFor(resolved))}</div>`;
 const q = pendingQuestion(message.id);
 const room = message.room_id || host?.activeRoom();
 if(q?.choice && room && questionRoom(q)===room && !notices.has('question:'+message.id))return chatChoiceForm(q);
 const notice = notices.get('question:'+message.id);
 if(notice && notice.room===room)return `<p class="decision-outcome" role="status">${esc(notice.text)}</p>`;
 if(q && !q.answerable && room && questionRoom(q)===room)return `<p class="decision-unavailable">${esc(q.unavailable_reason)}</p>`;
 if(!choice)return '';
 return `<div class="choice-summary pending">Options: ${choice.options.map(o=>esc(o.label)).join(' · ')}</div>`;
}
export function historicalChoiceMarkup(choice:HistoricalChoice, displayTime:string):string {
 const status = choice.status==='approved' ? 'Approved' : 'Denied';
 const options = [choice.option_a, choice.option_b].map(label =>
  `<label class="decision-option"><input type="radio" disabled><span>${esc(label)}</span></label>`
 ).join('');
 return `<div class="chat-choice historical-choice"><fieldset disabled><legend>Alternatives originally offered</legend><div class="decision-options">${options}</div></fieldset><div class="approval-status"><span>Original response: ${status} · <time datetime="${esc(choice.at)}">${esc(displayTime)}</time></span>${choice.note ? `<p>${esc(choice.note)}</p>` : ''}</div></div>`;
}

/** Composer quote fallback for a reply to a question that is not loaded in the chat. */
export function decisionQuote(id:string):string {
 const q = pendingQuestion(id);
 return q ? `<strong>Question</strong><span>${esc(Array.from(questionTitle(q)).slice(0,160).join(''))}</span>` : '';
}

// ---- Rendering -------------------------------------------------------------------
function chatChoiceForm(q:ProductQuestion):string {
 const key = 'question:'+q.message_id, base = domId('dq', q.message_id);
 const choice = q.choice!, busy = choiceBusy.has(q.message_id), frozen = frozenPayload(q.message_id), error = choiceErrors.get(q.message_id);
 const draft = choiceDraft(q.message_id);
 const selected = frozen ? frozen.selected_ids : draft.selected;
 const note = frozen ? frozen.note || '' : draft.note;
 const unavailable = !q.answerable;
 const locked = busy || !!frozen || unavailable;
 const type = choice.mode==='single' ? 'radio' : 'checkbox';
 const describedBy = `${base}-rule${unavailable?` ${base}-unavailable`:''}${error?` ${base}-error`:''}`;
 const submitDescribedBy = [unavailable?`${base}-unavailable`:'', error?`${base}-error`:''].filter(Boolean).join(' ');
 return `<form class="chat-choice" data-choice-form="${esc(q.message_id)}" aria-busy="${busy}" novalidate><fieldset ${locked?'disabled':''} aria-describedby="${describedBy}"><legend id="${base}-legend">${esc(questionTitle(q))}</legend><p class="decision-rule" id="${base}-rule">${esc(ruleText(choice))}</p><div class="decision-options">${choice.options.map(o=>`<label class="decision-option"><input type="${type}" name="${base}-choice" value="${esc(o.id)}" data-choice-option="${esc(q.message_id)}" data-fk="${esc(key)}|opt|${esc(o.id)}" ${selected.includes(o.id)?'checked':''}><span>${esc(o.label)}</span></label>`).join('')}</div><label class="decision-note">Comment (optional)<textarea data-choice-note="${esc(q.message_id)}" data-fk="${esc(key)}|note" maxlength="4096" rows="2">${esc(note)}</textarea></label></fieldset><div class="decision-actions"><button type="submit" data-fk="${esc(key)}|submit" ${busy || unavailable?'disabled':''} ${submitDescribedBy?`aria-describedby="${submitDescribedBy}"`:''}>${busy?'Submitting…':frozen?'Retry same answer':'Submit answer'}</button>${frozen && !busy && !unavailable?`<button type="button" data-choice-edit="${esc(q.message_id)}" data-fk="${esc(key)}|edit">Change answer</button>`:''}</div>${unavailable?`<p class="decision-unavailable" id="${base}-unavailable">${esc(q.unavailable_reason)}</p>`:''}${error?`<p class="decision-error" id="${base}-error">${esc(error)}</p>`:''}</form>`;
}
function decisionLink(key:string, messageId:string, title:string, kind:string):string {
 return `<li><a class="decision-link" href="#message-${encodeURIComponent(messageId)}" data-fk="${esc(key)}" data-decision-target="${esc(messageId)}"><span>${esc(title)}</span><small>${esc(kind)}</small></a></li>`;
}
function panelMarkup():string {
 const room = host?.activeRoom() || '';
 if(!room)return '';
 const approvals = visibleApprovals(room);
 const questions = visibleQuestions(room);
 const count = approvals.length + questions.length;
 const expanded = !collapsedDecisionRooms.has(room);
 const heading = `<div class="decision-head"><h2><button type="button" id="decision-panel-heading" data-fk="decision-heading" aria-controls="decision-panel-items" aria-expanded="${expanded}">Waiting for you (${count})</button></h2></div>`;
 if(!expanded)return heading+'<div id="decision-panel-items" hidden></div>';
 const hints = distinguishHints(questions);
 const links = approvals.map(a=>{
  const messageId = a.message_id || approvalMessage(a)?.id || '';
  return decisionLink('approval:'+a.id, messageId, leadLine(a.title || '') || 'Approval request', 'Approval');
 });
 for(const q of questions){
  const hint = hints.get(q.message_id);
  const title = questionTitle(q)+(hint ? ' · '+hint : '');
  links.push(decisionLink('question:'+q.message_id, q.message_id, title, 'Question'));
 }
 return `${heading}<div id="decision-panel-items">${room===jumpFailureRoom?'<p class="decision-load-error" role="status">The original message is unavailable.</p>':''}${count?'':'<p class="decision-empty">Nothing is waiting for you.</p>'}${questionsError?`<p class="decision-load-error">${esc(questionsError)}</p>`:''}${links.length?`<ul class="decision-list">${links.join('')}</ul>`:''}</div>`;
}
function renderPanel():void {
 if(!host)return;
 const markup = panelMarkup();
 if(markup!==lastMarkup){
  const active = document.activeElement instanceof HTMLElement && panel.contains(document.activeElement) ? document.activeElement : null;
  const lost = !document.activeElement || document.activeElement===document.body;
  const key = active?.dataset.fk || (active || lost ? focusKey : '');
  const selection = active instanceof HTMLTextAreaElement ? [active.selectionStart, active.selectionEnd] : undefined;
  lastMarkup = markup;
  panel.innerHTML = markup;
  panel.hidden = !markup;
  if(key && panel.isConnected)restoreFocus(key, selection);
 }
 syncBadge();
}
function restoreFocus(key:string, selection?:number[]):void {
 if(!key)return;
 const target = Array.from(panel.querySelectorAll<HTMLElement>('[data-fk]')).find(el=>el.dataset.fk===key && !(el as HTMLButtonElement).disabled);
 const fallback = panel.querySelector<HTMLElement>('#decision-panel-heading');
 const next = target || fallback;
 if(!next)return;
 next.focus({preventScroll:true});
 if(selection && next instanceof HTMLTextAreaElement)next.setSelectionRange(selection[0], selection[1]);
}
function syncBadge():void {
 const toggle = document.getElementById('work-toggle');
 if(!toggle)return;
 const count = decisionCount();
 let badge = toggle.querySelector<HTMLElement>('.decision-badge');
 if(!count){badge?.remove();if(toggle.getAttribute('aria-describedby')==='decision-badge')toggle.removeAttribute('aria-describedby');return;}
 if(!badge){badge = document.createElement('span');badge.className = 'decision-badge';badge.id = 'decision-badge';toggle.append(badge);}
 const text = `<span aria-hidden="true">${count>99?'99+':count}</span><span class="sr-only">${count} ${count===1?'decision':'decisions'} waiting</span>`;
 if(badge.innerHTML!==text)badge.innerHTML = text;
 toggle.setAttribute('aria-describedby','decision-badge');
}

// ---- Events ----------------------------------------------------------------------
type ChatChoiceFocus = {key:string; selection?:[number,number]};
export function captureChatChoiceFocus():ChatChoiceFocus|undefined {
 const active = document.activeElement;
 if(!(active instanceof HTMLElement) || !active.closest('.chat-choice') || !active.dataset.fk)return;
 return {key:active.dataset.fk, ...(active instanceof HTMLTextAreaElement ? {selection:[active.selectionStart,active.selectionEnd]} : {})};
}
export function restoreChatChoiceFocus(snapshot?:ChatChoiceFocus):void {
 if(!snapshot)return;
 const target = document.querySelector<HTMLElement>(`.chat-choice [data-fk="${CSS.escape(snapshot.key)}"]:not(:disabled)`);
 if(!target)return;
 target.focus({preventScroll:true});
 if(snapshot.selection && target instanceof HTMLTextAreaElement)target.setSelectionRange(...snapshot.selection);
}

function bindPanel():void {
 panel.addEventListener('focusin', event=>{focusKey = (event.target as HTMLElement).dataset.fk || '';});
 document.addEventListener('focusin', event=>{if(!panel.contains(event.target as Node))focusKey = '';});
 panel.addEventListener('click', event=>{
  const control = (event.target as HTMLElement).closest<HTMLElement>('button,a');
  const room = host?.activeRoom();
  if(!control || !room)return;
  if(control.id==='decision-panel-heading'){
   if(collapsedDecisionRooms.has(room))collapsedDecisionRooms.delete(room); else collapsedDecisionRooms.add(room);
   renderPanel();
   return;
  }
  if(control.dataset.decisionTarget){
   event.preventDefault();
   jumpFailureRoom = '';
   renderPanel();
   void Promise.resolve(host?.jumpToDecision({messageId:control.dataset.decisionTarget,roomId:room})).then(found=>{
    if(!found && room===host?.activeRoom()){jumpFailureRoom=room;renderPanel();}
   }, ()=>{
    if(room===host?.activeRoom()){jumpFailureRoom=room;renderPanel();}
   });
  }
 });
 document.addEventListener('change', event=>{
  const input = event.target;
  if(!(input instanceof HTMLInputElement) || !input.form?.classList.contains('chat-choice'))return;
  const id = input.dataset.choiceOption;
  const q = id ? pendingQuestion(id) : undefined;
  if(!id || !q?.choice || !q.answerable || frozenPayload(id) || choiceBusy.has(id))return;
  const inputs = Array.from(input.form.querySelectorAll<HTMLInputElement>('input[data-choice-option]'));
  let selected = inputs.filter(el=>el.checked).map(el=>el.value);
  if(q.choice.mode==='multiple' && selected.length>q.choice.max_selections){
   input.checked = false;
   selected = selected.filter(x=>x!==input.value);
   announce(`You can choose at most ${q.choice.max_selections} options.`);
  }
  saveChoiceDraft(id,{...choiceDraft(id), selected:selectedIn(q.choice, selected)});
  if(choiceErrors.delete(id))host?.rerender();
 });
 document.addEventListener('input', event=>{
  const el = event.target;
  if(!(el instanceof HTMLTextAreaElement) || !el.form?.classList.contains('chat-choice'))return;
  const id = el.dataset.choiceNote;
  if(!id || frozenPayload(id) || pendingQuestion(id)?.answerable===false)return;
  saveChoiceDraft(id,{...choiceDraft(id), note:el.value});
 });
 document.addEventListener('submit', event=>{
  const form = event.target;
  if(!(form instanceof HTMLFormElement) || !form.classList.contains('chat-choice') || !form.dataset.choiceForm)return;
  event.preventDefault();
  submitChoice(form.dataset.choiceForm);
 });
 document.addEventListener('click', event=>{
  const button = (event.target as HTMLElement).closest<HTMLButtonElement>('.chat-choice [data-choice-edit]');
  const id = button?.dataset.choiceEdit;
  if(!id || choiceBusy.has(id))return;
  setFrozen(id, undefined);choiceErrors.delete(id);host?.rerender();
  restoreChatChoiceFocus({key:'question:'+id+'|submit'});
 });
}

// ---- Host integration --------------------------------------------------------------
export function initDecisionPanel(next:DecisionHost):void {
 if(host)return;
 host = next;
 bindPanel();
 document.body.append(live);
}
/** Re-attach the persistent panel after the app re-renders. */
export function mountDecisionPanel(slot:HTMLElement|null):void {
 if(!host)return;
 const restore = focusKey && (!document.activeElement || document.activeElement===document.body);
 const textarea = panel.querySelector<HTMLTextAreaElement>(`textarea[data-fk="${CSS.escape(focusKey)}"]`);
 const selection = textarea ? [textarea.selectionStart, textarea.selectionEnd] : undefined;
 if(slot && panel.parentElement!==slot)slot.prepend(panel);
 renderPanel();
 if(restore && slot && panel.isConnected)restoreFocus(focusKey, selection);
}
/** Called after each state poll; refetches questions on load, reconnect and data changes. */
export function decisionStateRefreshed(ok:boolean):void {
 if(!host)return;
 const reconnect = ok && !lastOk;
 lastOk = ok;
 if(!ok)return;
 const messages = host.messages(), approvals = host.approvals();
 const pendingApprovals = new Map(loadApprovals().map(a=>{
  const room = approvalRoom(a);
  if(room)previousRooms.set('approval:'+a.id, room);
  return [a.id, a.title || ''];
 }));
 for(const [id] of knownApprovals){
  if(pendingApprovals.has(id) || approvalBusy.has(id) || notices.has('approval:'+id))continue;
  if(approvalDrafts.get(id) || approvalErrors.has(id)){approvalErrors.delete(id);approvalDrafts.delete(id);noteGone('approval:'+id, id);}
 }
 for(const key of storeKeys(approvalNotePrefix)){const id = key.slice(approvalNotePrefix.length);if(!pendingApprovals.has(id) && !approvalBusy.has(id))writeStore(key, undefined);}
 knownApprovals = pendingApprovals;
 if(reconnect || !questionsLoaded || messages!==lastMessages || approvals!==lastApprovals){
  lastMessages = messages;lastApprovals = approvals;
  void fetchQuestions();
 }
 renderPanel();
}
