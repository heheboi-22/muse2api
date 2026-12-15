import React, { useEffect, useState } from 'react';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { TextInput } from '@astryxdesign/core/TextInput';
import { Switch } from '@astryxdesign/core/Switch';
import { CheckboxInput } from '@astryxdesign/core/CheckboxInput';
import { Button } from '@astryxdesign/core/Button';
import { api } from '../../lib/api';
import type { Account, WebhookDeliveryResult } from '../../lib/types';
import { useToast } from '../Toast';

interface WebhookDialogProps {
  account: Account | null;
  onClose: () => void;
  onSuccess: () => void;
}

export function WebhookDialog({ account, onClose, onSuccess }: WebhookDialogProps) {
  const { notify } = useToast();
  const [enabled, setEnabled] = useState(false);
  const [url, setUrl] = useState('');
  const [secret, setSecret] = useState('');
  const [clearSecret, setClearSecret] = useState(false);
  const [evtCreated, setEvtCreated] = useState(true);
  const [evtApproval, setEvtApproval] = useState(true);
  const [pollInterval, setPollInterval] = useState('5');
  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState(false);
  const [testResult, setTestResult] = useState<WebhookDeliveryResult | null>(null);

  useEffect(() => {
    if (!account) return;
    const wh = account.webhook;
    setEnabled(Boolean(wh?.enabled));
    setUrl(wh?.url ?? '');
    setSecret('');
    setClearSecret(false);
    const events = wh?.events && wh.events.length > 0 ? wh.events : ['message.created', 'approval.requested'];
    setEvtCreated(events.includes('message.created'));
    setEvtApproval(events.includes('approval.requested'));
    setPollInterval(String(wh?.poll_interval_sec || 5));
    setTestResult(null);
  }, [account]);

  const handleTest = async () => {
    if (!account) return;
    setTesting(true);
    setTestResult(null);
    try {
      const res = await api.testAccountWebhook(account.id, {
        url: url.trim() || undefined,
        secret: secret.trim() || undefined,
        clear_secret: clearSecret,
      });
      setTestResult(res);
    } catch (err) {
      setTestResult({
        ok: false,
        status_code: 0,
        latency_ms: 0,
        error: err instanceof Error ? err.message : 'Test failed',
      });
    } finally {
      setTesting(false);
    }
  };

  const handleSave = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!account) return;
    const events: string[] = [];
    if (evtCreated) events.push('message.created');
    if (evtApproval) events.push('approval.requested');
    if (events.length === 0) {
      notify('Select at least one webhook event.', 'error');
      return;
    }
    const intervalNum = Math.max(3, Math.min(60, Number.parseInt(pollInterval, 10) || 5));
    setSaving(true);
    try {
      await api.saveAccountWebhook(account.id, {
        enabled,
        url: url.trim(),
        ...(secret.trim() ? { secret: secret.trim() } : {}),
        clear_secret: clearSecret,
        events,
        poll_interval_sec: intervalNum,
      });
      notify('Webhook configuration saved.', 'success');
      onClose();
      onSuccess();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to save webhook', 'error');
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog isOpen={Boolean(account)} onOpenChange={(open) => !open && onClose()} width={520} purpose="form" padding={4}>
      <DialogHeader
        title={`Webhook — ${account?.label || ''}`}
        subtitle="Push outbound HTTP events when new Muse.ai replies or approval requests arrive."
        onOpenChange={(open) => !open && onClose()}
        hasDivider
      />
      <form onSubmit={handleSave} className="m2a-stack" style={{ marginTop: 14 }}>
        <Switch
          label="Enable outbound webhook watcher"
          description="Keep a background browser tab polling sessions for this account."
          value={enabled}
          onChange={(v) => setEnabled(v)}
        />

        <TextInput
          label="Target URL"
          type="url"
          value={url}
          onChange={(v) => setUrl(v)}
          placeholder="http://wa-bot-staging:3090/webhook/muse-events"
        />

        <div className="m2a-form-grid-2">
          <TextInput
            label="Webhook Secret (optional)"
            type="password"
            value={secret}
            onChange={(v) => {
              setSecret(v);
              if (v) setClearSecret(false);
            }}
            placeholder={account?.webhook?.has_secret ? 'Saved (blank keeps current)' : 'Shared secret'}
            description="X-Webhook-Secret header"
          />
          <TextInput
            label="Poll Interval (seconds)"
            value={pollInterval}
            onChange={(v) => setPollInterval(v)}
            placeholder="5"
            description="Range: 3–60s"
          />
        </div>

        {account?.webhook?.has_secret && (
          <CheckboxInput
            label="Clear existing webhook secret"
            value={clearSecret}
            onChange={(v) => setClearSecret(v)}
          />
        )}

        <div className="m2a-stack" style={{ gap: 8 }}>
          <div style={{ fontSize: 12.5, fontWeight: 600, color: 'var(--color-text-secondary)' }}>
            Subscribed Events
          </div>
          <div className="m2a-row" style={{ gap: 20 }}>
            <CheckboxInput
              label="message.created"
              value={evtCreated}
              onChange={(v) => setEvtCreated(v)}
            />
            <CheckboxInput
              label="approval.requested"
              value={evtApproval}
              onChange={(v) => setEvtApproval(v)}
            />
          </div>
        </div>

        {testResult && (
          <div
            style={{
              padding: '8px 12px',
              borderRadius: 6,
              border: '1px solid var(--color-border)',
              background: 'var(--color-background-muted)',
              fontSize: 12.5,
              color: testResult.ok ? 'var(--color-text-primary)' : 'var(--color-error)',
            }}
          >
            {testResult.ok
              ? `Delivered test event — HTTP ${testResult.status_code} (${testResult.latency_ms}ms)`
              : `Delivery failed${testResult.status_code ? ` (HTTP ${testResult.status_code})` : ''}: ${testResult.error || testResult.response || 'Unknown error'}`}
          </div>
        )}

        <div className="m2a-row" style={{ justifyContent: 'space-between', marginTop: 4 }}>
          <Button
            label="Send Test Event"
            variant="secondary"
            size="sm"
            type="button"
            isLoading={testing}
            isDisabled={!url.trim()}
            onClick={handleTest}
          />
          <div className="m2a-row">
            <Button label="Cancel" variant="ghost" size="sm" type="button" onClick={onClose} />
            <Button label="Save Webhook" variant="primary" size="sm" type="submit" isLoading={saving} />
          </div>
        </div>
      </form>
    </Dialog>
  );
}
