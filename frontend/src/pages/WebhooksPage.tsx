import { useCallback, useEffect, useState } from 'react';
import { useOutletContext } from 'react-router-dom';
import { Button } from '@astryxdesign/core/Button';
import { StatusDot } from '@astryxdesign/core/StatusDot';
import { RefreshCw, Send, SlidersHorizontal, Webhook } from 'lucide-react';
import { api } from '../lib/api';
import { formatRelativeTime, truncate } from '../lib/format';
import type { Account, WebhookWatcherStatus } from '../lib/types';
import type { ShellOutletContext } from '../components/AppShell';
import { useToast } from '../components/Toast';
import { EmptyState } from '../components/EmptyState';
import { WebhookDialog } from '../components/drawers/WebhookDialog';

export function WebhooksPage() {
  const { autoRefresh } = useOutletContext<ShellOutletContext>();
  const { notify } = useToast();

  const [watchers, setWatchers] = useState<WebhookWatcherStatus[]>([]);
  const [accounts, setAccounts] = useState<Account[]>([]);
  const [loading, setLoading] = useState(true);
  const [testingId, setTestingId] = useState<string | null>(null);
  const [editAccount, setEditAccount] = useState<Account | null>(null);

  const loadData = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const [whList, acctList] = await Promise.all([api.getWebhooksStatus(), api.listAccounts()]);
      setWatchers(whList);
      setAccounts(acctList);
    } catch {
      // auth handled by AppShell
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    loadData();
  }, [loadData]);

  useEffect(() => {
    if (!autoRefresh) return;
    const id = window.setInterval(() => loadData(true), 8000);
    return () => window.clearInterval(id);
  }, [autoRefresh, loadData]);

  const handleTest = async (accountId: string, label: string) => {
    setTestingId(accountId);
    try {
      const res = await api.testAccountWebhook(accountId);
      if (res.ok) {
        notify(`Webhook test for ${label} succeeded (HTTP ${res.status_code}, ${res.latency_ms}ms).`, 'success');
      } else {
        notify(`Webhook test failed: ${res.error || `HTTP ${res.status_code}`}`, 'error');
      }
      await loadData(true);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Webhook test failed', 'error');
    } finally {
      setTestingId(null);
    }
  };

  const totalDelivered = watchers.reduce((sum, w) => sum + (w.delivered_count || 0), 0);
  const totalFailed = watchers.reduce((sum, w) => sum + (w.failed_count || 0), 0);
  const connectedCount = watchers.filter((w) => w.running && w.connected).length;

  const accountMap = new Map(accounts.map((a) => [a.id, a]));

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Outbound Webhooks</h1>
          <p className="m2a-page-subtitle">
            Live watcher status, delivery counters, and test dispatch for per-account Muse.ai event streams.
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
        </div>
      </div>

      <div className="m2a-metrics-strip">
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Active Watchers</span>
          <span className="m2a-metric-value">
            {connectedCount} / {watchers.filter((w) => w.enabled).length}
          </span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Delivered Events</span>
          <span className="m2a-metric-value">{totalDelivered}</span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Failed Deliveries</span>
          <span className="m2a-metric-value">{totalFailed}</span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Configured Accounts</span>
          <span className="m2a-metric-value">{accounts.length}</span>
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <h2 className="m2a-panel-title">Watcher Status</h2>
          <span className="m2a-muted">Polls every configured account tab via CDP</span>
        </div>

        {accounts.length === 0 && !loading ? (
          <EmptyState
            icon={<Webhook size={28} />}
            title="No accounts available"
            description="Add an account first, then configure its outbound webhook target URL."
          />
        ) : (
          <div className="m2a-table-wrap">
            <table className="m2a-table">
              <thead>
                <tr>
                  <th>Account</th>
                  <th>Watcher</th>
                  <th>Target URL</th>
                  <th>Delivered / Failed</th>
                  <th>Last Poll</th>
                  <th>Last Event</th>
                  <th style={{ textAlign: 'right' }}>Actions</th>
                </tr>
              </thead>
              <tbody>
                {accounts.map((acct) => {
                  const w = watchers.find((x) => x.account_id === acct.id);
                  const enabled = Boolean(w?.enabled ?? acct.webhook?.enabled);
                  const url = w?.url || acct.webhook?.url || '';
                  const variant = !enabled
                    ? 'neutral'
                    : w?.running && w?.connected
                      ? 'success'
                      : w?.running
                        ? 'warning'
                        : 'error';
                  const stateLabel = !enabled
                    ? 'Disabled'
                    : w?.running && w?.connected
                      ? 'Connected'
                      : w?.running
                        ? 'Connecting'
                        : 'Stopped';

                  return (
                    <tr key={acct.id}>
                      <td>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                          <span style={{ fontWeight: 600 }}>{acct.label}</span>
                          <span className="m2a-mono m2a-muted" style={{ fontSize: 11.5 }}>
                            {acct.id}
                          </span>
                        </div>
                      </td>
                      <td>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                          <StatusDot variant={variant} label={stateLabel} />
                          {w?.last_error && (
                            <span className="m2a-error-text" style={{ fontSize: 11.5 }}>
                              {truncate(w.last_error, 42)}
                            </span>
                          )}
                        </div>
                      </td>
                      <td>
                        {url ? (
                          <span className="m2a-mono" style={{ fontSize: 12 }}>
                            {truncate(url, 40)}
                          </span>
                        ) : (
                          <span className="m2a-muted">Not configured</span>
                        )}
                      </td>
                      <td>
                        <span className="m2a-num">
                          {w?.delivered_count ?? 0} / {w?.failed_count ?? 0}
                        </span>
                      </td>
                      <td>
                        <span className="m2a-muted">{formatRelativeTime(w?.last_poll_at)}</span>
                      </td>
                      <td>
                        <span className="m2a-muted">{formatRelativeTime(w?.last_event_at)}</span>
                      </td>
                      <td style={{ textAlign: 'right', whiteSpace: 'nowrap' }}>
                        <div className="m2a-row" style={{ justifyContent: 'flex-end', gap: 6 }}>
                          <Button
                            label="Test"
                            variant="secondary"
                            size="sm"
                            icon={<Send size={13} />}
                            isLoading={testingId === acct.id}
                            isDisabled={!url}
                            onClick={() => handleTest(acct.id, acct.label)}
                          />
                          <Button
                            label="Configure"
                            variant="ghost"
                            size="sm"
                            icon={<SlidersHorizontal size={13} />}
                            onClick={() => setEditAccount(accountMap.get(acct.id) || acct)}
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

      <WebhookDialog
        account={editAccount}
        onClose={() => setEditAccount(null)}
        onSuccess={() => loadData(true)}
      />
    </div>
  );
}
