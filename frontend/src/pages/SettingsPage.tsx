import { useCallback, useEffect, useState } from 'react';
import { useOutletContext } from 'react-router-dom';
import { Button } from '@astryxdesign/core/Button';
import { TextInput } from '@astryxdesign/core/TextInput';
import { StatusDot } from '@astryxdesign/core/StatusDot';
import {
  Copy,
  Check,
  RotateCw,
  RefreshCw,
  Download,
  Sun,
  Moon,
  Monitor,
  Eye,
  EyeOff,
  ExternalLink,
} from 'lucide-react';
import { api } from '../lib/api';
import { useAuth } from '../lib/auth';
import { useColorMode, type ColorMode } from '../lib/theme';
import type { UpdateStatus } from '../lib/types';
import type { ShellOutletContext } from '../components/AppShell';
import { useToast } from '../components/Toast';

export function SettingsPage() {
  const { status, refreshStatus } = useOutletContext<ShellOutletContext>();
  const { setApiKey } = useAuth();
  const { mode, setMode } = useColorMode();
  const { notify } = useToast();

  const [baseUrl, setBaseUrl] = useState('');
  const [copiedBaseUrl, setCopiedBaseUrl] = useState(false);

  const [keyDisplay, setKeyDisplay] = useState('');
  const [showKey, setShowKey] = useState(false);
  const [copiedKey, setCopiedKey] = useState(false);
  const [rotating, setRotating] = useState(false);

  const [queueTimeoutInput, setQueueTimeoutInput] = useState('0');
  const [savingQueue, setSavingQueue] = useState(false);

  const [updateInfo, setUpdateInfo] = useState<UpdateStatus | null>(null);
  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const [upgrading, setUpgrading] = useState(false);
  const [restartMsg, setRestartMsg] = useState('');

  const loadAll = useCallback(async () => {
    try {
      const [keyInfo, q, upd] = await Promise.all([
        api.getApiKeyInfo().catch(() => null),
        api.getGenerationQueue().catch(() => null),
        api.checkUpdate(false).catch(() => null),
      ]);
      if (keyInfo) {
        setKeyDisplay(keyInfo.api_key || keyInfo.key || keyInfo.masked || '');
        if (keyInfo.base_url) {
          setBaseUrl(keyInfo.base_url);
        }
      }
      if (q && typeof q.queue_timeout === 'number') {
        setQueueTimeoutInput(String(q.queue_timeout));
      } else if (typeof status?.generation_queue?.queue_timeout === 'number') {
        setQueueTimeoutInput(String(status.generation_queue.queue_timeout));
      }
      if (upd) setUpdateInfo(upd);
    } catch {
      // handled globally
    }
  }, [status?.generation_queue?.queue_timeout]);

  useEffect(() => {
    loadAll();
  }, [loadAll]);

  const effectiveBaseUrl = baseUrl || status?.base_url || `${window.location.origin}/v1`;

  const handleCopyBaseUrl = async () => {
    try {
      await navigator.clipboard.writeText(effectiveBaseUrl);
      setCopiedBaseUrl(true);
      window.setTimeout(() => setCopiedBaseUrl(false), 1800);
    } catch {
      // ignore
    }
  };

  const handleCopyKey = async () => {
    if (!keyDisplay) return;
    try {
      await navigator.clipboard.writeText(keyDisplay);
      setCopiedKey(true);
      window.setTimeout(() => setCopiedKey(false), 1800);
    } catch {
      // ignore
    }
  };

  const handleRotateKey = async () => {
    if (!window.confirm('Rotate the server API key? Existing clients will need the new key.')) return;
    setRotating(true);
    try {
      const res = await api.rotateApiKey();
      const nextKey = res.api_key || res.key || '';
      if (nextKey) {
        setKeyDisplay(nextKey);
        setApiKey(nextKey);
      }
      notify('API key rotated and saved in this browser.', 'success');
      await refreshStatus();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to rotate API key', 'error');
    } finally {
      setRotating(false);
    }
  };

  const handleSaveQueue = async () => {
    const parsed = Number.parseInt(queueTimeoutInput.trim(), 10);
    if (Number.isNaN(parsed) || parsed < 0 || parsed > 86400) {
      notify('Queue timeout must be an integer between 0 and 86400 seconds.', 'error');
      return;
    }
    setSavingQueue(true);
    try {
      const updated = await api.saveGenerationQueue(parsed);
      setQueueTimeoutInput(String(updated.queue_timeout ?? parsed));
      notify(
        parsed === 0
          ? 'Generation queue timeout set to unlimited (0s).'
          : `Generation queue timeout saved (${updated.queue_timeout ?? parsed}s).`,
        'success',
      );
      await refreshStatus();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to update queue settings', 'error');
    } finally {
      setSavingQueue(false);
    }
  };

  const handleCheckUpdate = async () => {
    setCheckingUpdate(true);
    try {
      const upd = await api.checkUpdate(true);
      setUpdateInfo(upd);
      if (upd.check_error) {
        notify(`Update check error: ${upd.check_error}`, 'error');
      } else if (upd.has_update) {
        const target = upd.remote_version || upd.remote_sha?.slice(0, 7) || 'new release';
        notify(`Update available: ${target}`, 'info');
      } else {
        notify('Running the latest version.', 'success');
      }
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Update check failed', 'error');
    } finally {
      setCheckingUpdate(false);
    }
  };

  const waitForRestartAndReload = async () => {
    setRestartMsg('Service is restarting… waiting for /healthz');
    await new Promise((r) => window.setTimeout(r, 2500));
    for (let attempt = 1; attempt <= 20; attempt += 1) {
      try {
        const res = await fetch(`/healthz?t=${Date.now()}`, { cache: 'no-store' });
        if (res.ok) {
          setRestartMsg('Service is back online. Reloading…');
          window.location.reload();
          return;
        }
      } catch {
        // still restarting
      }
      setRestartMsg(`Waiting for service to come back… (${attempt}/20)`);
      await new Promise((r) => window.setTimeout(r, 1000));
    }
    setRestartMsg('Restart is taking longer than expected. Refresh the page manually in a moment.');
  };

  const handleUpgrade = async () => {
    if (!window.confirm('Trigger service upgrade and restart now?')) return;
    setUpgrading(true);
    setRestartMsg('');
    try {
      const res = await api.upgradeNow(true);
      notify(res.message || 'Upgrade triggered. Restarting service…', 'success');
      await waitForRestartAndReload();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Upgrade failed', 'error');
    } finally {
      setUpgrading(false);
    }
  };

  const themeOptions: { value: ColorMode; label: string; icon: typeof Sun }[] = [
    { value: 'light', label: 'Light', icon: Sun },
    { value: 'dark', label: 'Dark', icon: Moon },
    { value: 'system', label: 'System', icon: Monitor },
  ];

  const localVersion = updateInfo?.local_version || status?.version || updateInfo?.current_version || '—';
  const remoteVersion = updateInfo?.remote_version || updateInfo?.latest_version || '';
  const highlights =
    (updateInfo?.highlights_en && updateInfo.highlights_en.length > 0
      ? updateInfo.highlights_en
      : updateInfo?.highlights) ?? [];
  const recentCommits = updateInfo?.recent_commits ?? [];

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Settings</h1>
          <p className="m2a-page-subtitle">
            Manage API endpoint, credentials, generation queue timeout, theme appearance, and service updates.
          </p>
        </div>
      </div>

      <div className="m2a-section-list">
        <div className="m2a-settings-row">
          <div>
            <div className="m2a-panel-title">Appearance</div>
            <p className="m2a-muted" style={{ margin: '4px 0 0' }}>
              Switch between Light, Dark, or your operating system preference.
            </p>
          </div>
          <div className="m2a-settings-control">
            <div className="m2a-settings-segmented">
              {themeOptions.map((opt) => {
                const Icon = opt.icon;
                return (
                  <Button
                    key={opt.value}
                    label={opt.label}
                    variant={mode === opt.value ? 'primary' : 'secondary'}
                    size="sm"
                    icon={<Icon size={14} />}
                    onClick={() => setMode(opt.value)}
                  />
                );
              })}
            </div>
          </div>
        </div>

        <div className="m2a-settings-row">
          <div>
            <div className="m2a-panel-title">API Base URL</div>
            <p className="m2a-muted" style={{ margin: '4px 0 0' }}>
              OpenAI &amp; Anthropic-compatible endpoint URL for external clients and browser extensions.
            </p>
          </div>
          <div className="m2a-settings-control">
            <div className="m2a-settings-inline">
              <div className="m2a-settings-inline-field">
                <TextInput
                  label="API Base URL"
                  isLabelHidden
                  value={effectiveBaseUrl}
                  isReadOnly
                />
              </div>
              <Button
                label={copiedBaseUrl ? 'Copied' : 'Copy'}
                variant="secondary"
                size="sm"
                icon={copiedBaseUrl ? <Check size={13} /> : <Copy size={13} />}
                onClick={handleCopyBaseUrl}
              />
            </div>
          </div>
        </div>

        <div className="m2a-settings-row">
          <div>
            <div className="m2a-panel-title">Admin API Key</div>
            <p className="m2a-muted" style={{ margin: '4px 0 0' }}>
              Used to authenticate both OpenAI/Anthropic endpoints and admin API requests.
            </p>
          </div>
          <div className="m2a-settings-control">
            <TextInput
              label="Current API Key"
              isLabelHidden
              type={showKey ? 'text' : 'password'}
              value={keyDisplay}
              isReadOnly
              placeholder="Not loaded"
            />
            <div className="m2a-row">
              <Button
                label={showKey ? 'Hide' : 'Show'}
                variant="secondary"
                size="sm"
                icon={showKey ? <EyeOff size={13} /> : <Eye size={13} />}
                isDisabled={!keyDisplay}
                onClick={() => setShowKey((v) => !v)}
              />
              <Button
                label={copiedKey ? 'Copied' : 'Copy Key'}
                variant="secondary"
                size="sm"
                icon={copiedKey ? <Check size={13} /> : <Copy size={13} />}
                isDisabled={!keyDisplay}
                onClick={handleCopyKey}
              />
              <Button
                label="Rotate Key"
                variant="destructive"
                size="sm"
                icon={<RotateCw size={13} />}
                isLoading={rotating}
                onClick={handleRotateKey}
              />
            </div>
          </div>
        </div>

        <div className="m2a-settings-row">
          <div>
            <div className="m2a-panel-title">Generation Queue Timeout</div>
            <p className="m2a-muted" style={{ margin: '4px 0 0' }}>
              Maximum seconds a queued image/video task waits for an available browser slot (0 = unlimited, max 86400s).
            </p>
            {(status?.config?.image_timeout || status?.config?.video_timeout) && (
              <p className="m2a-muted" style={{ margin: '6px 0 0', fontSize: 12 }}>
                Execution budget: Image {status?.config?.image_timeout ?? '—'}s · Video {status?.config?.video_timeout ?? '—'}s
              </p>
            )}
          </div>
          <div className="m2a-settings-control">
            <div className="m2a-settings-inline">
              <div className="m2a-settings-inline-field">
                <TextInput
                  label="Queue Timeout (seconds)"
                  isLabelHidden
                  value={queueTimeoutInput}
                  onChange={(v) => setQueueTimeoutInput(v)}
                  placeholder="0 (unlimited)"
                />
              </div>
              <Button
                label="Save"
                variant="primary"
                size="sm"
                isLoading={savingQueue}
                onClick={handleSaveQueue}
              />
            </div>
            <span className="m2a-muted" style={{ fontSize: 12 }}>
              In seconds (0 = unlimited, max 86400).
            </span>
          </div>
        </div>

        <div className="m2a-settings-row">
          <div>
            <div className="m2a-panel-title">Runtime &amp; Updates</div>
            <p className="m2a-muted" style={{ margin: '4px 0 0' }}>
              Current service version, browser runtime status, and upstream release checks.
            </p>
          </div>
          <div className="m2a-settings-control">
            <div className="m2a-row" style={{ justifyContent: 'space-between' }}>
              <span className="m2a-muted">Local Version</span>
              <span className="m2a-mono">
                {localVersion}
                {updateInfo?.local_sha ? ` (${updateInfo.local_sha.slice(0, 7)})` : ''}
              </span>
            </div>
            <div className="m2a-row" style={{ justifyContent: 'space-between' }}>
              <span className="m2a-muted">Browser</span>
              <StatusDot
                variant={status?.browser_ready || status?.browser_running ? 'success' : 'neutral'}
                label={status?.browser_ready || status?.browser_running ? 'Running' : 'Idle'}
              />
            </div>
            {(remoteVersion || updateInfo?.remote_sha) && (
              <div className="m2a-row" style={{ justifyContent: 'space-between' }}>
                <span className="m2a-muted">Remote ({updateInfo?.repo_ref || 'main'})</span>
                <span className="m2a-mono">
                  {remoteVersion || '—'}
                  {updateInfo?.remote_sha ? ` (${updateInfo.remote_sha.slice(0, 7)})` : ''}
                </span>
              </div>
            )}
            {updateInfo && !updateInfo.check_error && (
              <div className="m2a-row" style={{ justifyContent: 'space-between' }}>
                <span className="m2a-muted">Status</span>
                <StatusDot
                  variant={updateInfo.has_update ? 'warning' : 'success'}
                  label={updateInfo.has_update ? 'Update available' : updateInfo.up_to_date ? 'Up to date' : 'Checked'}
                />
              </div>
            )}
            {updateInfo?.check_error && (
              <div className="m2a-tag m2a-tag-error" style={{ alignSelf: 'flex-start' }}>
                {updateInfo.check_error}
              </div>
            )}
            {restartMsg && (
              <div className="m2a-muted" style={{ fontSize: 12.5 }}>
                {restartMsg}
              </div>
            )}

            <div className="m2a-row" style={{ marginTop: 2 }}>
              <Button
                label="Check Updates"
                variant="secondary"
                size="sm"
                icon={<RefreshCw size={13} />}
                isLoading={checkingUpdate}
                onClick={handleCheckUpdate}
              />
              {updateInfo?.has_update && !updateInfo.managed_deployment && (
                <Button
                  label="Upgrade Now"
                  variant="primary"
                  size="sm"
                  icon={<Download size={13} />}
                  isLoading={upgrading}
                  onClick={handleUpgrade}
                />
              )}
              {updateInfo?.repo_url && (
                <a
                  href={updateInfo.repo_url}
                  target="_blank"
                  rel="noreferrer"
                  className="m2a-row"
                  style={{ gap: 4, fontSize: 12.5, color: 'var(--color-text-secondary)', textDecoration: 'none', marginLeft: 'auto' }}
                >
                  GitHub <ExternalLink size={12} />
                </a>
              )}
            </div>

            {highlights.length > 0 && (
              <div className="m2a-stack" style={{ gap: 4, paddingTop: 6, borderTop: '1px solid var(--color-border)' }}>
                <span style={{ fontSize: 12, fontWeight: 600 }}>Release Highlights</span>
                <ul style={{ margin: 0, paddingLeft: 18, fontSize: 12.5, color: 'var(--color-text-secondary)' }}>
                  {highlights.map((h, i) => (
                    <li key={i}>{h}</li>
                  ))}
                </ul>
              </div>
            )}

            {recentCommits.length > 0 && (
              <div className="m2a-stack" style={{ gap: 4, paddingTop: 6, borderTop: '1px solid var(--color-border)' }}>
                <span style={{ fontSize: 12, fontWeight: 600 }}>Recent Commits</span>
                <div className="m2a-stack" style={{ gap: 4 }}>
                  {recentCommits.slice(0, 5).map((c) => (
                    <div key={c.sha} className="m2a-row" style={{ gap: 8, fontSize: 12, alignItems: 'baseline' }}>
                      {c.url ? (
                        <a
                          href={c.url}
                          target="_blank"
                          rel="noreferrer"
                          className="m2a-mono"
                          style={{ color: 'var(--color-text-primary)', textDecoration: 'none', flexShrink: 0 }}
                        >
                          {c.sha.slice(0, 7)}
                        </a>
                      ) : (
                        <span className="m2a-mono" style={{ flexShrink: 0 }}>
                          {c.sha.slice(0, 7)}
                        </span>
                      )}
                      <span
                        className="m2a-muted"
                        style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                        title={c.message}
                      >
                        {c.message}
                      </span>
                    </div>
                  ))}
                </div>
              </div>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
