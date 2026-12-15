import React, { useState } from 'react';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { TextArea } from '@astryxdesign/core/TextArea';
import { Button } from '@astryxdesign/core/Button';
import { api } from '../../lib/api';
import type { Account } from '../../lib/types';
import { useToast } from '../Toast';

interface CookiesDialogProps {
  account: Account | null;
  onClose: () => void;
  onSuccess: () => void;
}

export function CookiesDialog({ account, onClose, onSuccess }: CookiesDialogProps) {
  const { notify } = useToast();
  const [raw, setRaw] = useState('');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!account) return;
    const trimmed = raw.trim();
    if (!trimmed) {
      setError('Paste a cookie header string or JSON object.');
      return;
    }
    setSaving(true);
    setError('');
    try {
      let payload: { cookies?: Record<string, string>; cookie_header?: string } = {
        cookie_header: trimmed,
      };
      if (trimmed.startsWith('{')) {
        try {
          const parsed = JSON.parse(trimmed) as unknown;
          if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
            payload = { cookies: parsed as Record<string, string> };
          }
        } catch {
          // keep as cookie_header
        }
      }
      const res = await api.updateAccountCookies(account.id, payload);
      const count = res.cookie_count;
      notify(
        `Updated cookies for ${account.label}${typeof count === 'number' ? ` (${count} cookies)` : ''}.`,
        'success',
      );
      setRaw('');
      onClose();
      onSuccess();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to update cookies');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog isOpen={Boolean(account)} onOpenChange={(open) => !open && onClose()} width={520} purpose="form" padding={4}>
      <DialogHeader
        title={`Update Cookies — ${account?.label || ''}`}
        subtitle="Replace stored session cookies for this account without changing its ID, proxy, or webhook."
        onOpenChange={(open) => !open && onClose()}
        hasDivider
      />
      <form onSubmit={handleSubmit} className="m2a-stack" style={{ marginTop: 14 }}>
        <TextArea
          label="Fresh Cookies"
          value={raw}
          onChange={(v) => setRaw(v)}
          rows={6}
          placeholder='hatch_sess=...; hatch_vml=... or {"hatch_sess": "..."}'
        />
        {error && <div className="m2a-error-text">{error}</div>}
        <div className="m2a-row" style={{ justifyContent: 'flex-end', marginTop: 4 }}>
          <Button label="Cancel" variant="ghost" size="sm" type="button" onClick={onClose} />
          <Button label="Update Cookies" variant="primary" size="sm" type="submit" isLoading={saving} />
        </div>
      </form>
    </Dialog>
  );
}
