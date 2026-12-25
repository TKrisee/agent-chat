import type { Effort, Provider, ProviderStatus } from '../contract';

// Providers are equals. Every list of providers or their models uses one
// neutral order, alphabetical by display name, and one naming helper.

/** A provider's display name; unknown providers show their own id. */
export const providerName = (p?: string) =>
  p === 'codex' ? 'Codex' : p === 'claude' ? 'Claude' : p ? p[0].toUpperCase() + p.slice(1) : '';

export const effortLabel = (e: Effort) => e === 'xhigh' ? 'Extra high' : e[0].toUpperCase() + e.slice(1);

/** The model an agent works on and how hard it thinks: "Claude Sonnet 5.6, high effort". */
export function modelLine(on: { provider?: Provider; model?: string; effort?: Effort }, providers: ProviderStatus[]) {
  return [[providerName(on.provider), modelName(on, providers)].filter(Boolean).join(' '), on.effort && `${effortLabel(on.effort).toLowerCase()} effort`].filter(Boolean).join(', ');
}

/** The same where there is little room: "Sonnet 5.6, high". */
export const modelShort = (on: { provider?: Provider; model?: string; effort?: Effort }, providers: ProviderStatus[]) =>
  [modelName(on, providers), on.effort && effortLabel(on.effort).toLowerCase()].filter(Boolean).join(', ');

const modelName = (on: { provider?: Provider; model?: string }, providers: ProviderStatus[]) =>
  providers.find(p => p.provider === on.provider)?.models?.find(m => m.id === on.model)?.label ?? on.model;

/** Compare providers by display name. */
export const byProviderName = (a?: string, b?: string) => providerName(a).localeCompare(providerName(b));

/** Every provider, in the neutral order. */
export const PROVIDERS: Provider[] = (['codex', 'claude'] as Provider[]).sort(byProviderName);
