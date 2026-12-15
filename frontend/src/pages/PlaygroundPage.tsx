import React, { useCallback, useEffect, useRef, useState } from 'react';
import { Button } from '@astryxdesign/core/Button';
import { TextInput } from '@astryxdesign/core/TextInput';
import { TextArea } from '@astryxdesign/core/TextArea';
import { Switch } from '@astryxdesign/core/Switch';
import { Send, Square, RefreshCw, Check, X, ShieldAlert, ExternalLink, RotateCcw } from 'lucide-react';
import { api, getStoredApiKey } from '../lib/api';
import { formatBytes } from '../lib/format';
import type { ApprovalItem, ModelItem } from '../lib/types';
import { useToast } from '../components/Toast';
import { EmptyState } from '../components/EmptyState';

type PlaygroundTab = 'chat' | 'image' | 'video' | 'approvals';

const IMAGE_ASPECT_OPTIONS = [
  { value: '1:1', label: '1:1 (Square)' },
  { value: '16:9', label: '16:9 (Landscape)' },
  { value: '9:16', label: '9:16 (Portrait)' },
  { value: '4:3', label: '4:3 (Standard)' },
  { value: '3:4', label: '3:4 (Vertical)' },
];

const VIDEO_ASPECT_OPTIONS = [
  { value: '16:9', label: '16:9 (Landscape)' },
  { value: '9:16', label: '9:16 (Portrait)' },
  { value: '1:1', label: '1:1 (Square)' },
];

function sleepAbortable(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal.aborted) {
      reject(new DOMException('Aborted', 'AbortError'));
      return;
    }
    const timer = window.setTimeout(() => {
      signal.removeEventListener('abort', onAbort);
      resolve();
    }, ms);
    const onAbort = () => {
      window.clearTimeout(timer);
      reject(new DOMException('Aborted', 'AbortError'));
    };
    signal.addEventListener('abort', onAbort, { once: true });
  });
}

