import React, { useCallback, useEffect, useState } from 'react';
import { NavLink, Outlet, useNavigate } from 'react-router-dom';
import { Button } from '@astryxdesign/core/Button';
import { StatusDot } from '@astryxdesign/core/StatusDot';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { TextInput } from '@astryxdesign/core/TextInput';
import { Banner } from '@astryxdesign/core/Banner';
import {
  Users,
  Webhook,
  Cookie,
  ListChecks,
  Images,
  Terminal,
  BookOpen,
  Settings,
  KeyRound,
  Sun,
  Moon,
  Monitor,
  Menu,
  X,
  RefreshCw,
} from 'lucide-react';
import { api, ApiError } from '../lib/api';
import { useAuth } from '../lib/auth';
import { useColorMode, type ColorMode } from '../lib/theme';
import type { AdminStatus, UpdateStatus } from '../lib/types';

const DISMISSED_SHA_KEY = 'muse2api_dismissed_sha';

export interface ShellOutletContext {
  status: AdminStatus | null;
  refreshStatus: () => Promise<void>;
  autoRefresh: boolean;
}

const NAV_GROUPS = [
  {
    label: 'Operations',
    items: [
      { to: '/accounts', label: 'Accounts', icon: Users },
      { to: '/webhooks', label: 'Webhooks', icon: Webhook },
      { to: '/tasks', label: 'Tasks', icon: ListChecks },
      { to: '/media', label: 'Media', icon: Images },
    ],
  },
  {
    label: 'Tools',
    items: [
      { to: '/playground', label: 'Playground', icon: Terminal },
      { to: '/cookie-helper', label: 'Cookie Helper', icon: Cookie },
      { to: '/docs', label: 'API Docs', icon: BookOpen },
    ],
  },
  {
    label: 'System',
    items: [{ to: '/settings', label: 'Settings', icon: Settings }],
  },
];

const THEME_OPTIONS: { value: ColorMode; label: string; icon: React.ComponentType<{ size?: number }> }[] = [
  { value: 'light', label: 'Light mode', icon: Sun },
  { value: 'dark', label: 'Dark mode', icon: Moon },
  { value: 'system', label: 'System theme', icon: Monitor },
];

