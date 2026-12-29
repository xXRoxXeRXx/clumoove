import { useEffect, useEffectEvent } from 'react';
import type { ApiJsonResult } from '../utils/apiClient';

export interface PollingOptions<T> {
  /** Identifies what is polled. Null stops polling; a change restarts it. */
  id: string | null;
  intervalMs: number;
  load: () => Promise<ApiJsonResult<T>>;
  onData: (data: T) => void;
}

/**
 * Repeats a request while `id` is set. Failed requests are skipped, and answers
 * that arrive after polling stopped or moved to another `id` are dropped.
 */
export function usePolling<T>({ id, intervalMs, load, onData }: PollingOptions<T>): void {
  const request = useEffectEvent(load);
  const receive = useEffectEvent(onData);

  useEffect(() => {
    if (id === null) return;
    let stopped = false;
    const timer = window.setInterval(() => {
      void request().then((result) => {
        if (!stopped && result.ok !== false) receive(result.data);
      });
    }, intervalMs);
    return () => {
      stopped = true;
      window.clearInterval(timer);
    };
  }, [id, intervalMs]);
}
