import type { Engine } from './contract';
import { httpEngine } from './http-engine';

export const DEMO = import.meta.env.DEV && import.meta.env.VITE_AGENTCHAT_DEMO === '1';

export async function makeEngine(): Promise<Engine> {
  if (DEMO) {
    const { mockEngine } = await import('./mock/engine');
    return mockEngine();
  }
  return httpEngine();
}
