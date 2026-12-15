import React, { useState } from 'react';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { TextInput } from '@astryxdesign/core/TextInput';
import { TextArea } from '@astryxdesign/core/TextArea';
import { Button } from '@astryxdesign/core/Button';
import { api, type AddAccountPayload } from '../../lib/api';
import { useToast } from '../Toast';

interface AddAccountDialogProps {
  isOpen: boolean;
  onOpenChange: (open: boolean) => void;
  onSuccess: () => void;
}

export function buildAddAccountPayload(rawInput: string, label: string, proxyServer: string): AddAccountPayload {
  const raw = rawInput.trim();
  const payload: AddAccountPayload = {};

  if (proxyServer.trim()) {
    payload.proxy = { server: proxyServer.trim() };
  }

  if (raw.startsWith('{')) {
    try {
      const parsed = JSON.parse(raw) as unknown;
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        payload.label = label.trim() || undefined;
        payload.cookies = parsed as Record<string, string>;
        return payload;
      }
    } catch {
      // fall through to line/header handling
    }
  }

  const lines = raw
    .split('\n')
    .map((s) => s.trim())
    .filter(Boolean);

  if (lines.length > 1) {
    payload.batch = raw;
  } else {
    payload.label = label.trim() || undefined;
    payload.cookie_header = raw;
  }

  return payload;
}

export function AddAccountDialog({ isOpen, onOpenChange, onSuccess }: AddAccountDialogProps) {
  const { notify } = useToast();
  const [label, setLabel] = useState('');
  const [cookies, setCookies] = useState('');
  const [proxy, setProxy] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');

  const reset = () => {
    setLabel('');
    setCookies('');
    setProxy('');
    setError('');
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!cookies.trim()) {
      setError('Cookie header string, JSON object, or batch lines are required.');
      return;
    }
    setSubmitting(true);
    setError('');
    try {
      const payload = buildAddAccountPayload(cookies, label, proxy);
      const res = await api.addAccount(payload);
      if (res.warning) {
        notify(res.warning, 'info');
      } else {
        const count = res.count ?? res.added?.length ?? 1;
        notify(`Imported ${count} account${count === 1 ? '' : 's'} into the pool.`, 'success');
      }
      reset();
      onOpenChange(false);
      onSuccess();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to add account');
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Dialog isOpen={isOpen} onOpenChange={onOpenChange} width={540} purpose="form" padding={4}>
      <DialogHeader
        title="Add Account"
        subtitle="Paste a Muse.ai cookie string, JSON object, or multiple lines (label | cookie) for batch import."
        onOpenChange={onOpenChange}
        hasDivider
      />
      <form onSubmit={handleSubmit} className="m2a-stack" style={{ marginTop: 14 }}>
        <TextInput
          label="Account Label (single import)"
          value={label}
          onChange={(v) => setLabel(v)}
          placeholder="e.g. muse-main"
        />
        <TextArea
          label="Cookies (hatch_sess required; supports batch)"
          value={cookies}
          onChange={(v) => setCookies(v)}
          rows={5}
          placeholder={'hatch_sess=...; hatch_vml=...\nOr batch (one per line):\nacc-01 | hatch_sess=...; hatch_vml=...\nacc-02 | hatch_sess=...'}
        />
        <TextInput
          label="Proxy URL (optional, single import)"
          value={proxy}
          onChange={(v) => setProxy(v)}
          placeholder="http://user:pass@host:port or socks5://host:port"
        />
        {error && <div className="m2a-error-text">{error}</div>}
        <div className="m2a-row" style={{ justifyContent: 'flex-end', marginTop: 4 }}>
          <Button label="Cancel" variant="ghost" size="sm" type="button" onClick={() => onOpenChange(false)} />
          <Button label="Import Account" variant="primary" size="sm" type="submit" isLoading={submitting} />
        </div>
      </form>
    </Dialog>
  );
}
