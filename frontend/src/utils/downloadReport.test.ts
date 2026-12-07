import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { downloadCsvReport } from './downloadReport';

describe('downloadCsvReport', () => {
  const createObjectURL = vi.fn(() => 'blob:report-url');
  const revokeObjectURL = vi.fn();

  beforeEach(() => {
    createObjectURL.mockClear();
    revokeObjectURL.mockClear();
    Object.defineProperty(window.URL, 'createObjectURL', {
      configurable: true,
      writable: true,
      value: createObjectURL,
    });
    Object.defineProperty(window.URL, 'revokeObjectURL', {
      configurable: true,
      writable: true,
      value: revokeObjectURL,
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('downloads the blob with the requested filename and revokes the object URL', async () => {
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    const onError = vi.fn();
    const response = new Response('col1,col2\n1,2\n', {
      status: 200,
      headers: { 'Content-Type': 'text/csv' },
    });

    await downloadCsvReport({
      fetchReport: () => Promise.resolve(response),
      filename: 'migration_report_mig-1.csv',
      translateApiError: (code) => `translated:${code ?? ''}`,
      fallbackMessage: 'Download failed',
      logContext: 'Failed to download report',
      onError,
    });

    expect(createObjectURL).toHaveBeenCalledTimes(1);
    expect(clickSpy).toHaveBeenCalledTimes(1);
    expect(revokeObjectURL).toHaveBeenCalledWith('blob:report-url');
    expect(onError).not.toHaveBeenCalled();
  });

  it('reports translated API error codes when the server returns an error response', async () => {
    const onError = vi.fn();
    const response = new Response(JSON.stringify({ error_code: 'FORBIDDEN' }), {
      status: 403,
      headers: { 'Content-Type': 'application/json' },
    });

    await downloadCsvReport({
      fetchReport: () => Promise.resolve(response),
      filename: 'sync_report_sync-1.csv',
      translateApiError: (code) => `translated:${code ?? ''}`,
      fallbackMessage: 'Download failed',
      logContext: 'Failed to download report',
      onError,
    });

    expect(onError).toHaveBeenCalledWith('translated:FORBIDDEN');
    expect(createObjectURL).not.toHaveBeenCalled();
  });

  it('uses the localized fallback message instead of raw browser network errors', async () => {
    const onError = vi.fn();

    await downloadCsvReport({
      fetchReport: () => Promise.reject(new TypeError('Failed to fetch')),
      filename: 'sync_report_sync-1.csv',
      translateApiError: (code) => `translated:${code ?? ''}`,
      fallbackMessage: 'Download failed',
      logContext: 'Failed to download report',
      onError,
    });

    expect(onError).toHaveBeenCalledWith('Download failed');
  });
});
