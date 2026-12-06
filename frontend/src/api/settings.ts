import { apiJson, type ApiJsonResult } from '../utils/apiClient';

export type PublicSettings = { local_storage_enabled?: boolean; oauth_providers?: Record<string, boolean> };
export type InstanceSettings = PublicSettings & { registrations_enabled?: boolean | string };
export type NotificationType = 'email' | 'gotify' | 'ntfy' | 'telegram' | 'discord';

const jsonHeaders = { 'Content-Type': 'application/json' };

export function getPublicSettings(): Promise<ApiJsonResult<PublicSettings>> {
  return apiJson<PublicSettings>('/api/settings');
}

export function getInstanceSettings(): Promise<ApiJsonResult<InstanceSettings>> {
  return apiJson<InstanceSettings>('/api/settings');
}

export function updateInstanceSetting(request: { key: string; value: string }): Promise<ApiJsonResult<void>> {
  return apiJson('/api/settings', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ key: request.key, value: request.value }),
  });
}

export function getNotificationSettings<T>(): Promise<ApiJsonResult<T>> {
  return apiJson<T>('/api/settings/notifications');
}

export function updateNotificationSetting(request: { type: NotificationType; enabled: boolean; config?: Record<string, unknown> }): Promise<ApiJsonResult<void>> {
  return apiJson('/api/settings/notifications', {
    method: 'PUT',
    headers: jsonHeaders,
    body: JSON.stringify({ type: request.type, enabled: request.enabled, config: request.config }),
  });
}

export function testNotificationSetting(request: { type: NotificationType; enabled: boolean; config?: Record<string, unknown> }): Promise<ApiJsonResult<void>> {
  return apiJson('/api/settings/notifications/test', {
    method: 'POST',
    headers: jsonHeaders,
    body: JSON.stringify({ type: request.type, enabled: request.enabled, config: request.config }),
  });
}
