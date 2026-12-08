import { apiJson, type ApiJsonResult } from '../utils/apiClient';

export interface ConnectionProfilePublic {
  id: string;
  name: string;
  provider: string;
  url?: string;
  username?: string;
  has_password: boolean;
  token_expires_at?: string | null;
  oauth_user?: string;
  oauth_scopes?: string[];
  created_at: string;
  updated_at: string;
}

export type ProfilesResponse = {
  profiles?: ConnectionProfilePublic[];
};

export type ProfileTestResponse = {
  success?: boolean;
  error_code?: string;
};

export function listConnectionProfiles(signal?: AbortSignal): Promise<ApiJsonResult<ProfilesResponse>> {
  return apiJson<ProfilesResponse>('/api/profiles', signal ? { signal } : undefined);
}

type ProfileRequest = { profileId: string; signal?: AbortSignal };
const profileUrl = ({ profileId }: ProfileRequest, suffix = '') => `/api/profiles/${encodeURIComponent(profileId)}${suffix}`;

export function deleteConnectionProfile(request: ProfileRequest): Promise<ApiJsonResult<void>> {
  return apiJson(profileUrl(request), { method: 'DELETE', signal: request.signal });
}

export function testConnectionProfile(request: ProfileRequest): Promise<ApiJsonResult<ProfileTestResponse>> {
  return apiJson<ProfileTestResponse>(profileUrl(request, '/test'), { method: 'POST', signal: request.signal });
}

export function updateConnectionProfile(
  request: ProfileRequest & { payload: Record<string, unknown>; includeUrlAndUsername?: boolean },
): Promise<ApiJsonResult<void>> {
  const query = request.includeUrlAndUsername ? '?url=1&username=1' : '';
  return apiJson(`${profileUrl(request)}${query}`, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    signal: request.signal,
    body: JSON.stringify(request.payload),
  });
}

export function createConnectionProfile(request: {
  payload: Record<string, unknown>;
  signal?: AbortSignal;
}): Promise<ApiJsonResult<void>> {
  return apiJson('/api/profiles', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    signal: request.signal,
    body: JSON.stringify(request.payload),
  });
}
