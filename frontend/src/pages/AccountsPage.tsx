import React, { useCallback, useEffect, useState } from 'react';
import { useNavigate, useOutletContext } from 'react-router-dom';
import { Button } from '@astryxdesign/core/Button';
import { Switch } from '@astryxdesign/core/Switch';
import { StatusDot } from '@astryxdesign/core/StatusDot';
import { Banner } from '@astryxdesign/core/Banner';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { TextInput } from '@astryxdesign/core/TextInput';
import {
  Plus,
  RefreshCw,
  Activity,
  Webhook,
  Globe,
  Cookie,
  Trash2,
  Gauge,
  FlaskConical,
  Users,
  Pencil,
} from 'lucide-react';
import { api } from '../lib/api';
import { formatExpiry, formatRelativeTime, formatTimestamp, truncate } from '../lib/format';
import type { Account, KeepaliveStatus, WebhookWatcherStatus } from '../lib/types';
import type { ShellOutletContext } from '../components/AppShell';
import { useToast } from '../components/Toast';
import { EmptyState } from '../components/EmptyState';
import { AddAccountDialog } from '../components/drawers/AddAccountDialog';
import { ProxyDialog } from '../components/drawers/ProxyDialog';
import { WebhookDialog } from '../components/drawers/WebhookDialog';
import { CookiesDialog } from '../components/drawers/CookiesDialog';

