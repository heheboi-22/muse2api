import React, { useEffect, useState } from 'react';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { TextInput } from '@astryxdesign/core/TextInput';
import { Button } from '@astryxdesign/core/Button';
import { api, type ProxyInputPayload } from '../../lib/api';
import type { Account } from '../../lib/types';
import { useToast } from '../Toast';

interface ProxyDialogProps {
  account: Account | null;
  onClose: () => void;
  onSuccess: () => void;
}

function statusWord(v: boolean | null | undefined): string {
  if (v === true) return 'Confirmed';
  if (v === false) return 'Failed';
  return 'Unconfirmed';
}

export function ProxyDialog({ account, onClose, onSuccess }: ProxyDialogProps) {
  const { notify } = useToast();
  const [server, setServer] = useState('');
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [testing, setTesting] = useState(false);
  const [saving, setSaving] = useState(false);
  const [testResult, setTestResult] = useState<{ ok: boolean; lines: string[] } | null>(null);

  useEffect(() => {
    if (!account) return;
    setServer(account.proxy?.server ?? '');
    setUsername(account.proxy?.username ?? '');
    setPassword('');
    setTestResult(null);
  }, [account]);

  const handleTest = async () => {
    if (!account) return;
    if (!server.trim()) {
      setTestResult({ ok: false, lines: ['Please enter a proxy URL first.'] });
      return;
    }
    setTesting(true);
    setTestResult(null);
    try {
      const proxyPayload: ProxyInputPayload = {
        server: server.trim(),
        username: username.trim(),
      };
      if (password) proxyPayload.password = password;
      const res = await api.testAccountProxy(account.id, proxyPayload);
      const lines: string[] = [`Proxy reachable: ${statusWord(res.proxy_reachable)}`];
      if (res.exit_ip) lines.push(`Exit IP: ${res.exit_ip}`);
      if ('session_ok' in res) lines.push(`Muse session: ${statusWord(res.session_ok)}`);
      if (res.workspace_status) lines.push(`Workspace status: ${res.workspace_status}`);
      if (res.message) lines.push(res.message);
      setTestResult({ ok: Boolean(res.ok), lines });
      onSuccess();
    } catch (err) {
      setTestResult({
        ok: false,
        lines: [err instanceof Error ? err.message : 'Proxy test failed'],
      });
    } finally {
      setTesting(false);
    }
  };

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!account) return;
    setSaving(true);
    try {
      const trimmedServer = server.trim();
      const proxyPayload = trimmedServer
        ? {
            server: trimmedServer,
            username: username.trim(),
            ...(password ? { password } : {}),
          }
        : null;
      await api.patchAccount(account.id, { proxy: proxyPayload });
      notify(trimmedServer ? 'Proxy saved. Takes effect on next request.' : 'Proxy removed; restored default network.', 'success');
      onClose();
      onSuccess();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to update proxy', 'error');
    } finally {
      setSaving(false);
    }
  };

  const handleClear = async () => {
    if (!account) return;
    setSaving(true);
    try {
      await api.patchAccount(account.id, { proxy: null });
      notify('Proxy removed; restored default network.', 'success');
      onClose();
      onSuccess();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to remove proxy', 'error');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog isOpen={Boolean(account)} onOpenChange={(open) => !open && onClose()} width={500} purpose="form" padding={4}>
      <DialogHeader
        title={`Proxy — ${account?.label || ''}`}
        subtitle="Browser, session tests, and keepalive share this proxy. Failures report errors without direct fallback."
        onOpenChange={(open) => !open && onClose()}
        hasDivider
      />
      <form onSubmit={handleSave} className="m2a-stack" style={{ marginTop: 14 }}>
        <TextInput
          label="Proxy URL (HTTP, SOCKS5, or SOCKS5h — inline user:pass supported)"
          value={server}
          onChange={(v) => setServer(v)}
          placeholder="socks5://user:password@proxy.example.com:1080"
        />
        <div className="m2a-form-grid-2">
          <TextInput
            label="Username (optional)"
            value={username}
            onChange={(v) => setUsername(v)}
            placeholder="username"
          />
          <TextInput
            label="Password (optional)"
            type="password"
            value={password}
            onChange={(v) => setPassword(v)}
            placeholder={account?.proxy?.has_password ? 'Saved (leave blank to keep)' : 'password'}
          />
        </div>

        {testResult && (
          <div
            style={{
              padding: '8px 12px',
              borderRadius: 6,
              border: '1px solid var(--color-border)',
              background: 'var(--color-background-muted)',
              fontSize: 12.5,
              whiteSpace: 'pre-line',
              lineHeight: 1.5,
              color: testResult.ok ? 'var(--color-text-primary)' : 'var(--color-error)',
            }}
          >
            {testResult.lines.join('\n')}
          </div>
        )}

        <div className="m2a-row" style={{ justifyContent: 'space-between', marginTop: 4 }}>
          <div className="m2a-row">
            <Button
              label="Test Proxy"
              variant="secondary"
              size="sm"
              type="button"
              isLoading={testing}
              isDisabled={!server.trim()}
              onClick={handleTest}
            />
            {account?.proxy?.server && (
              <Button
                label="Remove"
                variant="destructive"
                size="sm"
                type="button"
                isDisabled={saving}
                onClick={handleClear}
              />
            )}
          </div>
          <div className="m2a-row">
            <Button label="Cancel" variant="ghost" size="sm" type="button" onClick={onClose} />
            <Button label="Save" variant="primary" size="sm" type="submit" isLoading={saving} />
          </div>
        </div>
      </form>
    </Dialog>
  );
}
