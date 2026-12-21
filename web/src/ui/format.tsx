// Inline chat formatting (bold, italic, code, links, @mentions, #channels, line breaks) from the shared Markdown renderer.
import type { JSX } from 'preact';
import { inlineLines } from './Markdown';

export function fmt(text: string, onChannel?: (slug: string) => void): JSX.Element[] {
  return inlineLines(text, { chat: true, onChannel }).map(part => typeof part === 'string' ? <>{part}</> : part);
}

export const time = (iso: string) => new Date(iso).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
export const slug = (name: string) => name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '');