export function AccountsPage() {
  const navigate = useNavigate();
  const { autoRefresh, refreshStatus } = useOutletContext<ShellOutletContext>();
  const { notify } = useToast();

  const [accounts, setAccounts] = useState<Account[]>([]);
  const [watchers, setWatchers] = useState<Record<string, WebhookWatcherStatus>>({});
  const [keepalive, setKeepalive] = useState<KeepaliveStatus | null>(null);
  const [loading, setLoading] = useState(true);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [keepaliveBusy, setKeepaliveBusy] = useState(false);

  const [addOpen, setAddOpen] = useState(false);
  const [proxyTarget, setProxyTarget] = useState<Account | null>(null);
  const [webhookTarget, setWebhookTarget] = useState<Account | null>(null);
  const [cookiesTarget, setCookiesTarget] = useState<Account | null>(null);
  const [renameTarget, setRenameTarget] = useState<Account | null>(null);
  const [renameDraft, setRenameDraft] = useState('');
  const [renaming, setRenaming] = useState(false);

  const loadData = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const [acctList, whList, ka] = await Promise.all([
        api.listAccounts(),
        api.getWebhooksStatus().catch(() => [] as WebhookWatcherStatus[]),
        api.getKeepaliveStatus().catch(() => null),
      ]);
      setAccounts(acctList);
      const map: Record<string, WebhookWatcherStatus> = {};
      for (const w of whList) {
        map[w.account_id] = w;
      }
      setWatchers(map);
      setKeepalive(ka);
    } catch {
      // handled by auth banner in AppShell if 401
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    loadData();
  }, [loadData]);

  useEffect(() => {
    if (!autoRefresh) return;
    const id = window.setInterval(() => loadData(true), 10000);
    return () => window.clearInterval(id);
  }, [autoRefresh, loadData]);

  const handleToggleEnabled = async (acct: Account, next: boolean) => {
    setBusyId(acct.id);
    try {
      await api.patchAccount(acct.id, { enabled: next });
      notify(`${acct.label} ${next ? 'enabled' : 'disabled'}.`, 'success');
      await Promise.all([loadData(true), refreshStatus()]);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to toggle account', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const handleTest = async (acct: Account) => {
    setBusyId(acct.id);
    try {
      const res = await api.testAccount(acct.id);
      const ok = Boolean(res.ok);
      const quotaSuffix = res.quota_error
        ? ` (quota error: ${res.quota_error})`
        : res.quota && res.quota.weekly_used_pct != null
          ? ` (quota: ${res.quota.weekly_used_pct}% used)`
          : '';
      const msg = res.message || (ok ? `${acct.label} session is valid` : res.error || 'invalid session');
      notify(`${msg}${quotaSuffix}`, ok && !res.quota_error ? 'success' : ok ? 'info' : 'error');
      await Promise.all([loadData(true), refreshStatus()]);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Test failed', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const handleKeepaliveSingle = async (acct: Account) => {
    setBusyId(acct.id);
    try {
      const res = await api.keepaliveSingle(acct.id);
      if (res.ok === false) {
        notify(`Keepalive failed for ${acct.label}: ${res.error || res.message || 'unknown error'}`, 'error');
      } else {
        notify(`Keepalive refreshed for ${acct.label}.`, 'success');
      }
      await loadData(true);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Keepalive failed', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const handleKeepaliveAll = async () => {
    setKeepaliveBusy(true);
    try {
      const res = await api.keepaliveAll(true);
      if (res.status === 'busy') {
        notify(res.message || 'Keepalive is already running in the background.', 'info');
      } else {
        notify(
          `Keepalive completed: ${res.refreshed_count ?? 0} refreshed, ${res.skipped_count ?? 0} skipped.`,
          'success',
        );
      }
      await Promise.all([loadData(true), refreshStatus()]);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Pool keepalive failed', 'error');
    } finally {
      setKeepaliveBusy(false);
    }
  };

  const handleQuota = async (acct: Account) => {
    setBusyId(acct.id);
    try {
      const q = await api.queryAccountQuota(acct.id);
      if (q.found) {
        const extra = q.extra_left ? `, extra ${q.extra_left}` : '';
        notify(`Quota (${acct.label}): ${q.plan || '?'} · ${q.weekly_used_pct ?? '?'}% used${extra}`, 'success');
      } else {
        notify(`No quota data found for ${acct.label}.`, 'info');
      }
      await loadData(true);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Quota query failed', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const openRename = (acct: Account) => {
    setRenameTarget(acct);
    setRenameDraft(acct.label);
  };

  const handleRenameSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!renameTarget || !renameDraft.trim()) return;
    setRenaming(true);
    try {
      await api.patchAccount(renameTarget.id, { label: renameDraft.trim() });
      notify(`Renamed account to "${renameDraft.trim()}".`, 'success');
      setRenameTarget(null);
      await loadData(true);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Rename failed', 'error');
    } finally {
      setRenaming(false);
    }
  };

  const handleDelete = async (acct: Account) => {
    if (!window.confirm(`Remove account "${acct.label}" from the pool? This cannot be undone.`)) return;
    setBusyId(acct.id);
    try {
      await api.deleteAccount(acct.id);
      notify(`Removed ${acct.label}.`, 'success');
      await Promise.all([loadData(true), refreshStatus()]);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Delete failed', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const enabledCount = accounts.filter((a) => a.enabled).length;
  const healthyCount = accounts.filter((a) => a.enabled && a.ok === true).length;
  const errorCount = accounts.filter((a) => a.enabled && a.ok === false).length;
  const disabledCount = accounts.filter((a) => !a.enabled).length;
  const activeWebhooks = Object.values(watchers).filter((w) => w.running && w.connected).length;

  const nowSec = Math.floor(Date.now() / 1000);
  const expiringSoon = accounts.filter(
    (a) => a.enabled && a.expires_at && a.expires_at - nowSec < 12 * 3600,
  );
  const expiredCount = expiringSoon.filter((a) => (a.expires_at ?? 0) <= nowSec).length;

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Account Pool</h1>
          <p className="m2a-page-subtitle">
            Manage Muse.ai session cookies, keepalive schedules, per-account proxies, and outbound webhooks.
          </p>
        </div>
        <div className="m2a-actions">
          <Button
            label="Refresh"
            variant="secondary"
            size="sm"
            icon={<RefreshCw size={14} />}
            isLoading={loading}
            onClick={() => loadData()}
          />
          <Button
            label="Keepalive All"
            variant="secondary"
            size="sm"
            icon={<Activity size={14} />}
            isLoading={keepaliveBusy}
            onClick={handleKeepaliveAll}
          />
          <Button
            label="Add Account"
            variant="primary"
            size="sm"
            icon={<Plus size={14} />}
            onClick={() => setAddOpen(true)}
          />
        </div>
      </div>

      {expiringSoon.length > 0 && (
        <Banner
          status={expiredCount > 0 ? 'error' : 'warning'}
          title={
            expiredCount > 0
              ? `${expiredCount} account${expiredCount === 1 ? '' : 's'} expired`
              : `${expiringSoon.length} account${expiringSoon.length === 1 ? '' : 's'} expiring within 12 hours`
          }
          description={`Affected: ${expiringSoon
            .slice(0, 4)
            .map((a) => a.label)
            .join(', ')}${expiringSoon.length > 4 ? ` +${expiringSoon.length - 4} more` : ''}. Re-import fresh cookies to avoid generation failures.`}
          endContent={
            <Button
              label="Open Cookie Helper"
              variant="secondary"
              size="sm"
              onClick={() => navigate('/cookie-helper')}
            />
          }
        />
      )}

      <div className="m2a-metrics-strip">
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Total Accounts</span>
          <span className="m2a-metric-value">{accounts.length}</span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Healthy / Enabled</span>
          <span className="m2a-metric-value">
            {healthyCount} / {enabledCount}
          </span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Error / Disabled</span>
          <span className="m2a-metric-value">
            {errorCount} / {disabledCount}
          </span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Webhooks · Keepalive</span>
          <span className="m2a-metric-value" style={{ fontSize: 16 }}>
            {activeWebhooks} live · {formatRelativeTime(keepalive?.last_run)}
          </span>
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <h2 className="m2a-panel-title">Accounts</h2>
          <span className="m2a-muted">{accounts.length} configured · LRU rotation & auto-keepalive active</span>
        </div>

        {accounts.length === 0 && !loading ? (
          <EmptyState
            icon={<Users size={28} />}
            title="No accounts in pool"
            description="Add a Muse.ai account by exporting cookies with the Cookie Helper extension or pasting cookies."
            action={
              <Button
                label="Add First Account"
                variant="primary"
                size="sm"
                icon={<Plus size={14} />}
                onClick={() => setAddOpen(true)}
              />
            }
          />
        ) : (
          <div className="m2a-table-wrap">
            <table className="m2a-table">
              <thead>
                <tr>
                  <th>Account</th>
                  <th>Status</th>
                  <th>Session Expiry</th>
                  <th>Proxy</th>
                  <th>Webhook</th>
                  <th>Quota</th>
                  <th style={{ textAlign: 'right' }}>Actions</th>
                </tr>
              </thead>
              <tbody>
                {accounts.map((acct) => {
                  const exp = formatExpiry(acct.expires_at ?? acct.sess_expires_at ?? acct.vml_expires_at);
                  const watcher = watchers[acct.id];
                  const isBusy = busyId === acct.id;
                  const whEnabled = Boolean(acct.webhook?.enabled);

                  let statusVariant: 'success' | 'warning' | 'error' | 'neutral' = 'neutral';
                  let statusLabel = 'Disabled';
                  if (acct.enabled) {
                    if (acct.ok === false) {
                      statusVariant = 'error';
                      statusLabel = 'Error';
                    } else if (acct.ok === true) {
                      statusVariant = 'success';
                      statusLabel = 'Ready';
                    } else {
                      statusVariant = 'warning';
                      statusLabel = 'Unchecked';
                    }
                  }

                  const sessDays =
                    acct.sess_expires_at && acct.sess_expires_at > nowSec
                      ? Math.max(0, Math.round((acct.sess_expires_at - nowSec) / 86400))
                      : null;

                  const expiryTitle = [
                    acct.expires_at ? `Lease expires: ${formatTimestamp(acct.expires_at)}` : null,
                    acct.sess_expires_at ? `Session (hatch_sess): ${formatTimestamp(acct.sess_expires_at)}` : null,
                    acct.onetap_expires_at
                      ? `One-Tap token: ${formatTimestamp(acct.onetap_expires_at)}`
                      : acct.one_tap_ready
                        ? 'One-Tap auto-renew: ready'
                        : null,
                  ]
                    .filter(Boolean)
                    .join('\n');

                  const ps = acct.proxy_status;
                  const proxyStateText = !acct.proxy?.server
                    ? null
                    : !ps?.checked_at
                      ? 'Untested'
                      : ps.proxy_reachable === true
                        ? `Reachable${ps.exit_ip ? ` (${ps.exit_ip})` : ''}`
                        : ps.proxy_reachable === false
                          ? 'Unreachable'
                          : 'Unconfirmed';

                  const q = acct.quota;
                  const quotaPct = q?.found && q.weekly_used_pct != null ? q.weekly_used_pct : null;
                  const quotaPlan = q?.plan ? q.plan.replace(/\s*plan\s*$/i, '') : null;
                  const quotaTooltip = q?.found
                    ? [
                        `Plan: ${q.plan || '?'}`,
                        quotaPct != null ? `Weekly used: ${quotaPct}%` : null,
                        q.weekly_reset ? `Weekly reset: ${q.weekly_reset}` : null,
                        q.extra_left ? `Extra left: ${q.extra_left}` : null,
                        q.checked_at ? `Checked: ${formatTimestamp(q.checked_at)}` : null,
                      ]
                        .filter(Boolean)
                        .join('\n')
                    : 'Not queried yet. Click the Quota button to check.';

                  return (
                    <tr key={acct.id}>
                      <td>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                          <div className="m2a-row" style={{ gap: 6 }}>
                            <span style={{ fontWeight: 600 }}>{acct.label}</span>
                            {typeof acct.cookie_count === 'number' && (
                              <span className="m2a-tag">{acct.cookie_count} ck</span>
                            )}
                          </div>
                          <span className="m2a-mono m2a-muted" style={{ fontSize: 11.5 }}>
                            {acct.id}
                          </span>
                          {acct.note && (
                            <span
                              className="m2a-muted"
                              style={{ fontSize: 11, maxWidth: 200, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                              title={acct.note}
                            >
                              {acct.note}
                            </span>
                          )}
                        </div>
                      </td>

                      <td>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
                          <div className="m2a-row" style={{ gap: 10 }}>
                            <Switch
                              label={`Toggle ${acct.label}`}
                              isLabelHidden
                              size="sm"
                              value={acct.enabled}
                              isDisabled={isBusy}
                              onChange={(v) => handleToggleEnabled(acct, v)}
                            />
                            <StatusDot variant={statusVariant} label={statusLabel} />
                          </div>
                          {acct.essential_ok === false && (
                            <span className="m2a-tag m2a-tag-error" title="Missing essential hatch_sess cookie">
                              Missing core cookie
                            </span>
                          )}
                        </div>
                      </td>

                      <td title={expiryTitle}>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                          <StatusDot variant={exp.tone} label={exp.text} />
                          <span className="m2a-muted" style={{ fontSize: 11.5 }}>
                            {sessDays !== null ? `Sess ${sessDays}d` : ''}
                            {sessDays !== null && acct.one_tap_ready ? ' · One-Tap' : acct.one_tap_ready ? 'One-Tap' : ''}
                            {(sessDays !== null || acct.one_tap_ready) ? ' · ' : ''}
                            Used {formatRelativeTime(acct.last_used)}
                          </span>
                        </div>
                      </td>

                      <td>
                        {acct.proxy?.server ? (
                          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                            <span className="m2a-mono" style={{ fontSize: 12 }} title={acct.proxy.server}>
                              {truncate(acct.proxy.server, 26)}
                            </span>
                            {proxyStateText && (
                              <span
                                className={ps?.proxy_reachable === false ? 'm2a-error-text' : 'm2a-muted'}
                                style={{ fontSize: 11.5 }}
                                title={ps?.checked_at ? `Tested ${formatTimestamp(ps.checked_at)}` : undefined}
                              >
                                {proxyStateText}
                              </span>
                            )}
                          </div>
                        ) : (
                          <span className="m2a-muted">Direct</span>
                        )}
                      </td>

                      <td>
                        {whEnabled ? (
                          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                            <StatusDot
                              variant={watcher?.connected ? 'success' : watcher?.running ? 'warning' : 'error'}
                              label={
                                watcher?.connected
                                  ? `Live (${watcher.delivered_count})`
                                  : watcher?.running
                                    ? 'Connecting'
                                    : 'Stopped'
                              }
                            />
                            <span className="m2a-mono m2a-muted" style={{ fontSize: 11 }}>
                              {truncate(acct.webhook?.url, 24)}
                            </span>
                          </div>
                        ) : (
                          <span className="m2a-muted">Off</span>
                        )}
                      </td>

                      <td title={quotaTooltip}>
                        {q?.found ? (
                          <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                            <span className="m2a-num">
                              {quotaPlan || 'Plan'}
                              {quotaPct != null ? ` · ${quotaPct}%` : ''}
                            </span>
                            <span className="m2a-muted" style={{ fontSize: 11 }}>
                              {q.extra_left ? `+${q.extra_left} · ` : ''}
                              {formatRelativeTime(q.checked_at)}
                            </span>
                          </div>
                        ) : (
                          <span className="m2a-muted">Unchecked</span>
                        )}
                      </td>

                      <td style={{ textAlign: 'right', whiteSpace: 'nowrap' }}>
                        <div className="m2a-row" style={{ justifyContent: 'flex-end', gap: 2 }}>
                          <Button
                            label="Test session"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            isDisabled={isBusy}
                            icon={<FlaskConical size={14} />}
                            onClick={() => handleTest(acct)}
                          />
                          <Button
                            label="Keepalive"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            isDisabled={isBusy}
                            icon={<Activity size={14} />}
                            onClick={() => handleKeepaliveSingle(acct)}
                          />
                          <Button
                            label="Query quota"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            isDisabled={isBusy}
                            icon={<Gauge size={14} />}
                            onClick={() => handleQuota(acct)}
                          />
                          <Button
                            label="Rename account"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            isDisabled={isBusy}
                            icon={<Pencil size={14} />}
                            onClick={() => openRename(acct)}
                          />
                          <Button
                            label="Configure proxy"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            icon={<Globe size={14} />}
                            onClick={() => setProxyTarget(acct)}
                          />
                          <Button
                            label="Configure webhook"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            icon={<Webhook size={14} />}
                            onClick={() => setWebhookTarget(acct)}
                          />
                          <Button
                            label="Update cookies"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            icon={<Cookie size={14} />}
                            onClick={() => setCookiesTarget(acct)}
                          />
                          <Button
                            label="Delete account"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            isDisabled={isBusy}
                            icon={<Trash2 size={14} />}
                            onClick={() => handleDelete(acct)}
                          />
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <AddAccountDialog
        isOpen={addOpen}
        onOpenChange={setAddOpen}
        onSuccess={() => {
          loadData(true);
          refreshStatus();
        }}
      />

      <ProxyDialog
        account={proxyTarget}
        onClose={() => setProxyTarget(null)}
        onSuccess={() => loadData(true)}
      />

      <WebhookDialog
        account={webhookTarget}
        onClose={() => setWebhookTarget(null)}
        onSuccess={() => loadData(true)}
      />

      <CookiesDialog
        account={cookiesTarget}
        onClose={() => setCookiesTarget(null)}
        onSuccess={() => loadData(true)}
      />

      <Dialog
        isOpen={Boolean(renameTarget)}
        onOpenChange={(open) => !open && setRenameTarget(null)}
        width={420}
        purpose="form"
        padding={4}
      >
        <DialogHeader
          title="Rename Account"
          subtitle={`Update display label for ${renameTarget?.id || ''}.`}
          onOpenChange={(open) => !open && setRenameTarget(null)}
          hasDivider
        />
        <form onSubmit={handleRenameSubmit} className="m2a-stack" style={{ marginTop: 14 }}>
          <TextInput
            label="New Label"
            value={renameDraft}
            onChange={(v) => setRenameDraft(v)}
            placeholder="e.g. muse-main"
          />
          <div className="m2a-row" style={{ justifyContent: 'flex-end', marginTop: 4 }}>
            <Button label="Cancel" variant="ghost" size="sm" type="button" onClick={() => setRenameTarget(null)} />
            <Button
              label="Save"
              variant="primary"
              size="sm"
              type="submit"
              isLoading={renaming}
              isDisabled={!renameDraft.trim()}
            />
          </div>
        </form>
      </Dialog>
    </div>
  );
}
