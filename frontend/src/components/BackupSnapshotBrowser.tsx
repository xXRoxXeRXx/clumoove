import { useEffect, useId, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Banner } from '@astryxdesign/core/Banner';
import { Card } from '@astryxdesign/core/Card';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { Button } from './Button';
import { FileIcon } from './FileIcon';
import { PassphraseField } from './PassphraseField';
import { StatusBadge } from './StatusBadge';
import { getTransferLimitEstimate } from '../utils/providerLimits';
import { isVerifyActive, useBackupVerification } from '../hooks/useBackupVerification';
import { isRestoreFinished, useSnapshotRestore } from '../hooks/useSnapshotRestore';
import { useFormat } from '../utils/format';
import { listBackupSnapshots, listSnapshotItems, searchSnapshotItems } from '../api/backups';
import { useApiError } from '../utils/apiError';
import { isOAuthProvider, MAIL_PROVIDERS, RESTORE_TARGET_PROVIDERS } from '../types';

const MAIL_SEARCH_PAGE_SIZE = 50;

type Snapshot = {
  id: string;
  state: string;
  created_at: string;
  total_files: number;
  total_dirs: number;
  total_bytes: number;
  omitted_unstable_count: number;
  omitted_error_count: number;
  integrity_state: string;
};

type MailSnapshotMetadata = {
  folder?: string;
  subject?: string;
  sender?: string;
  received_at?: string;
  sent_at?: string;
  sent_date?: string;
};

type SnapshotItem = {
  relative_path: string;
  name: string;
  is_dir: boolean;
  size_bytes: number;
  mtime: string | null;
  metadata?: MailSnapshotMetadata | null;
  state: string;
  error_code: string | null;
};

function isCoveredBySelectedParent(itemPath: string, selectedPaths: string[]): boolean {
  return selectedPaths.some((selected) => selected === '' || itemPath.startsWith(`${selected}/`));
}

function mailItemFolderLabel(item: SnapshotItem): string {
  const fromMeta = item.metadata?.folder?.replace(/^\/+/, '');
  if (fromMeta) return fromMeta;
  const slash = item.relative_path.lastIndexOf('/');
  return slash > 0 ? item.relative_path.slice(0, slash) : '';
}

type Props = {
  jobID: string;
  /** Starting a restore of an encrypted backup asks for its passphrase. */
  encrypted: boolean;
  /** Mail backups restore into mailboxes with dated folders and message/folder preview counts. */
  isMailBackup?: boolean;
  onBack: () => void;
};

