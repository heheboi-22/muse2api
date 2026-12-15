import React, { useEffect, useState } from 'react';
import { useOutletContext } from 'react-router-dom';
import { Button } from '@astryxdesign/core/Button';
import { TextInput } from '@astryxdesign/core/TextInput';
import { TextArea } from '@astryxdesign/core/TextArea';
import { Download, ExternalLink, Copy, Check } from 'lucide-react';
import { api } from '../lib/api';
import { useAuth } from '../lib/auth';
import type { ShellOutletContext } from '../components/AppShell';
import { CodeBlock } from '../components/CodeBlock';
import { useToast } from '../components/Toast';
import { buildAddAccountPayload } from '../components/drawers/AddAccountDialog';

export function CookieHelperPage() {
  const { status, refreshStatus } = useOutletContext<ShellOutletContext>();
  const { apiKey } = useAuth();
  const { notify } = useToast();

  const [files, setFiles] = useState<string[]>([]);
  const [serverKey, setServerKey] = useState('');
  const [serverBase, setServerBase] = useState('');
  const [copiedField, setCopiedField] = useState<'base' | 'key' | null>(null);

  const [manualLabel, setManualLabel] = useState('');
  const [manualCookie, setManualCookie] = useState('');
  const [importing, setImporting] = useState(false);

  useEffect(() => {
    api
      .getExtensionFiles()
      .then((res) => setFiles(res.files ?? []))
      .catch(() => setFiles([]));
    api
      .getApiKeyInfo()
      .then((res) => {
        setServerKey(res.api_key || res.key || '');
        if (res.base_url) setServerBase(res.base_url);
      })
      .catch(() => {});
  }, [apiKey]);

  const effectiveRoot = (
    serverBase ||
    status?.config?.public_base ||
    status?.public_base ||
    status?.base_url ||
    window.location.origin
  )
    .replace(/\/v1\/?$/i, '')
    .replace(/\/+$/, '');

  const effectiveKey = serverKey || apiKey || 'YOUR_API_KEY';
  const cliCmd = `python get_muse_cookie.py --base ${effectiveRoot} --key ${effectiveKey} --label muse-01`;

  const copyValue = async (field: 'base' | 'key', value: string) => {
    if (!value) return;
    try {
      await navigator.clipboard.writeText(value);
      setCopiedField(field);
      notify('Copied to clipboard.', 'success');
      window.setTimeout(() => setCopiedField(null), 1600);
    } catch {
      notify('Failed to copy to clipboard.', 'error');
    }
  };

  const handleManualImport = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!manualCookie.trim()) {
      notify('Paste a cookie string or batch lines first.', 'error');
      return;
    }
    setImporting(true);
    try {
      const payload = buildAddAccountPayload(manualCookie, manualLabel, '');
      const res = await api.addAccount(payload);
      if (res.warning) {
        notify(res.warning, 'info');
      } else {
        const count = res.count ?? res.added?.length ?? 1;
        notify(`Imported ${count} account${count === 1 ? '' : 's'}.`, 'success');
      }
      setManualCookie('');
      setManualLabel('');
      await refreshStatus();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Import failed', 'error');
    } finally {
      setImporting(false);
    }
  };

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Cookie Helper</h1>
          <p className="m2a-page-subtitle">
            Import authenticated Muse.ai cookies via Chrome extension, DevTools Network header, or local Python script.
          </p>
        </div>
        <div className="m2a-actions">
          <a href="/admin/extension" download style={{ textDecoration: 'none' }}>
            <Button label="Download Extension (.zip)" variant="primary" size="sm" icon={<Download size={14} />} />
          </a>
          <a href="/admin/cookie-helper?download=1" download style={{ textDecoration: 'none' }}>
            <Button label="Download get_muse_cookie.py" variant="secondary" size="sm" icon={<Download size={14} />} />
          </a>
          <a href="/admin/cookie-helper" target="_blank" rel="noreferrer" style={{ textDecoration: 'none' }}>
            <Button label="View Script" variant="ghost" size="sm" icon={<ExternalLink size={14} />} />
          </a>
        </div>
      </div>

      <div className="m2a-section-list">
        <div className="m2a-section-row" style={{ flexDirection: 'column', gap: 12 }}>
          <div className="m2a-stack" style={{ gap: 6 }}>
            <div className="m2a-panel-title">1. Chrome Extension (Recommended — Captures HttpOnly Cookies)</div>
            <p className="m2a-muted" style={{ margin: 0, lineHeight: 1.6 }}>
              Muse.ai login cookies (<span className="m2a-mono">hatch_sess</span>) are <span className="m2a-mono">httpOnly</span> and invisible to{' '}
              <span className="m2a-mono">document.cookie</span>. Unzip <span className="m2a-mono">muse2api-extension.zip</span>, open{' '}
              <span className="m2a-mono">chrome://extensions</span>, enable <strong>Developer mode</strong>, click <strong>Load unpacked</strong>,
              sign in at <span className="m2a-mono">https://muse.ai/</span>, then fill these values in the extension popup:
            </p>
            {files.length > 0 && (
              <div className="m2a-muted" style={{ fontSize: 12 }}>
                Bundled files ({files.length}): <span className="m2a-mono">{files.join(', ')}</span>
              </div>
            )}
          </div>
          <div className="m2a-grid-2" style={{ width: '100%' }}>
            <div className="m2a-row" style={{ alignItems: 'flex-end', flexWrap: 'nowrap' }}>
              <div style={{ flex: 1, minWidth: 0 }}>
                <TextInput label="BASE URL (for extension)" value={effectiveRoot} isReadOnly />
              </div>
              <Button
                label={copiedField === 'base' ? 'Copied' : 'Copy'}
                variant="secondary"
                size="sm"
                icon={copiedField === 'base' ? <Check size={13} /> : <Copy size={13} />}
                onClick={() => copyValue('base', effectiveRoot)}
              />
            </div>
            <div className="m2a-row" style={{ alignItems: 'flex-end', flexWrap: 'nowrap' }}>
              <div style={{ flex: 1, minWidth: 0 }}>
                <TextInput
                  label="API Key (for extension)"
                  type="password"
                  value={serverKey || apiKey}
                  isReadOnly
                  placeholder="Set API Key first"
                />
              </div>
              <Button
                label={copiedField === 'key' ? 'Copied' : 'Copy'}
                variant="secondary"
                size="sm"
                icon={copiedField === 'key' ? <Check size={13} /> : <Copy size={13} />}
                isDisabled={!(serverKey || apiKey)}
                onClick={() => copyValue('key', serverKey || apiKey)}
              />
            </div>
          </div>
        </div>

        <div className="m2a-section-row" style={{ flexDirection: 'column', gap: 12 }}>
          <div className="m2a-stack" style={{ gap: 6 }}>
            <div className="m2a-panel-title">2. Manual Copy (DevTools Network → Request Headers) & Direct Import</div>
            <p className="m2a-muted" style={{ margin: 0, lineHeight: 1.6 }}>
              Sign in to <span className="m2a-mono">https://muse.ai/</span>, press <span className="m2a-mono">F12</span> → <strong>Network</strong> →
              refresh (<span className="m2a-mono">F5</span>) → click any <span className="m2a-mono">muse.ai</span> request →{' '}
              <strong>Headers → Request Headers</strong> → copy the full <span className="m2a-mono">cookie:</span> value (not <span className="m2a-mono">set-cookie</span> from Response Headers),
              and paste it below (supports single or multi-line <span className="m2a-mono">label | cookie</span> batch):
            </p>
          </div>
          <form onSubmit={handleManualImport} className="m2a-stack" style={{ width: '100%' }}>
            <TextInput
              label="Account Label (single import)"
              value={manualLabel}
              onChange={(v) => setManualLabel(v)}
              placeholder="e.g. acc-01"
            />
            <TextArea
              label="Cookie Header String or Batch Lines"
              value={manualCookie}
              onChange={(v) => setManualCookie(v)}
              rows={3}
              placeholder={'hatch_sess=...; hatch_vml=...\nOr batch:\nacc-01 | hatch_sess=...; hatch_vml=...'}
            />
            <div className="m2a-row" style={{ justifyContent: 'flex-end' }}>
              <Button
                label="Import Account"
                variant="primary"
                size="sm"
                type="submit"
                isLoading={importing}
                isDisabled={!manualCookie.trim()}
              />
            </div>
          </form>
        </div>

        <div className="m2a-section-row" style={{ flexDirection: 'column', gap: 10 }}>
          <div>
            <div className="m2a-panel-title">3. Local Python Script (Zero Dependencies)</div>
            <p className="m2a-muted" style={{ margin: '4px 0 0', lineHeight: 1.6 }}>
              Uses Python standard library only. Opens a clean browser window to sign in to <span className="m2a-mono">muse.ai</span>,
              captures cookies, uploads them automatically, and closes the window.
            </p>
          </div>
          <div style={{ width: '100%' }}>
            <CodeBlock label="bash" code={cliCmd} />
          </div>
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <h2 className="m2a-panel-title">Cookie Lifetime Reference</h2>
          <span className="m2a-muted">Observed Muse.ai cookie roles</span>
        </div>
        <div className="m2a-table-wrap">
          <table className="m2a-table">
            <thead>
              <tr>
                <th>Cookie</th>
                <th>HttpOnly</th>
                <th>Typical Lifetime</th>
                <th>Role</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td className="m2a-mono">hatch_sess</td>
                <td>Yes</td>
                <td>~30 days</td>
                <td>Primary login session (required for import)</td>
              </tr>
              <tr>
                <td className="m2a-mono">hatch_vml</td>
                <td>Yes</td>
                <td>~2 days</td>
                <td>Optional workspace lease token (auto-renewed; not required for import)</td>
              </tr>
              <tr>
                <td className="m2a-mono">hatch_gw</td>
                <td>Yes</td>
                <td>~1 year</td>
                <td>Optional gateway routing cache</td>
              </tr>
              <tr>
                <td className="m2a-mono">hatch_native_auth_device</td>
                <td>Yes</td>
                <td>~30 days</td>
                <td>Optional device identifier</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
}