export function AppShell() {
  const navigate = useNavigate();
  const { apiKey, setApiKey, authPromptOpen, setAuthPromptOpen, authError, setAuthError } = useAuth();
  const { mode, setMode } = useColorMode();

  const [status, setStatus] = useState<AdminStatus | null>(null);
  const [statusLoading, setStatusLoading] = useState(false);
  const [autoRefresh, setAutoRefresh] = useState(true);
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);
  const [keyDraft, setKeyDraft] = useState(apiKey);
  const [unauthorized, setUnauthorized] = useState(false);

  const [updateInfo, setUpdateInfo] = useState<UpdateStatus | null>(null);
  const [dismissedSha, setDismissedSha] = useState<string>(() => {
    try {
      return localStorage.getItem(DISMISSED_SHA_KEY) || '';
    } catch {
      return '';
    }
  });

  const refreshStatus = useCallback(async () => {
    setStatusLoading(true);
    try {
      const data = await api.getStatus();
      setStatus(data);
      setUnauthorized(false);
      setAuthError('');
    } catch (err) {
      if (err instanceof ApiError && (err.status === 401 || err.status === 403)) {
        setUnauthorized(true);
        setAuthError(err.detail || 'Authentication required. Enter your Admin API Key.');
      }
    } finally {
      setStatusLoading(false);
    }
  }, [setAuthError]);

  const checkUpdates = useCallback(async () => {
    try {
      const upd = await api.checkUpdate(false);
      setUpdateInfo(upd);
    } catch {
      // non-fatal
    }
  }, []);

  useEffect(() => {
    refreshStatus();
    checkUpdates();
  }, [refreshStatus, checkUpdates, apiKey]);

  useEffect(() => {
    if (!autoRefresh) return;
    const statusId = window.setInterval(() => {
      refreshStatus();
    }, 10000);
    const updateId = window.setInterval(() => {
      checkUpdates();
    }, 60000);
    return () => {
      window.clearInterval(statusId);
      window.clearInterval(updateId);
    };
  }, [autoRefresh, refreshStatus, checkUpdates]);

  const openKeyDialog = () => {
    setKeyDraft(apiKey);
    setAuthPromptOpen(true);
  };

  const handleSaveKey = (e?: React.FormEvent) => {
    if (e) e.preventDefault();
    setApiKey(keyDraft);
    setAuthPromptOpen(false);
  };

  const handleDismissUpdate = () => {
    const sha = updateInfo?.remote_sha || updateInfo?.remote_version || '';
    if (!sha) return;
    setDismissedSha(sha);
    try {
      localStorage.setItem(DISMISSED_SHA_KEY, sha);
    } catch {
      // ignore storage errors
    }
  };

  const accountsOk = status?.stats?.healthy ?? status?.accounts_ok ?? 0;
  const accountsTotal = status?.stats?.total ?? status?.accounts_total ?? 0;
  const browserOk = Boolean(status?.browser_running ?? status?.browser_ready);
  const publicBase = status?.config?.public_base || status?.public_base || status?.base_url?.replace(/\/v1\/?$/, '') || '';
  const serviceOnline = Boolean(status && !unauthorized);

  const updateTag = updateInfo?.remote_sha || updateInfo?.remote_version || '';
  const showUpdateBanner = Boolean(
    serviceOnline && updateInfo?.has_update && updateTag && updateTag !== dismissedSha,
  );

  return (
    <div className="m2a-shell">
      <div
        className={`m2a-sidebar-backdrop ${mobileMenuOpen ? 'open' : ''}`}
        onClick={() => setMobileMenuOpen(false)}
      />

      <aside className={`m2a-sidebar ${mobileMenuOpen ? 'open' : ''}`}>
        <div className="m2a-brand">
          <NavLink to="/accounts" className="m2a-brand-title" onClick={() => setMobileMenuOpen(false)}>
            <span className="m2a-brand-mark" />
            <span>Muse2API</span>
          </NavLink>
          <span className="m2a-mobile-menu-btn">
            <Button
              label="Close navigation"
              variant="ghost"
              size="sm"
              isIconOnly
              icon={<X size={16} />}
              onClick={() => setMobileMenuOpen(false)}
            />
          </span>
        </div>

        <nav className="m2a-nav" aria-label="Primary navigation">
          {NAV_GROUPS.map((group) => (
            <div key={group.label} className="m2a-nav-group">
              <div className="m2a-nav-label">{group.label}</div>
              {group.items.map((item) => {
                const Icon = item.icon;
                return (
                  <NavLink
                    key={item.to}
                    to={item.to}
                    onClick={() => setMobileMenuOpen(false)}
                    className={({ isActive }) => `m2a-nav-item${isActive ? ' active' : ''}`}
                  >
                    <Icon size={16} />
                    <span>{item.label}</span>
                  </NavLink>
                );
              })}
            </div>
          ))}
        </nav>

        <div className="m2a-sidebar-footer">
          <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
            <span>Service</span>
            <span className="m2a-mono">{status?.version ? `v${status.version}` : '—'}</span>
          </div>
          {publicBase && (
            <div className="m2a-mono" style={{ fontSize: 11, opacity: 0.8, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
              {publicBase.replace(/^https?:\/\//, '')}
            </div>
          )}
        </div>
      </aside>

      <div className="m2a-main-col">
        <header className="m2a-topbar">
          <div className="m2a-topbar-left">
            <span className="m2a-mobile-menu-btn">
              <Button
                label="Open navigation"
                variant="ghost"
                size="sm"
                isIconOnly
                icon={<Menu size={16} />}
                onClick={() => setMobileMenuOpen(true)}
              />
            </span>

            <div className="m2a-health-strip">
              <span className="m2a-health-item">
                <StatusDot
                  variant={serviceOnline ? 'success' : unauthorized ? 'warning' : 'neutral'}
                  label={serviceOnline ? 'Service online' : unauthorized ? 'Auth needed' : 'Connecting'}
                />
              </span>
              <span className="m2a-health-item">
                <StatusDot
                  variant={accountsOk > 0 ? 'success' : accountsTotal > 0 ? 'warning' : 'neutral'}
                  label={`Pool ${accountsOk}/${accountsTotal}`}
                />
              </span>
              <span className="m2a-health-item">
                <StatusDot
                  variant={browserOk ? 'success' : 'neutral'}
                  label={browserOk ? 'Browser ready' : 'Browser idle'}
                />
              </span>
            </div>
          </div>

          <div className="m2a-topbar-right">
            <Button
              label={autoRefresh ? 'Auto: 10s' : 'Auto: Off'}
              variant={autoRefresh ? 'secondary' : 'ghost'}
              size="sm"
              icon={<RefreshCw size={13} />}
              isLoading={statusLoading}
              onClick={() => setAutoRefresh((v) => !v)}
            />

            <Button
              label={apiKey ? 'API Key' : 'Set API Key'}
              variant={unauthorized || !apiKey ? 'primary' : 'secondary'}
              size="sm"
              icon={<KeyRound size={13} />}
              onClick={openKeyDialog}
            />

            <div className="m2a-theme-switch" role="group" aria-label="Color theme">
              {THEME_OPTIONS.map((opt) => {
                const Icon = opt.icon;
                const active = mode === opt.value;
                return (
                  <button
                    key={opt.value}
                    type="button"
                    className={`m2a-theme-btn${active ? ' active' : ''}`}
                    onClick={() => setMode(opt.value)}
                    title={opt.label}
                    aria-label={opt.label}
                    aria-pressed={active}
                  >
                    <Icon size={14} />
                  </button>
                );
              })}
            </div>
          </div>
        </header>

        <main className="m2a-content">
          {(unauthorized || authError) && (
            <Banner
              status="warning"
              title="Authentication required"
              description={authError || 'Provide a valid Admin API Key to manage accounts, webhooks, and tasks.'}
              endContent={
                <Button label="Enter API Key" variant="primary" size="sm" onClick={openKeyDialog} />
              }
            />
          )}

          {showUpdateBanner && (
            <Banner
              status="info"
              title={`Update available${updateInfo?.remote_version ? `: v${updateInfo.remote_version}` : ''}`}
              description={
                updateInfo?.remote_msg
                  ? `${updateInfo.remote_msg}${updateInfo.remote_sha ? ` (${updateInfo.remote_sha.slice(0, 7)})` : ''}`
                  : `New commit ${updateInfo?.remote_sha?.slice(0, 7) || ''} is available upstream.`
              }
              endContent={
                <div className="m2a-row" style={{ gap: 6 }}>
                  <Button
                    label="Review & Upgrade"
                    variant="primary"
                    size="sm"
                    onClick={() => navigate('/settings')}
                  />
                  <Button
                    label="Dismiss"
                    variant="ghost"
                    size="sm"
                    onClick={handleDismissUpdate}
                  />
                </div>
              }
            />
          )}

          <Outlet context={{ status, refreshStatus, autoRefresh } satisfies ShellOutletContext} />
        </main>
      </div>

      <Dialog isOpen={authPromptOpen} onOpenChange={setAuthPromptOpen} width={440} purpose="form" padding={4}>
        <DialogHeader
          title="Admin API Key"
          subtitle="Stored locally in your browser and sent via x-api-key and Bearer auth."
          onOpenChange={setAuthPromptOpen}
          hasDivider
        />
        <form onSubmit={handleSaveKey} className="m2a-stack" style={{ marginTop: 14 }}>
          <TextInput
            label="API Key"
            type="password"
            value={keyDraft}
            onChange={(val) => setKeyDraft(val)}
            placeholder="sk-..."
            onEnter={() => handleSaveKey()}
          />
          <div className="m2a-row" style={{ justifyContent: 'flex-end', marginTop: 4 }}>
            <Button
              label="Clear"
              variant="ghost"
              size="sm"
              type="button"
              onClick={() => {
                setKeyDraft('');
                setApiKey('');
                setAuthPromptOpen(false);
              }}
            />
            <Button label="Save Key" variant="primary" size="sm" type="submit" />
          </div>
        </form>
      </Dialog>
    </div>
  );
}
