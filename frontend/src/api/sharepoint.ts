import { apiJson, type ApiJsonResult } from '../utils/apiClient';

export interface SharePointSite {
  id: string;
  display_name: string;
  name: string;
  web_url: string;
}

export interface SharePointLibrary {
  id: string;
  name: string;
  web_url: string;
  drive_type: string;
  connection_url: string;
}

export interface SharePointSitesResponse {
  success?: boolean;
  sites?: SharePointSite[];
  error_code?: string;
}

export interface SharePointLibrariesResponse {
  success?: boolean;
  libraries?: SharePointLibrary[];
  error_code?: string;
}

export function searchSharePointSites(request: {
  accessToken?: string;
  profileId?: string;
  query?: string;
  signal?: AbortSignal;
}): Promise<ApiJsonResult<SharePointSitesResponse>> {
  const payload: Record<string, string> = {};
  if (request.accessToken) payload.access_token = request.accessToken;
  if (request.profileId) payload.profile_id = request.profileId;
  if (request.query !== undefined) payload.query = request.query;

  return apiJson<SharePointSitesResponse>('/api/sharepoint/sites', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    signal: request.signal,
    body: JSON.stringify(payload),
  });
}

export function listSharePointLibraries(request: {
  accessToken?: string;
  profileId?: string;
  siteId: string;
  signal?: AbortSignal;
}): Promise<ApiJsonResult<SharePointLibrariesResponse>> {
  const payload: Record<string, string> = {
    site_id: request.siteId,
  };
  if (request.accessToken) payload.access_token = request.accessToken;
  if (request.profileId) payload.profile_id = request.profileId;

  return apiJson<SharePointLibrariesResponse>('/api/sharepoint/libraries', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    signal: request.signal,
    body: JSON.stringify(payload),
  });
}
