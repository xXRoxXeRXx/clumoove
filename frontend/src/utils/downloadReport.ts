import { ApiDisplayError, apiErrorMessage, apiResponseError } from './apiClient';
import { logger } from './logger';

export interface DownloadCsvReportOptions {
  fetchReport: () => Promise<Response>;
  filename: string;
  translateApiError: (code?: string | null) => string;
  fallbackMessage: string;
  logContext: string;
  onError: (message: string) => void;
}

/**
 * Downloads a CSV error report response as a browser file download, surfacing
 * translated API errors and falling back to a localized message on network failure.
 */
export async function downloadCsvReport({
  fetchReport,
  filename,
  translateApiError,
  fallbackMessage,
  logContext,
  onError,
}: DownloadCsvReportOptions): Promise<void> {
  try {
    const response = await fetchReport();
    const responseError = await apiResponseError(response);
    if (responseError) {
      throw new ApiDisplayError(apiErrorMessage(responseError, translateApiError, fallbackMessage));
    }
    const blob = await response.blob();
    const url = window.URL.createObjectURL(blob);
    try {
      const link = document.createElement('a');
      link.href = url;
      link.download = filename;
      document.body.appendChild(link);
      link.click();
      link.remove();
    } finally {
      window.URL.revokeObjectURL(url);
    }
  } catch (err) {
    logger.error(logContext, err);
    onError(err instanceof ApiDisplayError ? err.message : fallbackMessage);
  }
}
