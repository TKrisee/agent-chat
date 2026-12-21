import { useEffect, useState } from 'preact/hooks';
import type { Engine, UpdateStatus } from '../contract';

export interface UpdateState { status: UpdateStatus | null; check: () => Promise<void> }

/** The release check, read from the app now and every 15 minutes; check() asks GitHub right away. */
export function useUpdate(engine: Engine): UpdateState {
  const [status, setStatus] = useState<UpdateStatus | null>(null);
  useEffect(() => {
    let live = true;
    const load = () => engine.updateStatus().then(next => { if (live) setStatus(next); }).catch(() => undefined);
    void load();
    const timer = setInterval(load, 15 * 60_000);
    return () => { live = false; clearInterval(timer); };
  }, [engine]);
  const check = async () => {
    setStatus(current => current && { ...current, state: 'checking' });
    try { setStatus(await engine.checkForUpdate()); }
    catch { setStatus(current => current && { ...current, state: 'failed', problem: 'The app could not check. Try again.' }); }
  };
  return { status, check };
}
