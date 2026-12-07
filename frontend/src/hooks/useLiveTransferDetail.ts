import { useCallback, useEffect, useRef, useState, type Dispatch, type SetStateAction } from 'react';
import { useTranslation } from 'react-i18next';
import { useApiError } from '../utils/apiError';
import { ApiDisplayError, apiErrorMessage, apiFetch, type ApiJsonResult } from '../utils/apiClient';
import { logger } from '../utils/logger';
import { connectSseLoop } from '../utils/sse';

export type LiveTransferDetailFrame<T> =
  | { kind: 'update'; item: T }
  | { kind: 'deleted' }
  | { kind: 'ignore' };

/**
 * Decodes an SSE frame carrying an array of jobs into a single-job detail frame.
 * Absence of `id` in a valid array is treated as an authoritative deletion.
 */
export function decodeJobListDetailFrame<T extends { id: string }>(
  data: string,
  id: string,
): LiveTransferDetailFrame<T> {
  const jobs = JSON.parse(data) as unknown;
  if (!Array.isArray(jobs)) return { kind: 'ignore' };
  const found = (jobs as T[]).find((job) => job.id === id);
  return found ? { kind: 'update', item: found } : { kind: 'deleted' };
}

export interface LiveTransferDetailAdapter<T> {
  /** Keep adapters module-level or memoized so effects do not reconnect on every render. */
  fetchSnapshot: (id: string, signal: AbortSignal) => Promise<ApiJsonResult<T>>;
  streamUrl: (id: string) => string;
  eventName: string;
  decodeFrame: (data: string, id: string) => LiveTransferDetailFrame<T>;
  normalizeSnapshot?: (item: T) => T;
  loadFailureKey: string;
  snapshotErrorMode?: 'error' | 'ignore';
  abortOnNamedError?: boolean;
  maxRetryDelayMs?: number;
  shouldStopStream?: (item: T) => boolean;
}

export interface UseLiveTransferDetailOptions<T> {
  id: string;
  adapter: LiveTransferDetailAdapter<T>;
  onItem?: (item: NoInfer<T>) => void;
  onReset?: () => void;
}

export interface LiveTransferDetail<T> {
  item: T | null;
  loading: boolean;
  error: string;
  serverUnreachable: boolean;
  reconnect: () => void;
  setItem: Dispatch<SetStateAction<T | null>>;
}

/**
 * Owns a single transfer job's snapshot + SSE live-update lifecycle.
 * Stream frames are authoritative over any in-flight snapshot: once a stream
 * frame arrives, the snapshot request is aborted and its late resolution is
 * ignored.
 */
export function useLiveTransferDetail<T>({
  id,
  adapter,
  onItem,
  onReset,
}: UseLiveTransferDetailOptions<T>): LiveTransferDetail<T> {
  const { t } = useTranslation();
  const translateApiError = useApiError();

  const [item, setItem] = useState<T | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [serverUnreachable, setServerUnreachable] = useState(false);
  const [reconnectNonce, setReconnectNonce] = useState(0);

  const identityRef = useRef({ id, adapter });
  const tRef = useRef(t);
  const translateApiErrorRef = useRef(translateApiError);
  const onItemRef = useRef(onItem);
  const onResetRef = useRef(onReset);

  useEffect(() => {
    tRef.current = t;
    translateApiErrorRef.current = translateApiError;
    onItemRef.current = onItem;
    onResetRef.current = onReset;
  }, [t, translateApiError, onItem, onReset]);

  useEffect(() => {
    const identityChanged = identityRef.current.id !== id || identityRef.current.adapter !== adapter;
    if (identityChanged) {
      identityRef.current = { id, adapter };
      setItem(null);
      setLoading(true);
      setError('');
      setServerUnreachable(false);
    }

    onResetRef.current?.();

    let cancelled = false;
    let hasStreamData = false;
    const snapshotController = new AbortController();
    const streamController = new AbortController();

    void (async () => {
      try {
        const result = await adapter.fetchSnapshot(id, snapshotController.signal);
        if (cancelled || snapshotController.signal.aborted || hasStreamData) return;
        if (result.ok === false) {
          throw new ApiDisplayError(
            apiErrorMessage(result, translateApiErrorRef.current, tRef.current(adapter.loadFailureKey)),
          );
        }
        const normalized = adapter.normalizeSnapshot ? adapter.normalizeSnapshot(result.data) : result.data;
        setItem(normalized);
        setError('');
        setLoading(false);
        onItemRef.current?.(normalized);
      } catch (err: unknown) {
        if (cancelled || snapshotController.signal.aborted || hasStreamData) return;
        if (adapter.snapshotErrorMode === 'ignore') {
          logger.error('Initial detail fetch error', err);
          return;
        }
        setError(err instanceof ApiDisplayError ? err.message : tRef.current(adapter.loadFailureKey));
        setLoading(false);
      }
    })();

    void connectSseLoop({
      url: adapter.streamUrl(id),
      signal: streamController.signal,
      fetchImpl: apiFetch,
      handlers: {
        onEvent: (event, data) => {
          if (cancelled || streamController.signal.aborted) return;
          if (event === 'error') {
            setError(tRef.current(adapter.loadFailureKey));
            setLoading(false);
            if (adapter.abortOnNamedError) {
              setServerUnreachable(true);
              snapshotController.abort();
              streamController.abort();
            }
            return;
          }
          if (event !== adapter.eventName || !data) return;

          let frame: LiveTransferDetailFrame<T>;
          try {
            frame = adapter.decodeFrame(data, id);
          } catch (err) {
            logger.error('Failed to decode detail SSE frame', err);
            return;
          }
          if (frame.kind === 'ignore') return;

          hasStreamData = true;
          snapshotController.abort();
          setServerUnreachable(false);
          setError('');
          setLoading(false);

          if (frame.kind === 'deleted') {
            setItem(null);
            return;
          }

          setItem(frame.item);
          onItemRef.current?.(frame.item);
          if (adapter.shouldStopStream?.(frame.item)) {
            streamController.abort();
          }
        },
        onError: () => {
          // Transport retries are handled by connectSseLoop; keep any loaded
          // snapshot visible while a reconnect is in progress.
        },
      },
      onRetryScheduled: adapter.maxRetryDelayMs !== undefined
        ? (delayMs) => {
            if (!cancelled && delayMs >= adapter.maxRetryDelayMs!) {
              setServerUnreachable(true);
              setLoading(false);
              snapshotController.abort();
              streamController.abort();
            }
          }
        : undefined,
    });

    return () => {
      cancelled = true;
      snapshotController.abort();
      streamController.abort();
    };
  }, [id, adapter, reconnectNonce]);

  const reconnect = useCallback(() => {
    setServerUnreachable(false);
    setError('');
    setReconnectNonce((n) => n + 1);
  }, []);

  return { item, loading, error, serverUnreachable, reconnect, setItem };
}
