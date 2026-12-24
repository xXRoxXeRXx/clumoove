import type { User } from '../types';
import { apiJson, trackCookieRequest, type ApiJsonResult } from '../utils/apiClient';

export type AuthSettings = { registrations_enabled?: boolean | string; needs_setup?: boolean };
export type PasswordResetAvailability = { available: boolean };
export type EmailChangeAvailability = { available: boolean };
/** `completed` is false while the other address still has to confirm. */
export type EmailChangeConfirmation = { completed: boolean };
export type TotpStatus = { totp_enabled: boolean };
export type TotpSetupData = { otpauth_uri: string; qr_png: string; secret: string };
export type TotpEnableResponse = { backup_codes?: string[] };
export type AuthSessionResponse = {
  access_token?: string;
  user?: User;
  totp_required?: boolean;
  must_change_password?: boolean;
  temp_session?: string;
  token?: string;
};

const json = { 'Content-Type': 'application/json' };

export function getAuthSettings(): Promise<ApiJsonResult<AuthSettings>> {
  return apiJson<AuthSettings>('/api/settings');
}

export function getPasswordResetAvailability(): Promise<ApiJsonResult<PasswordResetAvailability>> {
  return apiJson<PasswordResetAvailability>('/api/auth/password-reset-available');
}

export function requestPasswordReset(request: { email: string }): Promise<ApiJsonResult<void>> {
  return apiJson('/api/auth/forgot-password', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ email: request.email }),
  });
}

export function resetPassword(request: { token: string; newPassword: string }): Promise<ApiJsonResult<void>> {
  return apiJson('/api/auth/reset-password', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ token: request.token, new_password: request.newPassword }),
  });
}

export function submitTotp(request: { tempSession: string; code: string }): Promise<ApiJsonResult<AuthSessionResponse>> {
  return apiJson<AuthSessionResponse>('/api/auth/totp', {
    method: 'POST',
    credentials: 'include',
    headers: json,
    body: JSON.stringify({ temp_session: request.tempSession, code: request.code }),
  });
}

export function changePasswordWithSession(request: {
  session: string;
  newPassword: string;
  confirmPassword: string;
}): Promise<ApiJsonResult<AuthSessionResponse>> {
  return apiJson<AuthSessionResponse>('/api/auth/change-password', {
    method: 'POST',
    credentials: 'include',
    headers: { ...json, Authorization: `Bearer ${request.session}` },
    body: JSON.stringify({ new_password: request.newPassword, confirm_password: request.confirmPassword }),
  });
}

export function setupAdmin(request: {
  email: string;
  password: string;
  displayName: string;
  language: 'de' | 'en';
}): Promise<ApiJsonResult<AuthSessionResponse>> {
  return apiJson<AuthSessionResponse>('/api/auth/setup-admin', {
    method: 'POST',
    credentials: 'include',
    headers: json,
    body: JSON.stringify({
      email: request.email,
      password: request.password,
      display_name: request.displayName,
      language: request.language,
    }),
  });
}

export function authenticate(request: {
  mode: 'login' | 'register';
  payload: Record<string, string>;
}): Promise<ApiJsonResult<AuthSessionResponse>> {
  return apiJson<AuthSessionResponse>(`/api/auth/${request.mode}`, {
    method: 'POST',
    credentials: 'include',
    headers: json,
    body: JSON.stringify(request.payload),
  });
}

export function updateLanguage(language: 'de' | 'en'): Promise<ApiJsonResult<void>> {
  return apiJson('/api/auth/me/language', {
    method: 'PUT',
    headers: json,
    body: JSON.stringify({ language }),
  });
}

export function getCurrentUser(): Promise<ApiJsonResult<User>> {
  return apiJson<User>('/api/auth/me');
}

export function getSessionTarget(path: 'migration' | 'sync' | 'backup' | 'profiles', id: string): Promise<ApiJsonResult<unknown>> {
  return apiJson(`/api/${path}/${encodeURIComponent(id)}`);
}

export function getTwoFactorStatus(): Promise<ApiJsonResult<TotpStatus>> {
  return apiJson<TotpStatus>('/api/auth/2fa/status');
}

export function setupTwoFactor(): Promise<ApiJsonResult<TotpSetupData>> {
  return apiJson<TotpSetupData>('/api/auth/2fa/setup', { method: 'GET' });
}

export function enableTwoFactor(request: { code: string }): Promise<ApiJsonResult<TotpEnableResponse>> {
  return apiJson<TotpEnableResponse>('/api/auth/2fa/enable', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ code: request.code }),
  });
}

/** Invalidates every issued access token and answers with a new one. */
export function disableTwoFactor(request: { code: string }): Promise<ApiJsonResult<{ access_token?: string } | undefined>> {
  return apiJson('/api/auth/2fa/disable', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ code: request.code }),
  });
}

export function getEmailChangeAvailability(): Promise<ApiJsonResult<EmailChangeAvailability>> {
  return apiJson<EmailChangeAvailability>('/api/auth/email-change-available');
}

export function updateCurrentUserProfile(request: { displayName: string }): Promise<ApiJsonResult<{ display_name: string }>> {
  return apiJson<{ display_name: string }>('/api/auth/me', {
    method: 'PUT',
    headers: json,
    body: JSON.stringify({ display_name: request.displayName }),
  });
}

export function uploadAvatar(request: { avatar: string }): Promise<ApiJsonResult<{ avatar: string }>> {
  return apiJson<{ avatar: string }>('/api/user/avatar', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ avatar: request.avatar }),
  });
}

export function deleteAvatar(): Promise<ApiJsonResult<void>> {
  return apiJson('/api/user/avatar', { method: 'DELETE' });
}

export function changePassword(request: {
  currentPassword: string;
  newPassword: string;
  confirmPassword: string;
}): Promise<ApiJsonResult<{ access_token?: string } | undefined>> {
  return trackCookieRequest((signal) => apiJson('/api/auth/change-password', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({
      current_password: request.currentPassword,
      new_password: request.newPassword,
      confirm_password: request.confirmPassword,
    }),
    signal,
  }));
}

export function requestEmailChange(request: { newEmail: string }): Promise<ApiJsonResult<void>> {
  return apiJson('/api/auth/change-email', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ new_email: request.newEmail }),
  });
}

export function confirmEmailChange(request: { token: string }): Promise<ApiJsonResult<EmailChangeConfirmation>> {
  return apiJson<EmailChangeConfirmation>('/api/auth/confirm-email-change', {
    method: 'POST',
    headers: json,
    body: JSON.stringify({ token: request.token }),
  });
}