export function BackupSnapshotBrowser({ jobID, encrypted, isMailBackup = false, onBack }: Props) {
  const { t } = useTranslation();
  const translateApiError = useApiError();
  const { formatBytes, formatDateTime, formatNumber } = useFormat();
  const [snapshots, setSnapshots] = useState<Snapshot[]>([]);
  const [snapshot, setSnapshot] = useState<Snapshot | null>(null);
  const [directory, setDirectory] = useState('');
  const [items, setItems] = useState<SnapshotItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [selectedPaths, setSelectedPaths] = useState<string[]>([]);
  const [searchSubject, setSearchSubject] = useState('');
  const [searchSender, setSearchSender] = useState('');
  const [searchFrom, setSearchFrom] = useState('');
  const [searchTo, setSearchTo] = useState('');
  const [searchActive, setSearchActive] = useState(false);
  const [searchLoading, setSearchLoading] = useState(false);
  const [searchItems, setSearchItems] = useState<SnapshotItem[]>([]);
  const [searchHasMore, setSearchHasMore] = useState(false);
  const verification = useBackupVerification({ jobID, onError: setError });
  const {
    open: restoreOpen, changeOpen: changeRestoreOpen, profiles, form, updateForm, targetReady,
    mailSourceFolders, mailTargetFolders, mailMapping, mailFoldersLoading, mailFoldersError,
    loadMailFolders, updateMailMapping,
    preview, previewLoading, createPreview, cancelPreview,
    passphraseField, canStart: canStartRestore, starting: restoreStarting, startError: restoreStartError, start: startRestore,
    run: restoreRun, cancelRun, history: restoreRuns, cancelHistoryRun, downloadReport, items: restoreItems, itemsRunID, loadItems,
  } = useSnapshotRestore({ jobID, encrypted, isMailBackup, onError: setError });
  const directProviderOptions = isMailBackup ? MAIL_PROVIDERS : RESTORE_TARGET_PROVIDERS;
  const verifyModeId = useId();
  const verifyBudgetId = useId();
  const verifyFullId = useId();
  const targetProfileSelectId = useId();
  const directProviderSelectId = useId();
  const directUrlInputId = useId();
  const directUsernameInputId = useId();
  const directPasswordInputId = useId();
  const directRefreshTokenInputId = useId();
  const targetFolderInputId = useId();
  const conflictStrategySelectId = useId();
  const restoreThreadsInputId = useId();
  const restoreBandwidthInputId = useId();
  const mailSearchSubjectId = useId();
  const mailSearchSenderId = useId();
  const mailSearchFromId = useId();
  const mailSearchToId = useId();

  useEffect(() => {
    let disposed = false;
    void listBackupSnapshots<Snapshot>({ backupId: jobID })
      .then((result) => {
        if (disposed) return;
        if (result.ok === false) {
          setError(t('backup.snapshotLoadFailed'));
          return;
        }
        setSnapshots(result.data || []);
      })
      .catch(() => !disposed && setError(t('backup.snapshotLoadFailed')))
      .finally(() => !disposed && setLoading(false));
    return () => { disposed = true; };
  }, [jobID, t]);

  useEffect(() => {
    if (!snapshot) return;
    let disposed = false;
    void listSnapshotItems<SnapshotItem>({ backupId: jobID, snapshotId: snapshot.id, path: directory || undefined })
      .then((result) => {
        if (disposed) return;
        if (result.ok === false) {
          setError(t('backup.snapshotLoadFailed'));
          return;
        }
        setItems(result.data || []);
      })
      .catch(() => !disposed && setError(t('backup.snapshotLoadFailed')))
      .finally(() => !disposed && setLoading(false));
    return () => { disposed = true; };
  }, [directory, jobID, snapshot, t]);

  const togglePath = (value: string) => setSelectedPaths((current) => {
    if (current.includes(value)) return current.filter((selected) => selected !== value);
    if (value === '') return [''];
    if (current.some((selected) => selected === '' || value.startsWith(`${selected}/`))) return current;
    return [...current.filter((selected) => !selected.startsWith(`${value}/`)), value];
  });
  const resetMailSearch = () => {
    setSearchSubject('');
    setSearchSender('');
    setSearchFrom('');
    setSearchTo('');
    setSearchActive(false);
    setSearchItems([]);
    setSearchHasMore(false);
  };
  const runMailSearch = async (offset: number, append: boolean) => {
    if (!snapshot) return;
    setSearchLoading(true);
    setError('');
    try {
      const result = await searchSnapshotItems<SnapshotItem>({
        backupId: jobID,
        snapshotId: snapshot.id,
        payload: {
          subject: searchSubject.trim() || undefined,
          sender: searchSender.trim() || undefined,
          from: searchFrom || undefined,
          to: searchTo || undefined,
          limit: MAIL_SEARCH_PAGE_SIZE,
          offset,
        },
      });
      if (result.ok === false) {
        setError(translateApiError(result.errorCode));
        return;
      }
      const nextItems = result.data?.items || [];
      setSearchActive(true);
      setSearchItems((current) => (append ? [...current, ...nextItems] : nextItems));
      setSearchHasMore(Boolean(result.data?.has_more));
    } catch {
      setError(t('backup.mailSearchFailed'));
    } finally {
      setSearchLoading(false);
    }
  };
  const submitRestore = async () => {
    if (await startRestore()) setSelectedPaths([]);
  };

  if (!snapshot) {
    return <Card padding={5}><section aria-label={t('backup.browseSnapshots')}>
      <div className="mb-4 flex items-center justify-between gap-3">
        <h2 className="font-display text-lg font-semibold">{t('backup.browseSnapshots')}</h2>
        <Button variant="secondary" size="sm" onClick={onBack}>{t('common.back')}</Button>
      </div>
      {loading && <p className="text-sm text-[var(--color-text-secondary)]">{t('common.loading')}</p>}
       {error && <div className="mb-3" role="alert"><Banner status="error" title={error} /></div>}
       <div className="mb-4 space-y-2 rounded-[var(--radius-element)] border border-[var(--color-border)] p-3" aria-label={t('backup.verifyTitle')}>
         <h3 className="text-sm font-semibold">{t('backup.verifyTitle')}</h3>
         {encrypted && <p className="max-w-prose text-xs text-[var(--color-text-secondary)]">{t('backup.verifyEncryptedHint')}</p>}
          <div className="flex flex-wrap items-end gap-2 text-xs">
            <div>
              <label htmlFor={verifyModeId} className="block">{t('backup.verifyMode')}</label>
              <select id={verifyModeId} className="ui-input px-3 py-2 mt-1" value={verification.mode} onChange={(event) => verification.setMode(event.target.value)}>
                <option value="METADATA">{t('backup.verifyMetadata')}</option>
                <option value="BUDGETED">{t('backup.verifyBudgeted')}</option>
                <option value="FULL">{t('backup.verifyFull')}</option>
              </select>
            </div>
            {verification.mode === 'BUDGETED' && (
              <div>
                <label htmlFor={verifyBudgetId} className="block">{t('backup.verifyBudget')}</label>
                <input id={verifyBudgetId} className="ui-input px-3 py-2 mt-1 w-24" type="number" min="64" max="1048576" value={verification.budgetMiB} onChange={(event) => verification.setBudgetMiB(Number(event.target.value))} />
              </div>
            )}
            {verification.mode === 'FULL' && (
              <div className="flex items-center gap-1">
                <input id={verifyFullId} type="checkbox" checked={verification.fullConfirmed} onChange={(event) => verification.setFullConfirmed(event.target.checked)} />
                <label htmlFor={verifyFullId}>{t('backup.verifyConfirmFull')}</label>
              </div>
            )}
            <Button variant="secondary" size="sm" disabled={!verification.canStart} onClick={() => void verification.start()}>{t('backup.verifyStart')}</Button>
          </div>
          {verification.verifies.slice(0, 3).map((verify) => <div key={verify.id} className="flex flex-wrap items-center justify-between gap-2 text-xs" role="status"><span>{verify.verify_mode} · {verify.state} · {verify.checked_packs}/{verify.total_packs} · {formatBytes(verify.processed_bytes)} · {t('backup.verifyDamage', { missing: verify.missing_packs, damaged: verify.damaged_packs })}</span>{isVerifyActive(verify) && <Button variant="secondary" size="sm" disabled={verification.busy} onClick={() => void verification.cancel(verify.id)}>{t('backup.verifyCancel')}</Button>}</div>)}
        </div>
       {restoreRuns.length > 0 && <section className="mb-4 rounded-[var(--radius-element)] border border-[var(--color-border)] p-3" aria-label={t('backup.restoreHistory')}><h3 className="mb-2 text-sm font-semibold">{t('backup.restoreHistory')}</h3><div className="space-y-1 text-xs">{restoreRuns.slice(0, 10).map((run) => <div key={run.id} className="flex flex-wrap items-center justify-between gap-2"><span className="flex flex-wrap items-center gap-1.5"><StatusBadge status={run.status} size="sm" /><span>{t('migrations.filesCount', { processed: run.processed_files, total: run.total_files })} · {formatBytes(run.processed_bytes)} / {formatBytes(run.total_bytes)}</span>{run.status === 'WAITING_RATE_LIMIT' && <span className="text-[var(--color-text-secondary)]">{run.resume_after ? t('backup.restoreWaitingRateLimitNextAttempt', { time: formatDateTime(run.resume_after) }) : t('backup.restoreWaitingRateLimitAutoResume')}</span>}</span><span className="flex gap-2"><button type="button" className="ui-link" onClick={() => void loadItems(run.id)}>{t('backup.restoreItems')}</button>{!isRestoreFinished(run) && run.status !== 'CANCELLING' && <button type="button" className="ui-link" onClick={() => void cancelHistoryRun(run.id)}>{t('backup.restoreCancel')}</button>}{isRestoreFinished(run) && <button type="button" className="ui-link" onClick={() => void downloadReport(run.id)}>{t('backup.restoreReport')}</button>}</span></div>)}</div>{itemsRunID && <div className="mt-3 max-h-48 overflow-y-auto border-t border-[var(--color-border)] pt-2 text-xs">{restoreItems.map((item) => <div key={item.id} className="py-1"><strong>{item.status}</strong> · {item.snapshot_relative_path} → {item.target_path}{item.verification_kind ? ` · ${item.verification_kind}` : ''}{item.error_code ? ` · ${translateApiError(item.error_code)}` : ''}</div>)}</div>}</section>}
       {!loading && !error && snapshots.length === 0 && <p className="text-sm text-[var(--color-text-secondary)]">{t('backup.noSnapshots')}</p>}
      <div className="space-y-2">
        {snapshots.map((candidate) => <button key={candidate.id} type="button" onClick={() => { setLoading(true); setError(''); setSnapshot(candidate); setDirectory(''); }} className="flex w-full items-center justify-between gap-4 rounded-[var(--radius-element)] border border-[var(--color-border)] bg-[var(--color-background-surface)] px-4 py-3 text-left hover:bg-[var(--color-overlay-hover)] transition-colors">
          <span><strong className="block text-sm">{formatDateTime(candidate.created_at)}</strong><span className="text-xs text-[var(--color-text-secondary)]">{t('migrations.filesCount', { processed: candidate.total_files, total: candidate.total_files })} · {formatBytes(candidate.total_bytes)}</span></span>
          <span className="text-xs font-semibold">{candidate.state}</span>
        </button>)}
      </div>
    </section></Card>;
  }

  const selectedTargetProvider = form.targetMode === 'profile'
    ? (profiles.find((p) => p.id === form.targetProfileID)?.provider ?? '')
    : form.directProvider;
  const restoreLimitEstimate = isMailBackup
    ? getTransferLimitEstimate('', selectedTargetProvider, preview?.total_bytes ?? 0)
    : null;
  const crumbs = directory ? directory.split('/') : [];
  const visibleItems = searchActive ? searchItems : items;
  const listLoading = searchActive ? searchLoading : loading;
  const mailItemDisplaySubject = (item: SnapshotItem) => item.metadata?.subject?.trim() || t('backup.mailNoSubject');
  const mailItemDisplayDate = (item: SnapshotItem) => item.metadata?.received_at || item.metadata?.sent_at || item.mtime;

  return <Card padding={5}><section aria-label={t('backup.snapshotContents')}>
    <div className="mb-4 flex items-center justify-between gap-3">
      <div><h2 className="font-display text-lg font-semibold">{t('backup.snapshotContents')}</h2><p className="text-xs text-[var(--color-text-secondary)]">{formatDateTime(snapshot.created_at)}</p></div>
      <Button variant="secondary" size="sm" onClick={() => { setSnapshot(null); setItems([]); resetMailSearch(); }}>{t('common.back')}</Button>
    </div>
    <nav className="mb-3 flex flex-wrap items-center gap-1 text-xs" aria-label={t('backup.snapshotPath')}>
      <Button variant="secondary" size="sm" onClick={() => { setSearchActive(false); setLoading(true); setError(''); setDirectory(''); }}>/</Button>
      {crumbs.map((crumb, index) => <Button key={`${crumb}-${index}`} variant="secondary" size="sm" onClick={() => { setSearchActive(false); setLoading(true); setError(''); setDirectory(crumbs.slice(0, index + 1).join('/')); }}>{crumb}</Button>)}
    </nav>
    {isMailBackup && (
      <form
        aria-label={t('backup.mailSearchTitle')}
        className="mb-3 grid gap-2 rounded-[var(--radius-element)] border border-[var(--color-border)] p-3 sm:grid-cols-2 lg:grid-cols-5"
        onSubmit={(event) => {
          event.preventDefault();
          void runMailSearch(0, false);
        }}
      >
        <div>
          <label htmlFor={mailSearchSubjectId} className="block text-xs font-medium">{t('backup.mailSearchSubject')}</label>
          <input id={mailSearchSubjectId} type="text" className="ui-input mt-1 w-full px-3 py-1.5 text-sm" value={searchSubject} onChange={(event) => setSearchSubject(event.target.value)} />
        </div>
        <div>
          <label htmlFor={mailSearchSenderId} className="block text-xs font-medium">{t('backup.mailSearchSender')}</label>
          <input id={mailSearchSenderId} type="text" className="ui-input mt-1 w-full px-3 py-1.5 text-sm" value={searchSender} onChange={(event) => setSearchSender(event.target.value)} />
        </div>
        <div>
          <label htmlFor={mailSearchFromId} className="block text-xs font-medium">{t('backup.mailSearchFrom')}</label>
          <input id={mailSearchFromId} type="date" className="ui-input mt-1 w-full px-3 py-1.5 text-sm" value={searchFrom} onChange={(event) => setSearchFrom(event.target.value)} />
        </div>
        <div>
          <label htmlFor={mailSearchToId} className="block text-xs font-medium">{t('backup.mailSearchTo')}</label>
          <input id={mailSearchToId} type="date" className="ui-input mt-1 w-full px-3 py-1.5 text-sm" value={searchTo} onChange={(event) => setSearchTo(event.target.value)} />
        </div>
        <div className="flex items-end gap-2">
          <Button type="submit" variant="primary" size="sm" disabled={searchLoading}>{t('backup.mailSearchButton')}</Button>
          {(searchActive || searchSubject || searchSender || searchFrom || searchTo) && (
            <Button type="button" variant="secondary" size="sm" onClick={resetMailSearch}>{t('backup.mailSearchClear')}</Button>
          )}
        </div>
      </form>
    )}
    <div className="mb-3 flex flex-wrap items-center gap-2">
      <Button variant="secondary" size="sm" onClick={() => togglePath('')} aria-pressed={selectedPaths.includes('')}>{t('backup.restoreAll')}</Button>
      <Button variant="primary" size="sm" disabled={selectedPaths.length === 0} onClick={() => changeRestoreOpen(true)}>{t('backup.restoreSelected', { count: selectedPaths.length })}</Button>
    </div>
    {restoreOpen && (
      <Dialog isOpen onOpenChange={changeRestoreOpen} purpose="form" width={512} maxHeight="90dvh" padding={0}>
        <DialogHeader title={t('backup.restoreTitle')} onOpenChange={changeRestoreOpen} hasDivider className="shrink-0 p-4" />
        <div className="space-y-3 overflow-y-auto p-5">
          {(error || restoreStartError) && <div role="alert"><Banner status="error" title={error || restoreStartError} /></div>}
          <fieldset className="space-y-2 rounded-[var(--radius-element)] border border-[var(--color-border)] p-3"><legend className="px-1 text-xs font-medium">{t('backup.restoreTarget')}</legend><label className="mr-3 text-xs"><input type="radio" checked={form.targetMode === 'profile'} onChange={() => updateForm({ targetMode: 'profile' })} /> {t('backup.restoreSavedTarget')}</label><label className="text-xs"><input type="radio" checked={form.targetMode === 'direct'} onChange={() => updateForm({ targetMode: 'direct' })} /> {t('backup.restoreDirectTarget')}</label>{form.targetMode === 'profile' ? <div className="mt-2"><label htmlFor={targetProfileSelectId} className="block text-xs font-medium">{t('backup.restoreChooseTarget')}</label><select id={targetProfileSelectId} className="ui-input px-3 py-2 mt-1 w-full" value={form.targetProfileID} onChange={(event) => updateForm({ targetProfileID: event.target.value })}><option value="">{t('backup.restoreChooseTarget')}</option>{profiles.map((profile) => <option key={profile.id} value={profile.id}>{profile.name} ({profile.provider})</option>)}</select></div> : <div className="mt-2 grid gap-2"><div><label htmlFor={directProviderSelectId} className="text-xs">{t('backup.restoreProvider')}</label><select id={directProviderSelectId} className="ui-input px-3 py-2 mt-1 w-full" value={form.directProvider} onChange={(event) => updateForm({ directProvider: event.target.value })}>{directProviderOptions.map((provider) => <option key={provider} value={provider}>{provider}</option>)}</select></div>{form.directProvider !== 'local' && <><div><label htmlFor={directUrlInputId} className="text-xs">{t('backup.restoreEndpoint')}</label><input id={directUrlInputId} className="ui-input px-3 py-2 mt-1 w-full" value={form.directURL} onChange={(event) => updateForm({ directURL: event.target.value })} autoComplete="url" /></div><div><label htmlFor={directUsernameInputId} className="text-xs">{t('backup.restoreUsername')}</label><input id={directUsernameInputId} className="ui-input px-3 py-2 mt-1 w-full" value={form.directUsername} onChange={(event) => updateForm({ directUsername: event.target.value })} autoComplete="username" /></div><div><label htmlFor={directPasswordInputId} className="text-xs">{t('backup.restorePassword')}</label><input id={directPasswordInputId} className="ui-input px-3 py-2 mt-1 w-full" type="password" value={form.directPassword} onChange={(event) => updateForm({ directPassword: event.target.value })} autoComplete="current-password" /></div>{isOAuthProvider(form.directProvider) && <div><label htmlFor={directRefreshTokenInputId} className="text-xs">{t('backup.restoreRefreshToken')}</label><input id={directRefreshTokenInputId} className="ui-input px-3 py-2 mt-1 w-full" type="password" value={form.directRefreshToken} onChange={(event) => updateForm({ directRefreshToken: event.target.value })} autoComplete="off" /></div>}</>}</div>}</fieldset>
          {isMailBackup ? (
            <fieldset className="space-y-2 rounded-[var(--radius-element)] border border-[var(--color-border)] p-3">
              <legend className="px-1 text-xs font-medium">{t('backup.restoreMailDestination')}</legend>
              <div className="flex flex-wrap gap-3 text-xs">
                <label className="flex items-center gap-1.5">
                  <input
                    type="radio"
                    name="mail-restore-mode"
                    checked={form.mailRestoreMode === 'dated'}
                    onChange={() => updateForm({ mailRestoreMode: 'dated' })}
                  />
                  <span>{t('backup.restoreMailModeDated')}</span>
                </label>
                <label className="flex items-center gap-1.5">
                  <input
                    type="radio"
                    name="mail-restore-mode"
                    checked={form.mailRestoreMode === 'original'}
                    onChange={() => {
                      updateForm({ mailRestoreMode: 'original' });
                      if (targetReady && snapshot) {
                        void loadMailFolders(snapshot.id, selectedPaths);
                      }
                    }}
                  />
                  <span>{t('backup.restoreMailModeOriginal')}</span>
                </label>
              </div>
              {form.mailRestoreMode === 'dated' ? (
                <div className="pt-1">
                  <label htmlFor={targetFolderInputId} className="block text-xs font-medium">{t('backup.restoreFolder')}</label>
                  <input id={targetFolderInputId} className="ui-input px-3 py-2 mt-1 w-full" value={form.targetRoot} onChange={(event) => updateForm({ targetRoot: event.target.value })} />
                  <p className="mt-1 text-xs text-[var(--color-text-secondary)]">{t('backup.restoreMailTargetHint')}</p>
                </div>
              ) : (
                <div className="space-y-2 pt-1 text-xs">
                  <p className="text-[var(--color-text-secondary)]">{t('backup.restoreMailOriginalHint')}</p>
                  <div className="flex items-center justify-between gap-2">
                    <span className="font-medium">{t('backup.restoreMailMappingTitle')}</span>
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      disabled={!targetReady || mailFoldersLoading}
                      onClick={() => void loadMailFolders(snapshot.id, selectedPaths)}
                    >
                      {t('backup.restoreMailMappingReload')}
                    </Button>
                  </div>
                  {mailFoldersLoading && <p className="text-[var(--color-text-secondary)]">{t('backup.restoreMailMappingLoading')}</p>}
                  {mailFoldersError && <div role="alert"><Banner status="error" title={mailFoldersError} /></div>}
                  {!mailFoldersLoading && mailSourceFolders.length > 0 && (
                    <div className="divide-y divide-[var(--color-border)] rounded-[var(--radius-element)] border border-[var(--color-border)]">
                      {mailSourceFolders.map((folder) => {
                        const currentTarget = mailMapping[folder.path] ?? folder.path;
                        const targetPaths = mailTargetFolders
                          .filter((tf) => !tf.no_select && tf.path)
                          .map((tf) => tf.path);
                        return (
                          <div key={folder.path} className="grid grid-cols-1 gap-1.5 p-2 sm:grid-cols-2 sm:items-center">
                            <span className="truncate font-medium" title={folder.path}>{folder.path}</span>
                            <div className="flex items-center gap-1.5">
                              <input
                                type="text"
                                list={`restore-mail-targets-${folder.path}`}
                                value={currentTarget}
                                aria-label={t('fileBrowser.mailMapping.targetFolderFor', { folder: folder.path })}
                                onChange={(event) => updateMailMapping(folder.path, event.target.value)}
                                className="ui-input w-full px-2 py-1 text-xs"
                              />
                              <datalist id={`restore-mail-targets-${folder.path}`}>
                                {targetPaths.map((tp) => <option key={tp} value={tp} />)}
                              </datalist>
                            </div>
                          </div>
                        );
                      })}
                    </div>
                  )}
                  {!mailFoldersLoading && !mailFoldersError && mailSourceFolders.length === 0 && targetReady && (
                    <p className="text-[var(--color-text-secondary)]">{t('backup.restoreMailMappingEmpty')}</p>
                  )}
                </div>
              )}
            </fieldset>
          ) : (
            <div>
              <label htmlFor={targetFolderInputId} className="block text-xs font-medium">{t('backup.restoreFolder')}</label>
              <input id={targetFolderInputId} className="ui-input px-3 py-2 mt-1 w-full" value={form.targetRoot} onChange={(event) => updateForm({ targetRoot: event.target.value })} />
            </div>
          )}
          {!isMailBackup && (
            <div><label htmlFor={conflictStrategySelectId} className="block text-xs font-medium">{t('backup.restoreConflict')}</label><select id={conflictStrategySelectId} className="ui-input px-3 py-2 mt-1 w-full" value={form.strategy} onChange={(event) => updateForm({ strategy: event.target.value })}><option value="RENAME">{t('backup.restoreRename')}</option><option value="SKIP">{t('backup.restoreSkip')}</option><option value="OVERWRITE">{t('backup.restoreOverwrite')}</option></select></div>
          )}
          <div className="grid gap-3 sm:grid-cols-2"><div><label htmlFor={restoreThreadsInputId} className="block text-xs font-medium">{t('backup.restoreThreads')}</label><input id={restoreThreadsInputId} className="ui-input px-3 py-2 mt-1 w-full" type="number" min="1" max="16" value={form.threads} onChange={(event) => updateForm({ threads: Math.max(1, Math.min(16, Number(event.target.value) || 1)) })} /></div><div><label htmlFor={restoreBandwidthInputId} className="block text-xs font-medium">{t('backup.restoreBandwidth')}</label><input id={restoreBandwidthInputId} className="ui-input px-3 py-2 mt-1 w-full" type="number" min="0" max="1000" value={form.bandwidthMbps} onChange={(event) => updateForm({ bandwidthMbps: Math.max(0, Math.min(1000, Number(event.target.value) || 0)) })} /></div></div>
          {restoreLimitEstimate && (
            <Banner
              status="info"
              title={t('backup.restoreProviderLimitTitle')}
              description={
                restoreLimitEstimate.estimatedDays !== null
                  ? t('backup.restoreProviderLimitUploadEstimate', {
                      provider: restoreLimitEstimate.limitingProvider,
                      limitMB: formatNumber(restoreLimitEstimate.limitMBPerDay),
                      days: restoreLimitEstimate.estimatedDays,
                    })
                  : t('backup.restoreProviderLimitUploadNotice', {
                      provider: restoreLimitEstimate.limitingProvider,
                      limitMB: formatNumber(restoreLimitEstimate.limitMBPerDay),
                    })
              }
            />
          )}
          {!preview ? <Button variant="primary" size="sm" disabled={previewLoading || !targetReady} onClick={() => void createPreview(snapshot.id, selectedPaths)}>{t('backup.restorePreview')}</Button> : <form className="space-y-2 text-xs" onSubmit={(event) => { event.preventDefault(); void submitRestore(); }}>{encrypted && preview.status === 'READY' && <PassphraseField label={t('backup.passphrase')} hint={t('backup.restorePassphraseHint')} {...passphraseField} />}<div className="flex flex-wrap items-center gap-3"><span>{preview.status === 'READY' ? t('backup.restorePreviewReady') : t('backup.restorePreviewRunning')}</span><span>{t('migrations.filesCount', { processed: preview.total_files, total: preview.total_files })} · {formatBytes(preview.total_bytes)}</span><Button type="submit" variant="primary" size="sm" disabled={!canStartRestore}>{t('backup.restoreStart')}</Button><Button variant="secondary" size="sm" disabled={restoreStarting} onClick={() => void cancelPreview()}>{t('backup.restoreCancelPreview')}</Button></div>{preview.status === 'READY' && <div className="rounded-[var(--radius-element)] border border-[var(--color-border)] p-2"><p>{t('backup.restorePreviewAdvisory')}</p><p>{isMailBackup ? t('backup.restoreMailPreviewCounts', { folders: preview.total_directories, added: Math.max(0, preview.total_files - preview.expected_skips - preview.unavailable_items), existing: preview.expected_skips, unavailable: preview.unavailable_items }) : t('backup.restorePreviewCounts', { dirs: preview.total_directories, files: preview.total_files, existing: preview.existing_file_conflicts, merge: preview.mergeable_directories, type: preview.type_conflicts, skipped: preview.expected_skips, renamed: preview.expected_renames, unavailable: preview.unavailable_items, metadata: preview.metadata_warnings })}</p>{preview.conflict_examples?.length > 0 && <ul className="mt-1 list-disc pl-4">{preview.conflict_examples.map((example, index) => <li key={`${example.path}-${index}`}>{example.path} · {example.outcome}</li>)}</ul>}</div>}</form>}
        </div>
      </Dialog>
    )}
    {restoreRun && <div className="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-[var(--radius-element)] border border-[var(--color-border)] p-3 text-xs" role="status">
      <span className="flex flex-wrap items-center gap-2">
        <strong>{t('backup.restoreProgress')}</strong>
        <StatusBadge status={restoreRun.status} size="sm" />
        <span>{t('migrations.filesCount', { processed: restoreRun.processed_files, total: restoreRun.total_files })} · {formatBytes(restoreRun.processed_bytes)} / {formatBytes(restoreRun.total_bytes)}</span>
        {restoreRun.status === 'WAITING_RATE_LIMIT' && (
          <span className="text-[var(--color-text-secondary)]">
            {restoreRun.resume_after
              ? t('backup.restoreWaitingRateLimitNextAttempt', { time: formatDateTime(restoreRun.resume_after) })
              : t('backup.restoreWaitingRateLimitAutoResume')}
          </span>
        )}
      </span>
      {!isRestoreFinished(restoreRun) && <Button variant="secondary" size="sm" onClick={() => void cancelRun()}>{t('backup.restoreCancel')}</Button>}
    </div>}
    {listLoading && <p className="text-sm text-[var(--color-text-secondary)]">{t('common.loading')}</p>}
    {error && !restoreOpen && <div className="mb-3" role="alert"><Banner status="error" title={error} /></div>}
    {!listLoading && !error && visibleItems.length === 0 && <p className="text-sm text-[var(--color-text-secondary)]">{searchActive ? t('backup.mailSearchEmpty') : t('backup.emptyFolder')}</p>}
    <ul className="divide-y divide-[var(--color-border)]">
      {visibleItems.map((item) => {
        // Gmail stores a message once but shows it in several folders, so the folder on
        // screen decides, not the one in the path. A search has no such folder.
        const shownPath = searchActive || item.is_dir || !directory ? item.relative_path : `${directory}/${item.name}`;
        const coveredByParent = isCoveredBySelectedParent(shownPath, selectedPaths);
        const checkboxLabel = !item.is_dir && isMailBackup ? mailItemDisplaySubject(item) : item.name;
        const messageDate = !item.is_dir && isMailBackup ? mailItemDisplayDate(item) : item.mtime;
        const folderLabel = searchActive && isMailBackup ? mailItemFolderLabel(item) : '';
        return (
          <li key={item.relative_path} className="flex items-center">
            <label className="ui-touch-target shrink-0"><input type="checkbox" checked={selectedPaths.includes(item.relative_path) || coveredByParent} disabled={coveredByParent} onChange={() => togglePath(item.relative_path)} aria-label={checkboxLabel} /></label>
            {item.is_dir ? (
              <button type="button" onClick={() => { setSearchActive(false); setLoading(true); setError(''); setDirectory(item.relative_path); }} className="flex w-full items-center gap-3 px-2 py-3 text-left hover:bg-[var(--color-overlay-hover)]"><FileIcon name={item.name} isDir className="size-5" /><span className="flex-1 text-sm">{item.name}</span><span className="text-xs text-[var(--color-text-secondary)]">{t('backup.folder')}</span></button>
            ) : isMailBackup ? (
              <div className="flex min-w-0 flex-1 items-center gap-3 px-2 py-3">
                <div className="min-w-0 flex-1">
                  <div className="truncate text-sm font-medium">{mailItemDisplaySubject(item)}</div>
                  <div className="truncate text-xs text-[var(--color-text-secondary)]">
                    {item.metadata?.sender || ''}
                    {folderLabel ? `${item.metadata?.sender ? ' · ' : ''}${folderLabel}` : ''}
                  </div>
                </div>
                <span className="shrink-0 text-xs text-[var(--color-text-secondary)]">
                  {messageDate ? formatDateTime(messageDate) : formatBytes(item.size_bytes)}
                </span>
              </div>
            ) : (
              <div className="flex items-center gap-3 px-2 py-3"><FileIcon name={item.name} className="size-5" /><span className="flex-1 truncate text-sm">{item.name}</span><span className="text-xs text-[var(--color-text-secondary)]">{formatBytes(item.size_bytes)}{item.mtime ? ` · ${formatDateTime(item.mtime)}` : ''}</span></div>
            )}
          </li>
        );
      })}
    </ul>
    {searchActive && searchHasMore && (
      <div className="mt-3 flex justify-center">
        <Button variant="secondary" size="sm" disabled={searchLoading} onClick={() => void runMailSearch(searchItems.length, true)}>{t('backup.mailSearchLoadMore')}</Button>
      </div>
    )}
  </section></Card>;
}