export function PlaygroundPage() {
  const { notify } = useToast();
  const [tab, setTab] = useState<PlaygroundTab>('chat');
  const [models, setModels] = useState<ModelItem[]>([]);

  // Chat state
  const [chatModel, setChatModel] = useState('muse-spark');
  const [threadId, setThreadId] = useState('');
  const [chatPrompt, setChatPrompt] = useState('');
  const [streamMode, setStreamMode] = useState(true);
  const [chatReasoning, setChatReasoning] = useState('');
  const [chatOutput, setChatOutput] = useState('');
  const [chatMeta, setChatMeta] = useState('');
  const [chatRunning, setChatRunning] = useState(false);
  const abortRef = useRef<AbortController | null>(null);

  // Image state (async task + polling)
  const [imgModel, setImgModel] = useState('muse-image');
  const [imgPrompt, setImgPrompt] = useState('');
  const [imgSize, setImgSize] = useState('1:1');
  const [imgRunning, setImgRunning] = useState(false);
  const [imgStatusText, setImgStatusText] = useState('');
  const [imgElapsed, setImgElapsed] = useState(0);
  const [imgOutput, setImgOutput] = useState('');
  const [imgResults, setImgResults] = useState<Array<{ url: string; bytes?: number }>>([]);
  const imgAbortRef = useRef<AbortController | null>(null);

  // Video state (async task + polling)
  const [vidModel, setVidModel] = useState('muse-video');
  const [vidPrompt, setVidPrompt] = useState('');
  const [vidDuration, setVidDuration] = useState('5');
  const [vidSize, setVidSize] = useState('16:9');
  const [vidRunning, setVidRunning] = useState(false);
  const [vidStatusText, setVidStatusText] = useState('');
  const [vidElapsed, setVidElapsed] = useState(0);
  const [vidOutput, setVidOutput] = useState('');
  const [vidUrl, setVidUrl] = useState('');
  const [vidBytes, setVidBytes] = useState<number | undefined>(undefined);
  const vidAbortRef = useRef<AbortController | null>(null);

  // Approvals state
  const [approvals, setApprovals] = useState<ApprovalItem[]>([]);
  const [approvalsLoading, setApprovalsLoading] = useState(false);
  const [decidingId, setDecidingId] = useState<string | null>(null);
  const [decidingAll, setDecidingAll] = useState<'allow_once' | 'deny' | null>(null);

  useEffect(() => {
    api
      .listModels()
      .then((list) => {
        setModels(list);
        if (list.length > 0) {
          setChatModel(list[0].id);
        }
      })
      .catch(() => {});
  }, []);

  useEffect(() => {
    return () => {
      abortRef.current?.abort();
      imgAbortRef.current?.abort();
      vidAbortRef.current?.abort();
    };
  }, []);

  const loadApprovals = useCallback(async (silent = false) => {
    setApprovalsLoading(true);
    try {
      const list = await api.listApprovals();
      setApprovals(list);
    } catch (err) {
      if (!silent) {
        notify(err instanceof Error ? err.message : 'Failed to load approvals', 'error');
      }
    } finally {
      setApprovalsLoading(false);
    }
  }, [notify]);

  useEffect(() => {
    loadApprovals(true);
  }, [loadApprovals]);

  useEffect(() => {
    if (tab === 'approvals') {
      loadApprovals();
    }
  }, [tab, loadApprovals]);

  const handleStopChat = () => {
    abortRef.current?.abort();
    abortRef.current = null;
    setChatRunning(false);
  };

  const handleNewThread = () => {
    handleStopChat();
    setThreadId('');
    setChatReasoning('');
    setChatOutput('');
    setChatMeta('');
  };

  const handleSendChat = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!chatPrompt.trim()) return;
    handleStopChat();

    const ctrl = new AbortController();
    abortRef.current = ctrl;
    setChatRunning(true);
    setChatReasoning('');
    setChatOutput('');
    setChatMeta('');

    const started = performance.now();
    const key = getStoredApiKey();
    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (key) {
      headers['x-api-key'] = key;
      headers['Authorization'] = `Bearer ${key}`;
    }

    const payload: Record<string, unknown> = {
      model: chatModel,
      messages: [{ role: 'user', content: chatPrompt.trim() }],
      stream: streamMode,
    };
    if (threadId.trim()) {
      payload.thread_id = threadId.trim();
    }

    try {
      const res = await fetch('/v1/chat/completions', {
        method: 'POST',
        headers,
        body: JSON.stringify(payload),
        signal: ctrl.signal,
      });

      const returnedThread = res.headers.get('x-muse-thread-id') || res.headers.get('x-thread-id');
      if (returnedThread && !threadId.trim()) {
        setThreadId(returnedThread);
      }

      if (!res.ok) {
        const errText = await res.text();
        setChatOutput(`Error HTTP ${res.status}:\n${errText}`);
        return;
      }

      if (!streamMode || !res.body) {
        const json = (await res.json()) as {
          choices?: Array<{ message?: { content?: string; reasoning_content?: string } }>;
          thread_id?: string;
        };
        if (json.thread_id && !threadId.trim()) setThreadId(json.thread_id);
        const reasoning = json.choices?.[0]?.message?.reasoning_content ?? '';
        if (reasoning) setChatReasoning(reasoning);
        const content = json.choices?.[0]?.message?.content ?? JSON.stringify(json, null, 2);
        setChatOutput(content);
      } else {
        const reader = res.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';
        let acc = '';
        let reasoningAcc = '';

        while (true) {
          const { done, value } = await reader.read();
          if (done) break;
          buffer += decoder.decode(value, { stream: true });
          const lines = buffer.split('\n');
          buffer = lines.pop() ?? '';
          for (const rawLine of lines) {
            const line = rawLine.trim();
            if (!line.startsWith('data:')) continue;
            const dataStr = line.slice(5).trim();
            if (!dataStr || dataStr === '[DONE]') continue;
            try {
              const chunk = JSON.parse(dataStr) as {
                choices?: Array<{ delta?: { content?: string; reasoning_content?: string } }>;
                error?: { message?: string };
              };
              if (chunk.error?.message) {
                acc += (acc ? '\n\n' : '') + `Error: ${chunk.error.message}`;
                setChatOutput(acc);
                continue;
              }
              const reasoningDelta = chunk.choices?.[0]?.delta?.reasoning_content ?? '';
              if (reasoningDelta) {
                reasoningAcc += reasoningDelta;
                setChatReasoning(reasoningAcc);
              }
              const delta = chunk.choices?.[0]?.delta?.content ?? '';
              if (delta) {
                acc += delta;
                setChatOutput(acc);
              }
            } catch {
              // ignore non-json SSE keepalive
            }
          }
        }
      }

      const elapsed = ((performance.now() - started) / 1000).toFixed(2);
      setChatMeta(`Completed in ${elapsed}s`);
    } catch (err) {
      if ((err as Error).name !== 'AbortError') {
        setChatOutput(err instanceof Error ? err.message : 'Request failed');
      }
    } finally {
      setChatRunning(false);
      abortRef.current = null;
    }
  };

  const handleStopImage = () => {
    imgAbortRef.current?.abort();
    imgAbortRef.current = null;
    setImgRunning(false);
    setImgStatusText('Stopped');
  };

  const handleGenerateImage = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!imgPrompt.trim()) return;
    handleStopImage();

    const ctrl = new AbortController();
    imgAbortRef.current = ctrl;
    setImgRunning(true);
    setImgOutput('');
    setImgResults([]);
    setImgElapsed(0);
    setImgStatusText('Submitting task…');

    const started = Date.now();
    const tickId = window.setInterval(() => {
      setImgElapsed(Math.floor((Date.now() - started) / 1000));
    }, 1000);

    try {
      const created = await api.createImageTask({
        model: imgModel.trim() || 'muse-image',
        prompt: imgPrompt.trim(),
        size: imgSize,
        timeout: 600,
      });

      const taskId = created.id;
      setImgOutput(JSON.stringify(created, null, 2));
      setImgStatusText(`Task ${taskId.slice(0, 8)} (${created.status || 'queued'})`);

      const deadline = Date.now() + 15 * 60 * 1000;
      let transientErrors = 0;

      while (!ctrl.signal.aborted && Date.now() < deadline) {
        if (created.status === 'completed' && Array.isArray(created.data) && created.data.length > 0) {
          const items = created.data
            .filter((d): d is { url: string; bytes?: number } => Boolean(d.url))
            .map((d) => ({ url: d.url, bytes: d.bytes }));
          setImgResults(items);
          setImgStatusText(`Completed in ${Math.max(1, Math.floor((Date.now() - started) / 1000))}s`);
          notify('Image generation finished.', 'success');
          return;
        }

        await sleepAbortable(3000, ctrl.signal);

        try {
          const polled = await api.getImageTask(taskId, ctrl.signal);
          transientErrors = 0;
          setImgOutput(JSON.stringify(polled, null, 2));
          setImgStatusText(`Task ${taskId.slice(0, 8)} (${polled.status || 'processing'})`);

          if (polled.status === 'completed' || polled.status === 'succeeded') {
            const dataArr = Array.isArray(polled.data) ? polled.data : [];
            const items = dataArr
              .filter((d): d is { url: string; bytes?: number } => Boolean(d.url))
              .map((d) => ({ url: d.url, bytes: d.bytes }));
            setImgResults(items);
            setImgStatusText(`Completed in ${Math.max(1, Math.floor((Date.now() - started) / 1000))}s`);
            notify('Image generation finished.', 'success');
            return;
          }

          if (polled.status === 'failed' || polled.status === 'error') {
            setImgStatusText('Failed');
            notify(polled.error || 'Image generation failed', 'error');
            return;
          }
        } catch (pollErr) {
          if ((pollErr as Error).name === 'AbortError') throw pollErr;
          transientErrors += 1;
          if (transientErrors >= 6) {
            throw pollErr;
          }
        }
      }

      if (!ctrl.signal.aborted) {
        setImgStatusText('Timed out waiting for image task');
        notify('Image task polling timed out after 15 minutes.', 'error');
      }
    } catch (err) {
      if ((err as Error).name !== 'AbortError') {
        setImgStatusText('Failed');
        setImgOutput(err instanceof Error ? err.message : 'Image generation failed');
        notify(err instanceof Error ? err.message : 'Image generation failed', 'error');
      }
    } finally {
      window.clearInterval(tickId);
      setImgRunning(false);
      imgAbortRef.current = null;
    }
  };

  const handleStopVideo = () => {
    vidAbortRef.current?.abort();
    vidAbortRef.current = null;
    setVidRunning(false);
    setVidStatusText('Stopped');
  };

  const handleCreateVideo = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!vidPrompt.trim()) return;
    handleStopVideo();

    const ctrl = new AbortController();
    vidAbortRef.current = ctrl;
    setVidRunning(true);
    setVidOutput('');
    setVidUrl('');
    setVidBytes(undefined);
    setVidElapsed(0);
    setVidStatusText('Submitting task…');

    const started = Date.now();
    const tickId = window.setInterval(() => {
      setVidElapsed(Math.floor((Date.now() - started) / 1000));
    }, 1000);

    try {
      const created = await api.createVideo({
        model: vidModel.trim() || 'muse-video',
        prompt: vidPrompt.trim(),
        duration: Number.parseInt(vidDuration, 10) || 5,
        size: vidSize,
      });

      const taskId = created.id;
      setVidOutput(JSON.stringify(created, null, 2));
      setVidStatusText(`Task ${taskId.slice(0, 8)} (${created.status || 'queued'})`);
      notify('Video task submitted. Polling for completion…', 'info');

      const deadline = Date.now() + 20 * 60 * 1000;
      let transientErrors = 0;

      while (!ctrl.signal.aborted && Date.now() < deadline) {
        await sleepAbortable(4000, ctrl.signal);

        try {
          const polled = await api.getVideoTask(taskId, ctrl.signal);
          transientErrors = 0;
          setVidOutput(JSON.stringify(polled, null, 2));
          setVidStatusText(`Task ${taskId.slice(0, 8)} (${polled.status || 'processing'})`);

          if (polled.status === 'succeeded' || polled.status === 'completed') {
            const finalUrl = polled.result?.url || polled.url || '';
            setVidUrl(finalUrl);
            setVidBytes(polled.result?.bytes);
            setVidStatusText(`Completed in ${Math.max(1, Math.floor((Date.now() - started) / 1000))}s`);
            notify('Video generation finished.', 'success');
            return;
          }

          if (polled.status === 'failed' || polled.status === 'error') {
            setVidStatusText('Failed');
            notify(polled.error || 'Video generation failed', 'error');
            return;
          }
        } catch (pollErr) {
          if ((pollErr as Error).name === 'AbortError') throw pollErr;
          transientErrors += 1;
          if (transientErrors >= 6) {
            throw pollErr;
          }
        }
      }

      if (!ctrl.signal.aborted) {
        setVidStatusText('Timed out waiting for video task');
        notify('Video task polling timed out after 20 minutes.', 'error');
      }
    } catch (err) {
      if ((err as Error).name !== 'AbortError') {
        setVidStatusText('Failed');
        setVidOutput(err instanceof Error ? err.message : 'Video submission failed');
        notify(err instanceof Error ? err.message : 'Video submission failed', 'error');
      }
    } finally {
      window.clearInterval(tickId);
      setVidRunning(false);
      vidAbortRef.current = null;
    }
  };

  const handleDecide = async (item: ApprovalItem, decision: 'allow_once' | 'deny') => {
    setDecidingId(item.approval_id);
    try {
      await api.decideApproval({
        approval_id: item.approval_id,
        decision,
        expected_message_revision: item.message_revision,
      });
      notify(decision === 'allow_once' ? 'Approval allowed.' : 'Approval denied.', 'success');
      await loadApprovals();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to submit decision', 'error');
    } finally {
      setDecidingId(null);
    }
  };

  const handleDecideAll = async (decision: 'allow_once' | 'deny') => {
    setDecidingAll(decision);
    try {
      await api.decideApproval({ all: true, decision });
      notify(decision === 'allow_once' ? 'All pending approvals allowed.' : 'All pending approvals denied.', 'success');
      await loadApprovals();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to submit bulk decision', 'error');
    } finally {
      setDecidingAll(null);
    }
  };

  const tabs: { key: PlaygroundTab; label: string }[] = [
    { key: 'chat', label: 'Chat' },
    { key: 'image', label: 'Image' },
    { key: 'video', label: 'Video' },
    { key: 'approvals', label: `Approvals${approvals.length > 0 ? ` (${approvals.length})` : ''}` },
  ];

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Playground</h1>
          <p className="m2a-page-subtitle">
            Test live streaming chat completions, async image &amp; video generation, and pending Muse tool approvals.
          </p>
        </div>
        <div className="m2a-row" style={{ gap: 6 }}>
          {tabs.map((t) => (
            <Button
              key={t.key}
              label={t.label}
              variant={tab === t.key ? 'primary' : 'secondary'}
              size="sm"
              onClick={() => setTab(t.key)}
            />
          ))}
        </div>
      </div>

      {tab === 'chat' && (
        <div className="m2a-split">
          <div className="m2a-panel">
            <div className="m2a-panel-header">
              <h2 className="m2a-panel-title">Request</h2>
            </div>
            <form onSubmit={handleSendChat} className="m2a-panel-body m2a-stack">
              <div className="m2a-stack" style={{ gap: 6 }}>
                <label htmlFor="m2a-chat-model" style={{ fontSize: 12.5, fontWeight: 500 }}>
                  Model
                </label>
                {models.length > 0 ? (
                  <select
                    id="m2a-chat-model"
                    className="m2a-select"
                    value={chatModel}
                    onChange={(e) => setChatModel(e.target.value)}
                  >
                    {models.map((m) => (
                      <option key={m.id} value={m.id}>
                        {m.id}
                      </option>
                    ))}
                  </select>
                ) : (
                  <TextInput
                    label="Model"
                    isLabelHidden
                    value={chatModel}
                    onChange={(v) => setChatModel(v)}
                  />
                )}
              </div>

              <TextInput
                label="Thread ID (optional)"
                value={threadId}
                onChange={(v) => setThreadId(v)}
                placeholder="Continue existing Muse thread UUID"
              />

              <TextArea
                label="Prompt"
                value={chatPrompt}
                onChange={(v) => setChatPrompt(v)}
                rows={5}
                placeholder="Ask Muse something..."
              />

              <Switch label="Stream SSE response" value={streamMode} onChange={(v) => setStreamMode(v)} />

              <div className="m2a-row" style={{ justifyContent: 'space-between' }}>
                <Button
                  label="New Thread"
                  variant="ghost"
                  size="sm"
                  type="button"
                  icon={<RotateCcw size={13} />}
                  isDisabled={!threadId && !chatOutput && !chatReasoning && !chatRunning}
                  onClick={handleNewThread}
                />
                {chatRunning ? (
                  <Button
                    label="Stop"
                    variant="destructive"
                    size="sm"
                    type="button"
                    icon={<Square size={13} />}
                    onClick={handleStopChat}
                  />
                ) : (
                  <Button
                    label="Send"
                    variant="primary"
                    size="sm"
                    type="submit"
                    icon={<Send size={13} />}
                    isDisabled={!chatPrompt.trim()}
                  />
                )}
              </div>
            </form>
          </div>

          <div className="m2a-panel">
            <div className="m2a-panel-header">
              <h2 className="m2a-panel-title">Response</h2>
              <span className="m2a-muted">{chatRunning ? 'Streaming…' : chatMeta || 'Idle'}</span>
            </div>
            <div className="m2a-panel-body m2a-stack">
              {chatReasoning && (
                <details
                  open
                  style={{
                    padding: '10px 12px',
                    borderRadius: 6,
                    border: '1px solid var(--color-border)',
                    background: 'var(--color-background-muted)',
                  }}
                >
                  <summary
                    className="m2a-muted"
                    style={{ cursor: 'pointer', fontSize: 12, fontWeight: 600, userSelect: 'none' }}
                  >
                    Thinking
                  </summary>
                  <pre
                    style={{
                      margin: '8px 0 0',
                      whiteSpace: 'pre-wrap',
                      wordBreak: 'break-word',
                      fontFamily: 'inherit',
                      fontSize: 12.5,
                      lineHeight: 1.55,
                      color: 'var(--color-text-secondary)',
                    }}
                  >
                    {chatReasoning}
                  </pre>
                </details>
              )}
              <pre
                style={{
                  margin: 0,
                  whiteSpace: 'pre-wrap',
                  wordBreak: 'break-word',
                  fontFamily: 'inherit',
                  fontSize: 13.5,
                  lineHeight: 1.6,
                  minHeight: 240,
                  color: chatOutput ? 'var(--color-text-primary)' : 'var(--color-text-secondary)',
                }}
              >
                {chatOutput || (chatReasoning ? 'Waiting for final response…' : 'Response output will stream here.')}
              </pre>
            </div>
          </div>
        </div>
      )}

      {tab === 'image' && (
        <div className="m2a-split">
          <div className="m2a-panel">
            <div className="m2a-panel-header">
              <h2 className="m2a-panel-title">Image Generation</h2>
            </div>
            <form onSubmit={handleGenerateImage} className="m2a-panel-body m2a-stack">
              <TextInput label="Model" value={imgModel} onChange={(v) => setImgModel(v)} />
              <div className="m2a-stack" style={{ gap: 6 }}>
                <label htmlFor="m2a-img-aspect" style={{ fontSize: 12.5, fontWeight: 500 }}>
                  Aspect Ratio
                </label>
                <select
                  id="m2a-img-aspect"
                  className="m2a-select"
                  value={imgSize}
                  onChange={(e) => setImgSize(e.target.value)}
                >
                  {IMAGE_ASPECT_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </div>
              <TextArea
                label="Prompt"
                value={imgPrompt}
                onChange={(v) => setImgPrompt(v)}
                rows={4}
                placeholder="Describe the image to generate..."
              />
              <div className="m2a-row" style={{ justifyContent: 'flex-end' }}>
                {imgRunning ? (
                  <Button
                    label={`Stop (${imgElapsed}s)`}
                    variant="destructive"
                    size="sm"
                    type="button"
                    icon={<Square size={13} />}
                    onClick={handleStopImage}
                  />
                ) : (
                  <Button
                    label="Generate Image"
                    variant="primary"
                    size="sm"
                    type="submit"
                    isDisabled={!imgPrompt.trim()}
                  />
                )}
              </div>
            </form>
          </div>

          <div className="m2a-panel">
            <div className="m2a-panel-header">
              <h2 className="m2a-panel-title">Result</h2>
              <span className="m2a-muted">
                {imgRunning ? `${imgStatusText} · ${imgElapsed}s` : imgStatusText || 'Idle'}
              </span>
            </div>
            <div className="m2a-panel-body m2a-stack">
              {imgResults.map((item) => (
                <div key={item.url} className="m2a-stack" style={{ gap: 6 }}>
                  <img
                    src={item.url}
                    alt="Generated output"
                    style={{ maxWidth: '100%', borderRadius: 6, border: '1px solid var(--color-border)' }}
                  />
                  <div className="m2a-row" style={{ justifyContent: 'space-between', fontSize: 12 }}>
                    <span className="m2a-muted">{item.bytes ? formatBytes(item.bytes) : ''}</span>
                    <a
                      href={item.url}
                      target="_blank"
                      rel="noreferrer"
                      className="m2a-row"
                      style={{ gap: 4, color: 'var(--color-text-primary)', textDecoration: 'none' }}
                    >
                      Open full image <ExternalLink size={12} />
                    </a>
                  </div>
                </div>
              ))}
              <pre className="m2a-code-pre" style={{ padding: 0, background: 'transparent' }}>
                {imgOutput || 'No image generated yet.'}
              </pre>
            </div>
          </div>
        </div>
      )}

      {tab === 'video' && (
        <div className="m2a-split">
          <div className="m2a-panel">
            <div className="m2a-panel-header">
              <h2 className="m2a-panel-title">Video Generation</h2>
            </div>
            <form onSubmit={handleCreateVideo} className="m2a-panel-body m2a-stack">
              <TextInput label="Model" value={vidModel} onChange={(v) => setVidModel(v)} />
              <div className="m2a-form-grid-2">
                <div className="m2a-stack" style={{ gap: 6 }}>
                  <label htmlFor="m2a-vid-aspect" style={{ fontSize: 12.5, fontWeight: 500 }}>
                    Aspect Ratio
                  </label>
                  <select
                    id="m2a-vid-aspect"
                    className="m2a-select"
                    value={vidSize}
                    onChange={(e) => setVidSize(e.target.value)}
                  >
                    {VIDEO_ASPECT_OPTIONS.map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                </div>
                <TextInput
                  label="Duration (s)"
                  value={vidDuration}
                  onChange={(v) => setVidDuration(v)}
                  placeholder="5"
                />
              </div>
              <TextArea
                label="Prompt"
                value={vidPrompt}
                onChange={(v) => setVidPrompt(v)}
                rows={4}
                placeholder="Describe the video scene..."
              />
              <div className="m2a-row" style={{ justifyContent: 'flex-end' }}>
                {vidRunning ? (
                  <Button
                    label={`Stop (${vidElapsed}s)`}
                    variant="destructive"
                    size="sm"
                    type="button"
                    icon={<Square size={13} />}
                    onClick={handleStopVideo}
                  />
                ) : (
                  <Button
                    label="Generate Video"
                    variant="primary"
                    size="sm"
                    type="submit"
                    isDisabled={!vidPrompt.trim()}
                  />
                )}
              </div>
            </form>
          </div>

          <div className="m2a-panel">
            <div className="m2a-panel-header">
              <h2 className="m2a-panel-title">Result</h2>
              <span className="m2a-muted">
                {vidRunning ? `${vidStatusText} · ${vidElapsed}s` : vidStatusText || 'Idle'}
              </span>
            </div>
            <div className="m2a-panel-body m2a-stack">
              {vidUrl && (
                <div className="m2a-stack" style={{ gap: 6 }}>
                  <video
                    src={vidUrl}
                    controls
                    playsInline
                    style={{ width: '100%', borderRadius: 6, border: '1px solid var(--color-border)', background: '#000' }}
                  />
                  <div className="m2a-row" style={{ justifyContent: 'space-between', fontSize: 12 }}>
                    <span className="m2a-muted">{vidBytes ? formatBytes(vidBytes) : ''}</span>
                    <a
                      href={vidUrl}
                      target="_blank"
                      rel="noreferrer"
                      className="m2a-row"
                      style={{ gap: 4, color: 'var(--color-text-primary)', textDecoration: 'none' }}
                    >
                      Open video <ExternalLink size={12} />
                    </a>
                  </div>
                </div>
              )}
              <pre className="m2a-code-pre" style={{ padding: 0, background: 'transparent' }}>
                {vidOutput || 'Submitted task details and playback will appear here.'}
              </pre>
            </div>
          </div>
        </div>
      )}

      {tab === 'approvals' && (
        <div className="m2a-panel">
          <div className="m2a-panel-header">
            <h2 className="m2a-panel-title">Pending Tool Approvals</h2>
            <div className="m2a-row" style={{ gap: 6 }}>
              {approvals.length > 0 && (
                <>
                  <Button
                    label="Approve All"
                    variant="primary"
                    size="sm"
                    icon={<Check size={13} />}
                    isLoading={decidingAll === 'allow_once'}
                    isDisabled={decidingAll !== null || decidingId !== null}
                    onClick={() => handleDecideAll('allow_once')}
                  />
                  <Button
                    label="Deny All"
                    variant="destructive"
                    size="sm"
                    icon={<X size={13} />}
                    isLoading={decidingAll === 'deny'}
                    isDisabled={decidingAll !== null || decidingId !== null}
                    onClick={() => handleDecideAll('deny')}
                  />
                </>
              )}
              <Button
                label="Refresh"
                variant="secondary"
                size="sm"
                icon={<RefreshCw size={13} />}
                isLoading={approvalsLoading}
                onClick={() => loadApprovals()}
              />
            </div>
          </div>

          {approvals.length === 0 && !approvalsLoading ? (
            <EmptyState
              icon={<ShieldAlert size={28} />}
              title="No pending approvals"
              description="When a Muse agent requests confirmation for a sensitive action, it will appear here."
            />
          ) : (
            <div className="m2a-section-list" style={{ border: 'none', borderRadius: 0 }}>
              {approvals.map((item) => (
                <div key={item.approval_id} className="m2a-section-row">
                  <div className="m2a-stack" style={{ gap: 4, flex: 1 }}>
                    <div className="m2a-panel-title">{item.display_name || item.action_label || item.approval_id}</div>
                    {item.rich_explanation && <div className="m2a-muted">{item.rich_explanation}</div>}
                    {item.payload_preview && (
                      <pre className="m2a-code-pre" style={{ padding: 8, background: 'var(--color-background-muted)', borderRadius: 6 }}>
                        {item.payload_preview}
                      </pre>
                    )}
                  </div>
                  <div className="m2a-row">
                    <Button
                      label="Approve"
                      variant="primary"
                      size="sm"
                      icon={<Check size={13} />}
                      isLoading={decidingId === item.approval_id}
                      isDisabled={decidingAll !== null}
                      onClick={() => handleDecide(item, 'allow_once')}
                    />
                    <Button
                      label="Deny"
                      variant="destructive"
                      size="sm"
                      icon={<X size={13} />}
                      isLoading={decidingId === item.approval_id}
                      isDisabled={decidingAll !== null}
                      onClick={() => handleDecide(item, 'deny')}
                    />
                  </div>
                </div>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  );
}
