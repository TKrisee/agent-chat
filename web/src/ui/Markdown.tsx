// One Markdown renderer for chat messages, cards, threads and skill files.
// marked parses (CommonMark + GFM); we render its tokens as elements, never HTML strings,
// so agent text cannot inject markup. Raw HTML in the source shows as text.
import type { JSX } from 'preact';
import { Lexer, type Token, type Tokens } from 'marked';

export interface MdOptions {
  /** Makes #channel words clickable (chat only). */
  onChannel?: (slug: string) => void;
  /** Chat style: @mentions and #channels are highlighted, single newlines are line breaks. */
  chat?: boolean;
}

type Node = string | JSX.Element;

function externalLink(href: string): string | undefined {
  if (!/^https?:\/\//i.test(href)) return;
  try {
    const url = new URL(href);
    if ((url.protocol === 'https:' || url.protocol === 'http:') && !url.username && !url.password) return url.href;
  } catch { /* Display malformed links as text. */ }
}

const ENTITIES: Record<string, string> = { '&amp;': '&', '&lt;': '<', '&gt;': '>', '&quot;': '"', '&#39;': "'" };
const unescape = (s: string) => s.replace(/&(amp|lt|gt|quot|#39);/g, m => ENTITIES[m]);

// @mentions ("@Worker 2") and #channels inside plain text, chat only.
const CHAT_WORDS = /(?<![\w@])@([A-Za-z][\w-]*(?: \d+\b)?)|(?<![\w&#/])#([a-z0-9][a-z0-9-]*)/g;
function chatText(text: string, o: MdOptions): Node[] {
  if (!o.chat) return [text];
  const out: Node[] = [];
  let last = 0;
  for (const m of text.matchAll(CHAT_WORDS)) {
    if (m.index! > last) out.push(text.slice(last, m.index));
    if (m[1]) out.push(<span class="mention">{m[0]}</span>);
    else { const slug = m[2]; out.push(<span class="chan" onClick={() => o.onChannel?.(slug)}>{m[0]}</span>); }
    last = m.index! + m[0].length;
  }
  if (last < text.length) out.push(text.slice(last));
  return out;
}

function inlineTokens(tokens: Token[] | undefined, o: MdOptions): Node[] {
  const out: Node[] = [];
  for (const t of tokens ?? []) {
    switch (t.type) {
      case 'text': out.push(...((t as Tokens.Text).tokens ? inlineTokens((t as Tokens.Text).tokens, o) : chatText(unescape(t.text ?? t.raw), o))); break;
      case 'escape': out.push(unescape((t as Tokens.Escape).text)); break;
      case 'strong': out.push(<b>{inlineTokens(t.tokens, o)}</b>); break;
      case 'em': out.push(<em>{inlineTokens(t.tokens, o)}</em>); break;
      case 'del': out.push(<s>{inlineTokens(t.tokens, o)}</s>); break;
      case 'codespan': out.push(<code>{unescape((t as Tokens.Codespan).text)}</code>); break;
      case 'br': out.push(<br />); break;
      case 'link': {
        const l = t as Tokens.Link, safe = externalLink(l.href);
        out.push(safe ? <a href={safe} target="_blank" rel="noopener noreferrer">{inlineTokens(l.tokens, o)}</a> : <span class="md-ref" title={l.href}>{inlineTokens(l.tokens, o)}</span>);
        break;
      }
      case 'image': { // never load remote images from agent text; show a link instead
        const im = t as Tokens.Image, safe = externalLink(im.href);
        out.push(safe ? <a href={safe} target="_blank" rel="noopener noreferrer">🖼 {im.text || safe}</a> : im.text);
        break;
      }
      case 'checkbox': out.push(<input type="checkbox" checked={(t as Tokens.Checkbox).checked} disabled />); break;
      default: out.push(t.raw); // html, tag and anything unknown: as typed
    }
  }
  return out;
}

function blockTokens(tokens: Token[], o: MdOptions): JSX.Element[] {
  const out: JSX.Element[] = [];
  for (const t of tokens) {
    switch (t.type) {
      case 'space': case 'def': break;
      case 'paragraph': out.push(<p>{inlineTokens(t.tokens, o)}</p>); break;
      case 'text': out.push(<p>{inlineTokens((t as Tokens.Text).tokens ?? [t], o)}</p>); break;
      case 'heading': { const h = t as Tokens.Heading; const L = `h${Math.min(6, h.depth + 2)}` as 'h3'; out.push(<L class="md-h">{inlineTokens(h.tokens, o)}</L>); break; }
      case 'code': { const c = t as Tokens.Code; out.push(<pre class="md-code" data-lang={c.lang || undefined}>{c.text}</pre>); break; }
      case 'hr': out.push(<hr />); break;
      case 'blockquote': out.push(<blockquote>{blockTokens(t.tokens ?? [], o)}</blockquote>); break;
      case 'list': {
        const l = t as Tokens.List;
        const items = l.items.map(it => <li class={it.task ? 'md-task' : undefined}>{listItem(it, o)}</li>);
        out.push(l.ordered ? <ol start={l.start !== '' && l.start !== 1 ? l.start : undefined}>{items}</ol> : <ul>{items}</ul>);
        break;
      }
      case 'table': {
        const tb = t as Tokens.Table;
        const st = (k: number) => tb.align[k] ? `text-align:${tb.align[k]}` : undefined;
        out.push(<div class="md-table"><table>
          <thead><tr>{tb.header.map((c, k) => <th style={st(k)}>{inlineTokens(c.tokens, o)}</th>)}</tr></thead>
          <tbody>{tb.rows.map(r => <tr>{r.map((c, k) => <td style={st(k)}>{inlineTokens(c.tokens, o)}</td>)}</tr>)}</tbody>
        </table></div>);
        break;
      }
      default: out.push(<p>{t.raw}</p>); // block html and unknown blocks: as typed
    }
  }
  return out;
}

// Tight list items hold inline 'text' tokens; loose ones hold paragraphs. Nested lists are blocks either way.
function listItem(it: Tokens.ListItem, o: MdOptions): Node[] {
  const out: Node[] = [];
  for (const t of it.tokens) {
    if (t.type === 'checkbox') out.push(<input type="checkbox" checked={(t as Tokens.Checkbox).checked} disabled />);
    else if (t.type === 'text' && !it.loose) out.push(...inlineTokens((t as Tokens.Text).tokens ?? [t], o));
    else out.push(...blockTokens([t], o));
  }
  return out;
}

const lexOptions = (o: MdOptions) => ({ gfm: true, breaks: Boolean(o.chat) });

/** Inline Markdown only (no blocks); newlines stay as text. */
export function inline(text: string, o: MdOptions = {}): Node[] {
  return inlineTokens(Lexer.lexInline(text, { gfm: true, breaks: false }), o);
}

/** Inline Markdown where newlines are line breaks (chat). */
export function inlineLines(text: string, o: MdOptions = {}): Node[] {
  return inlineTokens(Lexer.lexInline(text, lexOptions({ ...o, chat: true })), o);
}

/** True when the text needs block layout (lists, headings, code blocks, tables, quotes, several paragraphs). */
export function isBlock(text: string): boolean {
  const blocks = Lexer.lex(text, { gfm: true }).filter(t => t.type !== 'space' && t.type !== 'def');
  return blocks.length > 1 || (blocks.length === 1 && blocks[0].type !== 'paragraph');
}

/** Plain text for previews and notifications: Markdown syntax removed. */
export function plain(text: string): string {
  const flat = (tokens: Token[] | undefined): string => (tokens ?? []).map(tok => {
    const t = tok as Tokens.Generic;
    if (t.type === 'list') return (t as Tokens.List).items.map(i => flat(i.tokens)).join(' ');
    if (t.type === 'table') { const tb = t as Tokens.Table; return [tb.header, ...tb.rows].map(r => r.map(c => flat(c.tokens)).join(' ')).join(' '); }
    if (t.type === 'code' || t.type === 'codespan' || t.type === 'escape') return unescape(t.text ?? '');
    if (t.type === 'br' || t.type === 'space' || t.type === 'hr') return ' ';
    if (t.type === 'checkbox' || t.type === 'def') return '';
    if (t.tokens) return flat(t.tokens) + (t.type === 'paragraph' || t.type === 'heading' ? ' ' : '');
    return unescape(t.text ?? t.raw);
  }).join('');
  return flat(Lexer.lex(text, { gfm: true })).replace(/\s+/g, ' ').trim();
}

export function Markdown({ text, onChannel, chat, class: className }: { text: string; class?: string } & MdOptions) {
  const o: MdOptions = { onChannel, chat };
  let body = text.replace(/\r\n/g, '\n');
  const front: JSX.Element[] = [];
  if (!chat && body.startsWith('---\n')) {
    const end = body.indexOf('\n---', 4);
    if (end > 0) {
      front.push(<div class="md-front">{body.slice(4, end).split('\n').filter(l => l.includes(':')).map(l => {
        const k = l.slice(0, l.indexOf(':')).trim(), v = l.slice(l.indexOf(':') + 1).trim().replace(/^"(.*)"$/, '$1');
        return <><span class="k">{k}</span><span>{v}</span></>;
      })}</div>);
      body = body.slice(end + 4);
    }
  }
  return <div class={`md${chat ? ' md-chat' : ''}${className ? ' ' + className : ''}`}>{front}{blockTokens(Lexer.lex(body, lexOptions(o)), o)}</div>;
}
