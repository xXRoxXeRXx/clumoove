import { useState, useEffect, useCallback, useRef } from 'react';
import { useTranslation } from 'react-i18next';
import {
  CheckCircleIcon as CheckCircle2,
  NoSymbolIcon as Ban,
  ShieldCheckIcon as ShieldCheck,
  ShieldExclamationIcon as ShieldOff,
  TrashIcon as Trash2,
  UsersIcon,
} from '../icons';
import { adminApi, type AdminUser } from '../../api/admin';
import type { ApiJsonResult } from '../../utils/apiClient';
import { useFormat } from '../../utils/format';
import { useConfirm } from '../../contexts/useConfirm';
import { Badge } from '../Badge';
import {
  LIMIT,
  Pager,
  SectionCard,
  inputCls,
  primaryBtnCls,
  secondaryBtnCls,
  selectCls,
  type AdminMessage,
} from './shared';

export function UsersTab({ currentUserID, onMessage, onError }: {
  currentUserID?: string;
  onMessage: (m: AdminMessage) => void;
  onError: (errorCode?: string) => void;
}) {
  const { t } = useTranslation();
  const confirm = useConfirm();
  const { formatDateTime } = useFormat();
  const [users, setUsers] = useState<AdminUser[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [roleFilter, setRoleFilter] = useState('');
  const [activeFilter, setActiveFilter] = useState('');
  const [q, setQ] = useState('');
  const [qInput, setQInput] = useState('');
  const [loading, setLoading] = useState(false);

  const [showCreate, setShowCreate] = useState(false);
  const [form, setForm] = useState({ email: '', display_name: '', password: '', role: 'USER', must_change_password: true });
  const isMountedRef = useRef(false);
  const loadGenerationRef = useRef(0);

  useEffect(() => {
    isMountedRef.current = true;
    return () => {
      isMountedRef.current = false;
      loadGenerationRef.current += 1;
    };
  }, []);

  useEffect(() => {
    const tmr = setTimeout(() => {
      setQ(qInput);
      setPage(1);
    }, 300);
    return () => clearTimeout(tmr);
  }, [qInput]);

  const load = useCallback(async (requestGeneration: number) => {
    if (!isMountedRef.current) return;
    setLoading(true);
    const res = await adminApi.listUsers({
      page, limit: LIMIT, role: roleFilter || undefined, active: activeFilter || undefined, q: q || undefined,
    });
    if (!isMountedRef.current || requestGeneration !== loadGenerationRef.current) return;
    setLoading(false);
    if (res.ok === false) {
      onError(res.errorCode);
    } else {
      setUsers(res.data?.users ?? []);
      setTotal(res.data?.total ?? 0);
    }
  }, [activeFilter, onError, page, q, roleFilter]);

  useEffect(() => {
    const requestGeneration = ++loadGenerationRef.current;
    const timeoutId = window.setTimeout(() => { void load(requestGeneration); }, 0);
    return () => {
      window.clearTimeout(timeoutId);
      loadGenerationRef.current += 1;
    };
  }, [load]);

  const act = async <T,>(fn: () => Promise<ApiJsonResult<T>>, successKey: string) => {
    const res = await fn();
    if (res.ok === false) {
      onError(res.errorCode);
    } else {
      onMessage({ text: t(successKey), type: 'success' });
      const requestGeneration = ++loadGenerationRef.current;
      void load(requestGeneration);
    }
  };

  const create = async () => {
    if (!form.email || !form.password || !form.display_name) {
      onMessage({ text: t('auth.fillAllFields'), type: 'error' });
      return;
    }
    if (form.password.length < 12) {
      onMessage({ text: t('reset.tooShort'), type: 'error' });
      return;
    }
    const res = await adminApi.createUser(form);
    if (res.ok === false) {
      onError(res.errorCode);
    } else {
      onMessage({ text: t('admin.users.created'), type: 'success' });
      setShowCreate(false);
      setForm({ email: '', display_name: '', password: '', role: 'USER', must_change_password: true });
      const requestGeneration = ++loadGenerationRef.current;
      void load(requestGeneration);
    }
  };

  const pages = Math.max(1, Math.ceil(total / LIMIT));

  return (
    <SectionCard icon={UsersIcon} title={t('admin.tabs.users')}>
      <div className="flex flex-wrap items-center gap-2">
        <input
          value={qInput}
          onChange={(e) => setQInput(e.target.value)}
          placeholder={t('common.search')}
          aria-label={t('common.search')}
          className={inputCls}
        />
        <select
          value={roleFilter}
          aria-label={t('admin.users.allRoles')}
          onChange={(e) => { setRoleFilter(e.target.value); setPage(1); }}
          className={selectCls}
        >
          <option value="">{t('admin.users.allRoles')}</option>
          <option value="USER">USER</option>
          <option value="ADMIN">ADMIN</option>
        </select>
        <select
          value={activeFilter}
          aria-label={t('admin.users.allStates')}
          onChange={(e) => { setActiveFilter(e.target.value); setPage(1); }}
          className={selectCls}
        >
          <option value="">{t('admin.users.allStates')}</option>
          <option value="true">{t('common.active')}</option>
          <option value="false">{t('admin.users.suspended')}</option>
        </select>
        <button
          onClick={() => setShowCreate((v) => !v)}
          className="ui-button-primary ml-auto px-3 py-2 text-sm font-medium"
        >
          {t('admin.users.create')}
        </button>
      </div>

      {showCreate && (
        <form onSubmit={(event) => { event.preventDefault(); void create(); }} className="grid grid-cols-1 md:grid-cols-2 gap-3 p-4 rounded-lg border border-[var(--color-border)] bg-[var(--color-bg-tertiary)]/40">
          <label className="space-y-1 text-sm text-[var(--color-text-secondary)]"><span>{t('auth.email')}</span><input type="email" autoComplete="email" name="email" required value={form.email} onChange={(e) => setForm({ ...form, email: e.target.value })} className={inputCls} /></label>
          <label className="space-y-1 text-sm text-[var(--color-text-secondary)]"><span>{t('auth.name')}</span><input type="text" autoComplete="name" name="display_name" required value={form.display_name} onChange={(e) => setForm({ ...form, display_name: e.target.value })} className={inputCls} /></label>
          <label className="space-y-1 text-sm text-[var(--color-text-secondary)]"><span>{t('auth.password')}</span><input type="password" autoComplete="new-password" name="password" minLength={12} required value={form.password} onChange={(e) => setForm({ ...form, password: e.target.value })} className={inputCls} /></label>
          <label className="space-y-1 text-sm text-[var(--color-text-secondary)]"><span>{t('admin.users.role')}</span><select value={form.role} onChange={(e) => setForm({ ...form, role: e.target.value })} className={selectCls}><option value="USER">USER</option><option value="ADMIN">ADMIN</option></select></label>
          <label className="flex items-center gap-2 text-xs text-[var(--color-text-secondary)] md:col-span-2">
            <input type="checkbox" checked={form.must_change_password} onChange={(e) => setForm({ ...form, must_change_password: e.target.checked })} />
            {t('admin.users.forcePasswordChange')}
          </label>
          <div className="md:col-span-2 flex justify-end gap-2">
            <button type="button" onClick={() => setShowCreate(false)} className={secondaryBtnCls}>{t('common.cancel')}</button>
            <button type="submit" className={primaryBtnCls}>{t('common.save')}</button>
          </div>
        </form>
      )}

      <div className="overflow-x-auto rounded-lg border border-[var(--color-border)]">
        <table className="ui-responsive-table w-full text-xs">
          <thead className="bg-[var(--color-bg-tertiary)]/60 text-[var(--color-text-muted)]">
            <tr>
              <th className="text-left px-3 py-2 font-semibold">{t('auth.email')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('auth.name')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.users.role')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('common.active')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.users.createdAt')}</th>
              <th className="text-left px-3 py-2 font-semibold">{t('admin.users.lastLoginAt')}</th>
              <th className="text-right px-3 py-2 font-semibold">{t('migrations.actions')}</th>
            </tr>
          </thead>
          <tbody>
            {users.map((u) => (
              <tr key={u.id} className="border-t border-[var(--color-border)]">
                <td data-label={t('auth.email')} className="px-3 py-2">{u.email}</td>
                <td data-label={t('auth.name')} className="px-3 py-2">{u.display_name}</td>
                <td data-label={t('admin.users.role')} className="px-3 py-2">
                  <Badge size="sm" variant="muted" label={u.role} />
                </td>
                <td data-label={t('common.active')} className="px-3 py-2">
                  {u.active
                    ? <Badge size="sm" variant="success" label={t('common.active')} />
                    : <Badge size="sm" variant="error" label={t('admin.users.suspended')} />}
                </td>
                <td data-label={t('admin.users.createdAt')} className="px-3 py-2 text-[var(--color-text-muted)]">{u.created_at ? formatDateTime(u.created_at) : ''}</td>
                <td data-label={t('admin.users.lastLoginAt')} className="px-3 py-2 text-[var(--color-text-muted)]">{u.last_login_at ? formatDateTime(u.last_login_at) : t('admin.users.neverLoggedIn')}</td>
                <td data-label={t('migrations.actions')} className="px-3 py-2">
                  <div className="flex justify-end gap-1.5">
                    {u.active ? (
                      <button
                        type="button"
                        aria-label={t('admin.users.suspend')}
                        title={t('admin.users.suspend')}
                        onClick={() => act(() => adminApi.suspendUser(u.id!), 'admin.users.suspendedOk')}
                        className="ui-button-secondary ui-touch-target p-1.5 text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)]"
                      >
                        <Ban className="w-3.5 h-3.5" />
                      </button>
                    ) : (
                      <button
                        type="button"
                        aria-label={t('admin.users.reactivate')}
                        title={t('admin.users.reactivate')}
                        onClick={() => act(() => adminApi.reactivateUser(u.id!), 'admin.users.reactivatedOk')}
                        className="ui-button-secondary ui-touch-target p-1.5 text-[var(--color-success-text)] hover:bg-[var(--color-success-bg)]"
                      >
                        <CheckCircle2 className="w-3.5 h-3.5" />
                      </button>
                    )}
                    <button
                      type="button"
                      aria-label={t('admin.users.toggleRole')}
                      title={t('admin.users.toggleRole')}
                      onClick={() => act(() => adminApi.updateRole(u.id!, u.role === 'ADMIN' ? 'USER' : 'ADMIN'), 'admin.users.roleChanged')}
                      className="ui-button-secondary ui-touch-target p-1.5"
                    >
                      {u.role === 'ADMIN' ? <ShieldOff className="w-3.5 h-3.5" /> : <ShieldCheck className="w-3.5 h-3.5" />}
                    </button>
                    {u.id !== currentUserID && (
                      <button
                        type="button"
                        aria-label={t('admin.users.delete')}
                        title={t('admin.users.delete')}
                        onClick={() => {
                          void (async () => {
                            if (await confirm({ message: t('admin.users.deleteConfirm') })) {
                              void act(() => adminApi.deleteUser(u.id!), 'admin.users.deletedOk');
                            }
                          })();
                        }}
                        className="ui-button-secondary ui-touch-target p-1.5 text-[var(--color-error-text)] hover:bg-[var(--color-error-bg)]"
                      >
                        <Trash2 className="w-3.5 h-3.5" />
                      </button>
                    )}
                  </div>
                </td>
              </tr>
            ))}
            {!loading && users.length === 0 && (
              <tr><td colSpan={7} className="px-3 py-6 text-center text-[var(--color-text-muted)]">{t('migrations.dbEmpty')}</td></tr>
            )}
          </tbody>
        </table>
      </div>

      <Pager page={page} pages={pages} onPage={setPage} />
    </SectionCard>
  );
}
