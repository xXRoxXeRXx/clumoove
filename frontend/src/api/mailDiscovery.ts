import { apiJson, type ApiJsonResult } from '../utils/apiClient';
import type { ImapTlsMode } from '../utils/providerUrls';

export interface MailPreset {
  id: string;
  name: string;
  host: string;
  port: number;
  tls_mode: ImapTlsMode;
  hint_key?: string;
}

export type MailDiscoverySource = 'preset' | 'srv' | 'mx' | 'autoconfig';

export type RecommendedOAuthProvider = 'gmail' | 'outlook';

export interface MailDiscoveryResult {
  found: boolean;
  source?: MailDiscoverySource;
  provider_name?: string;
  host?: string;
  port?: number;
  tls_mode?: ImapTlsMode;
  hint_key?: string;
  recommended_oauth_provider?: RecommendedOAuthProvider;
}

interface MailPresetsResponse {
  presets?: MailPreset[];
}

const DOMAIN_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$/;

/**
 * Extracts and normalizes ONLY the domain portion of an email address.
 * Never returns or transmits the local part before '@'.
 */
export function extractEmailDomain(raw: string): string | null {
  const trimmed = raw.trim();
  const atIndex = trimmed.indexOf('@');
  if (atIndex <= 0 || atIndex !== trimmed.lastIndexOf('@')) {
    return null;
  }
  const domain = trimmed.slice(atIndex + 1).toLowerCase();
  if (!domain || domain.length > 253 || !DOMAIN_PATTERN.test(domain)) {
    return null;
  }
  const tld = domain.slice(domain.lastIndexOf('.') + 1);
  if (!/[a-z]/.test(tld)) {
    return null;
  }
  return domain;
}

let cachedPresets: MailPreset[] | null = null;
let inflightPresets: Promise<MailPreset[]> | null = null;

export function resetMailPresetsCache(): void {
  cachedPresets = null;
  inflightPresets = null;
}

export async function listMailPresets(): Promise<MailPreset[]> {
  if (cachedPresets !== null) {
    return cachedPresets;
  }
  if (inflightPresets) {
    return inflightPresets;
  }

  inflightPresets = (async () => {
    try {
      const result = await apiJson<MailPresetsResponse>('/api/mail/presets');
      if (result.ok && Array.isArray(result.data.presets)) {
        cachedPresets = result.data.presets;
        return cachedPresets;
      }
      return [];
    } catch {
      return [];
    } finally {
      inflightPresets = null;
    }
  })();

  return inflightPresets;
}

export function discoverMailSettings(
  domain: string,
  signal?: AbortSignal,
): Promise<ApiJsonResult<MailDiscoveryResult>> {
  return apiJson<MailDiscoveryResult>('/api/mail/discover', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    signal,
    body: JSON.stringify({ domain }),
  });
}
