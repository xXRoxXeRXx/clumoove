import { describe, expect, it } from 'vitest';
import { getTransferLimitEstimate } from './providerLimits';

describe('getTransferLimitEstimate', () => {
  it('returns 2,500 MB/day download limit when moving out of Gmail', () => {
    const est = getTransferLimitEstimate('gmail', 'imap', 20 * 1_000_000_000);
    expect(est).toEqual({
      limitingProvider: 'gmail',
      direction: 'download',
      limitMBPerDay: 2500,
      estimatedDays: 8,
    });
  });

  it('returns 500 MB/day upload limit when moving into Gmail', () => {
    const est = getTransferLimitEstimate('imap', 'gmail', 20 * 1_000_000_000);
    expect(est).toEqual({
      limitingProvider: 'gmail',
      direction: 'upload',
      limitMBPerDay: 500,
      estimatedDays: 40,
    });
  });

  it('uses the stricter 500 MB/day upload limit for Gmail to Gmail', () => {
    const est = getTransferLimitEstimate('gmail', 'gmail', 20 * 1_000_000_000);
    expect(est).toEqual({
      limitingProvider: 'gmail',
      direction: 'upload',
      limitMBPerDay: 500,
      estimatedDays: 40,
    });
  });

  it('returns null estimatedDays when total size is unknown (0)', () => {
    const est = getTransferLimitEstimate('imap', 'gmail', 0);
    expect(est).toEqual({
      limitingProvider: 'gmail',
      direction: 'upload',
      limitMBPerDay: 500,
      estimatedDays: null,
    });
  });

  it('returns null when neither provider has a known daily limit', () => {
    expect(getTransferLimitEstimate('imap', 'imap', 20 * 1_000_000_000)).toBeNull();
    expect(getTransferLimitEstimate('outlook', 'imap', 10_000_000_000)).toBeNull();
  });
});
