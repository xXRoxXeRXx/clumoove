import type { User } from '../types';
import { apiJson, type ApiJsonResult } from '../utils/apiClient';

export interface AdminUser extends User {
  active?: boolean;
  must_change_password?: boolean;
  totp_enabled?: boolean;
  created_at?: string;
  last_login_at?: string | null;
}

export interface AdminStats {
  total_users: number;
  active_users: number;
  migrations_by_status: Record<string, number>;
  syncs_by_status: Record<string, number>;
  tasks_by_status: Record<string, number>;
}

export interface AdminMigration {
  id: string;
  user_id: string | null;
  status: string;
  source_provider: string;
  source_url: string | null;
  target_provider: string;
  target_url: string | null;
  total_files: number;
  processed_files: number;
  total_bytes: number;
  processed_bytes: number;
  created_at: string;
  owner_email: string;
}

export interface AdminSync {
  id: string;
  user_id: string;
  owner_email: string;
  source_provider: string;
  source_url?: string | null;
  target_provider: string;
  target_url?: string | null;
  direction: string;
  interval_minutes: number;
  status: string;
  total_files: number;
  processed_files: number;
  total_bytes: number;
  processed_bytes: number;
  last_run_at?: string | null;
  created_at: string;
}

export interface AuditEntry {
  id: number;
  user_id: string;
  action: string;
  target: string;
  ip: string;
  details: unknown;
  created_at: string;
}

export interface Paged<T> {
  items: T[];
  total: number;
  page: number;
  limit: number;
}

export interface ListUsersResult {
  users: AdminUser[];
  total: number;
}

export interface ListMigrationsResult {
  migrations: AdminMigration[];
  total: number;
}

export interface ListSyncsResult {
  syncs: AdminSync[];
  total: number;
}

export interface AuditLogResult {
  entries: AuditEntry[];
  total: number;
}

export interface InstanceSMTPSettings {
  configured: boolean;
  smtp_host?: string;
  smtp_port?: number;
  smtp_username?: string;
  smtp_from_email?: string;
  smtp_from_name?: string;
  smtp_encryption?: 'tls' | 'starttls';
  smtp_password_set: boolean;
}

export interface InstanceSMTPUpdate {
  smtp_host: string;
  smtp_port: number;
  smtp_username: string;
  smtp_password?: string;
  smtp_from_email: string;
  smtp_from_name: string;
  smtp_encryption: 'tls' | 'starttls';
}

export interface InstanceOAuthProvider {
  provider: 'google' | 'onedrive' | 'dropbox' | 'hidrive' | 'box';
  configured: boolean;
  client_id: string;
  client_secret_set: boolean;
  updated_at?: string;
}

export interface InstanceOAuthSettings {
  redirect_uri: string;
  providers: InstanceOAuthProvider[];
}

/**
 * OAuth client secret contract:
 * - `client_secret` is OPTIONAL in the update body.
 * - Omitted / `undefined` => leave the existing secret unchanged.
 * - Empty string `""` => keep existing secret if one exists, otherwise the
 *   backend returns `OAUTH_SECRET_REQUIRED`. It does NOT clear the secret.
 * - To fully remove a provider's credentials, use `deleteOAuth` instead.
 */
export interface InstanceOAuthUpdate {
  client_id: string;
  client_secret?: string;
}

function buildQuery(params: Record<string, string | number | undefined | null>): string {
  const sp = new URLSearchParams();
  Object.entries(params).forEach(([k, v]) => {
    if (v !== undefined && v !== null && v !== '') {
      sp.set(k, String(v));
    }
  });
  const s = sp.toString();
  return s ? `?${s}` : '';
}

function call<T = Record<string, unknown>>(
  method: string,
  path: string,
  body?: unknown,
): Promise<ApiJsonResult<T>> {
  const init: RequestInit = { method };
  if (body !== undefined) {
    init.headers = { 'Content-Type': 'application/json' };
    init.body = JSON.stringify(body);
  }
  return apiJson<T>(path, init);
}

export const adminApi = {
  listUsers: (params: Record<string, string | number | undefined>) =>
    call<ListUsersResult>('GET', `/api/admin/users${buildQuery(params)}`),
  createUser: (body: { email: string; display_name: string; password: string; role?: string; must_change_password?: boolean }) =>
    call<AdminUser>('POST', '/api/admin/users', body),
  suspendUser: (id: string) =>
    call('POST', `/api/admin/users/${encodeURIComponent(id)}/suspend`),
  reactivateUser: (id: string) =>
    call('POST', `/api/admin/users/${encodeURIComponent(id)}/reactivate`),
  deleteUser: (id: string) =>
    call('DELETE', `/api/admin/users/${encodeURIComponent(id)}`),
  updateRole: (id: string, role: string) =>
    call('PUT', `/api/admin/users/${encodeURIComponent(id)}/role`, { role }),
  stats: () => call<AdminStats>('GET', '/api/admin/stats'),
  listMigrations: (params: Record<string, string | number | undefined>) =>
    call<ListMigrationsResult>('GET', `/api/admin/migrations${buildQuery(params)}`),
  listSyncs: (params: Record<string, string | number | undefined>) =>
    call<ListSyncsResult>('GET', `/api/admin/syncs${buildQuery(params)}`),
  auditLog: (params: Record<string, string | number | undefined>) =>
    call<AuditLogResult>('GET', `/api/audit/log${buildQuery(params)}`),
  getSMTP: () => call<InstanceSMTPSettings>('GET', '/api/admin/settings/smtp'),
  updateSMTP: (body: InstanceSMTPUpdate) => call('PUT', '/api/admin/settings/smtp', body),
  testSMTP: () => call('POST', '/api/admin/settings/smtp/test', {}),
  deleteSMTP: () => call('DELETE', '/api/admin/settings/smtp'),
  getOAuth: () => call<InstanceOAuthSettings>('GET', '/api/admin/settings/oauth'),
  updateOAuth: (provider: string, body: InstanceOAuthUpdate) => call('PUT', `/api/admin/settings/oauth/${encodeURIComponent(provider)}`, body),
  deleteOAuth: (provider: string) => call('DELETE', `/api/admin/settings/oauth/${encodeURIComponent(provider)}`),
};
