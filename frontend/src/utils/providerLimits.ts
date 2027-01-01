export interface ProviderDailyLimits {
  downloadMBPerDay?: number;
  uploadMBPerDay?: number;
}

// Known daily transfer limits per provider, mirroring the backend provider
// catalogue (backend/internal/storage/factory.go).
const PROVIDER_DAILY_LIMITS: Record<string, ProviderDailyLimits> = {
  gmail: {
    downloadMBPerDay: 2500,
    uploadMBPerDay: 500,
  },
};

const BYTES_PER_MB = 1_000_000;

export interface TransferLimitEstimate {
  limitingProvider: string;
  direction: 'download' | 'upload';
  limitMBPerDay: number;
  estimatedDays: number | null;
}

/**
 * Returns the governing daily transfer limit and estimated duration in days
 * when moving totalBytes from sourceProvider to targetProvider, or null when
 * neither endpoint has a known daily limit for its direction.
 */
export function getTransferLimitEstimate(
  sourceProvider: string,
  targetProvider: string,
  totalBytes = 0,
): TransferLimitEstimate | null {
  const srcDownload = PROVIDER_DAILY_LIMITS[sourceProvider]?.downloadMBPerDay ?? 0;
  const tgtUpload = PROVIDER_DAILY_LIMITS[targetProvider]?.uploadMBPerDay ?? 0;

  let limitingProvider: string;
  let direction: 'download' | 'upload';
  let limitMBPerDay: number;

  if (srcDownload > 0 && tgtUpload > 0) {
    if (tgtUpload <= srcDownload) {
      limitingProvider = targetProvider;
      direction = 'upload';
      limitMBPerDay = tgtUpload;
    } else {
      limitingProvider = sourceProvider;
      direction = 'download';
      limitMBPerDay = srcDownload;
    }
  } else if (srcDownload > 0) {
    limitingProvider = sourceProvider;
    direction = 'download';
    limitMBPerDay = srcDownload;
  } else if (tgtUpload > 0) {
    limitingProvider = targetProvider;
    direction = 'upload';
    limitMBPerDay = tgtUpload;
  } else {
    return null;
  }

  const estimatedDays = totalBytes > 0
    ? Math.max(1, Math.ceil(totalBytes / (limitMBPerDay * BYTES_PER_MB)))
    : null;

  return {
    limitingProvider,
    direction,
    limitMBPerDay,
    estimatedDays,
  };
}
