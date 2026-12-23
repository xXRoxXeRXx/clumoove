import { describe, expect, it, vi } from 'vitest';
import type { ThumbnailFetchResult } from '../api/files';
import { createThumbnailLoader, type ThumbnailFetcher } from './thumbnailLoader';

function createFakeUrlFactory() {
  let counter = 0;
  return (blob: Blob) => `blob:fake-${++counter}-${blob.size}`;
}

async function flushMicrotasks(): Promise<void> {
  await Promise.resolve();
  await Promise.resolve();
}

describe('createThumbnailLoader', () => {
  it('fetches a thumbnail through the injected fetcher, caches it, and serves repeat requests without refetching', async () => {
    const mockBlob = new Blob(['image-bytes-100'], { type: 'image/jpeg' });
    const fetchThumbnail = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: mockBlob,
      status: 200,
    });

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
    });

    const firstCallback = vi.fn();
    loader.requestThumbnail(
      { profileId: 'p1', ref: 'ref-1', size: 'lg' },
      firstCallback,
    );

    await flushMicrotasks();

    expect(fetchThumbnail).toHaveBeenCalledTimes(1);
    expect(fetchThumbnail).toHaveBeenCalledWith(
      'p1',
      'ref-1',
      256,
      256,
      expect.any(AbortSignal),
    );
    expect(firstCallback).toHaveBeenCalledWith('blob:fake-1-15');
    expect(loader.getCachedThumbnail('p1', 'ref-1', 'lg')).toBe('blob:fake-1-15');

    const secondCallback = vi.fn();
    loader.requestThumbnail(
      { profileId: 'p1', ref: 'ref-1', size: 'lg' },
      secondCallback,
    );

    expect(secondCallback).toHaveBeenCalledWith('blob:fake-1-15');
    expect(fetchThumbnail).toHaveBeenCalledTimes(1);
  });

  it('isolates cache and failure state between separate loader instances', async () => {
    const fetchA = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: new Blob(['aaa'], { type: 'image/jpeg' }),
      status: 200,
    });
    const fetchB = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: null,
      status: 415,
    });

    const loaderA = createThumbnailLoader({
      fetchThumbnail: fetchA,
      createObjectUrl: createFakeUrlFactory(),
    });
    const loaderB = createThumbnailLoader({
      fetchThumbnail: fetchB,
      createObjectUrl: createFakeUrlFactory(),
    });

    loaderA.requestThumbnail({ profileId: 'p1', ref: 'ref-1', size: 'lg' }, vi.fn());
    loaderB.requestThumbnail({ profileId: 'p1', ref: 'ref-1', size: 'lg' }, vi.fn());
    await flushMicrotasks();

    expect(loaderA.getCachedThumbnail('p1', 'ref-1', 'lg')).toBe('blob:fake-1-3');
    expect(loaderA.isThumbnailPermanentlyFailed('p1', 'ref-1', 'lg')).toBe(false);
    expect(loaderB.getCachedThumbnail('p1', 'ref-1', 'lg')).toBeNull();
    expect(loaderB.isThumbnailPermanentlyFailed('p1', 'ref-1', 'lg')).toBe(true);
  });

  it('reuses a cached lg thumbnail for sm requests without calling the fetcher again', async () => {
    const mockBlob = new Blob(['lg-thumbnail-data'], { type: 'image/jpeg' });
    const fetchThumbnail = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: mockBlob,
      status: 200,
    });

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
    });

    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-1', size: 'lg' }, vi.fn());
    await flushMicrotasks();

    const smCallback = vi.fn();
    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-1', size: 'sm' }, smCallback);

    expect(smCallback).toHaveBeenCalledWith('blob:fake-1-17');
    expect(loader.getCachedThumbnail('p1', 'ref-1', 'sm')).toBe('blob:fake-1-17');
    expect(fetchThumbnail).toHaveBeenCalledTimes(1);
  });

  it('returns a cached sm thumbnail as fallback when looking up lg', async () => {
    const fetchThumbnail = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: new Blob(['sm-data'], { type: 'image/jpeg' }),
      status: 200,
    });

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
    });

    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-sm', size: 'sm' }, vi.fn());
    await flushMicrotasks();

    expect(loader.getCachedThumbnail('p1', 'ref-sm', 'lg')).toBe('blob:fake-1-7');
  });

  it('marks permanent failure across all sizes for 415 and skips subsequent fetches', async () => {
    const fetchThumbnail = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: null,
      status: 415,
    });

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
    });

    const firstCallback = vi.fn();
    loader.requestThumbnail(
      { profileId: 'p1', ref: 'ref-unsupported', size: 'lg' },
      firstCallback,
    );

    await flushMicrotasks();

    expect(firstCallback).toHaveBeenCalledWith(null);
    expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-unsupported', 'lg')).toBe(true);
    expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-unsupported', 'sm')).toBe(true);

    const secondCallback = vi.fn();
    loader.requestThumbnail(
      { profileId: 'p1', ref: 'ref-unsupported', size: 'sm' },
      secondCallback,
    );

    expect(secondCallback).toHaveBeenCalledWith(null);
    expect(fetchThumbnail).toHaveBeenCalledTimes(1);
  });

  it('marks permanent failure only for the requested size on 404', async () => {
    const fetchThumbnail = vi.fn<ThumbnailFetcher>().mockResolvedValue({
      blob: null,
      status: 404,
    });

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
    });

    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-missing', size: 'lg' }, vi.fn());
    await flushMicrotasks();

    expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-missing', 'lg')).toBe(true);
    expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-missing', 'sm')).toBe(false);
  });

  it('retries on 429 after backoff and caches the eventual result without marking permanently failed', async () => {
    vi.useFakeTimers();
    try {
      const mockBlob = new Blob(['image-bytes-retry'], { type: 'image/jpeg' });
      const fetchThumbnail = vi
        .fn<ThumbnailFetcher>()
        .mockResolvedValueOnce({ blob: null, status: 429 })
        .mockResolvedValueOnce({ blob: mockBlob, status: 200 });

      const loader = createThumbnailLoader({
        fetchThumbnail,
        createObjectUrl: createFakeUrlFactory(),
        backoffMs429: 1500,
      });

      const callback = vi.fn();
      loader.requestThumbnail(
        { profileId: 'p1', ref: 'ref-rate-limited', size: 'lg' },
        callback,
      );

      await flushMicrotasks();
      expect(fetchThumbnail).toHaveBeenCalledTimes(1);
      expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-rate-limited', 'lg')).toBe(false);
      expect(callback).not.toHaveBeenCalled();

      await vi.advanceTimersByTimeAsync(1500);

      expect(fetchThumbnail).toHaveBeenCalledTimes(2);
      expect(callback).toHaveBeenCalledWith('blob:fake-1-17');
      expect(loader.getCachedThumbnail('p1', 'ref-rate-limited', 'lg')).toBe('blob:fake-1-17');
    } finally {
      vi.useRealTimers();
    }
  });

  it('notifies null without marking permanently failed when 429 retries are exhausted', async () => {
    vi.useFakeTimers();
    try {
      const fetchThumbnail = vi.fn<ThumbnailFetcher>().mockResolvedValue({
        blob: null,
        status: 429,
      });

      const loader = createThumbnailLoader({
        fetchThumbnail,
        createObjectUrl: createFakeUrlFactory(),
        max429Retries: 1,
        backoffMs429: 100,
      });

      const callback = vi.fn();
      loader.requestThumbnail(
        { profileId: 'p1', ref: 'ref-429-exhausted', size: 'lg' },
        callback,
      );

      await flushMicrotasks();
      expect(fetchThumbnail).toHaveBeenCalledTimes(1);

      await vi.advanceTimersByTimeAsync(100);
      await flushMicrotasks();

      expect(fetchThumbnail).toHaveBeenCalledTimes(2);
      expect(callback).toHaveBeenCalledWith(null);
      expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-429-exhausted', 'lg')).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it('deduplicates concurrent requests for the same thumbnail and notifies all subscribers', async () => {
    let resolveFetch!: (result: ThumbnailFetchResult) => void;
    const fetchThumbnail = vi.fn<ThumbnailFetcher>(
      () =>
        new Promise<ThumbnailFetchResult>((resolve) => {
          resolveFetch = resolve;
        }),
    );

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
    });

    const firstCallback = vi.fn();
    const secondCallback = vi.fn();
    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-dup', size: 'lg' }, firstCallback);
    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-dup', size: 'lg' }, secondCallback);

    expect(fetchThumbnail).toHaveBeenCalledTimes(1);

    resolveFetch({ blob: new Blob(['shared'], { type: 'image/jpeg' }), status: 200 });
    await flushMicrotasks();

    expect(firstCallback).toHaveBeenCalledWith('blob:fake-1-6');
    expect(secondCallback).toHaveBeenCalledWith('blob:fake-1-6');
  });

  it('cancels a pending queued item when unsubscribed before an active slot frees up', async () => {
    const resolvers: Array<(result: ThumbnailFetchResult) => void> = [];
    const fetchThumbnail = vi.fn<ThumbnailFetcher>(
      () =>
        new Promise<ThumbnailFetchResult>((resolve) => {
          resolvers.push(resolve);
        }),
    );

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
      maxConcurrentRequests: 2,
    });

    // Fill all active slots
    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-active-1', size: 'lg' }, vi.fn());
    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-active-2', size: 'lg' }, vi.fn());
    expect(fetchThumbnail).toHaveBeenCalledTimes(2);

    // Enqueue a third request and unsubscribe before a slot frees up
    const cancelledCallback = vi.fn();
    const unsubscribe = loader.requestThumbnail(
      { profileId: 'p1', ref: 'ref-queued-cancel', size: 'lg' },
      cancelledCallback,
    );
    unsubscribe();

    // Free both active slots; the cancelled queued request must never execute
    resolvers.forEach((resolve) => resolve({ blob: null, status: 404 }));
    await flushMicrotasks();

    expect(fetchThumbnail).toHaveBeenCalledTimes(2);
    expect(cancelledCallback).not.toHaveBeenCalled();
  });

  it('clears cached thumbnails, revokes their URLs, and drops failure markers via clearCaches', async () => {
    const revokeObjectUrl = vi.fn();
    const fetchThumbnail = vi
      .fn<ThumbnailFetcher>()
      .mockResolvedValueOnce({ blob: new Blob(['cached'], { type: 'image/jpeg' }), status: 200 })
      .mockResolvedValueOnce({ blob: null, status: 415 });

    const loader = createThumbnailLoader({
      fetchThumbnail,
      createObjectUrl: createFakeUrlFactory(),
      revokeObjectUrl,
    });

    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-ok', size: 'lg' }, vi.fn());
    loader.requestThumbnail({ profileId: 'p1', ref: 'ref-bad', size: 'lg' }, vi.fn());
    await flushMicrotasks();

    expect(loader.getCachedThumbnail('p1', 'ref-ok', 'lg')).toBe('blob:fake-1-6');
    expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-bad', 'lg')).toBe(true);

    loader.clearCaches();

    expect(revokeObjectUrl.mock.calls).toEqual([['blob:fake-1-6']]);
    expect(loader.getCachedThumbnail('p1', 'ref-ok', 'lg')).toBeNull();
    expect(loader.isThumbnailPermanentlyFailed('p1', 'ref-bad', 'lg')).toBe(false);
  });
});
