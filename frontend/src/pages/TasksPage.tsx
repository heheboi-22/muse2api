import { useCallback, useEffect, useMemo, useState } from 'react';
import { useOutletContext } from 'react-router-dom';
import { Button } from '@astryxdesign/core/Button';
import { StatusDot } from '@astryxdesign/core/StatusDot';
import { RefreshCw, Trash2, ListChecks, ExternalLink, ArrowUpDown } from 'lucide-react';
import { api } from '../lib/api';
import { formatBytes, formatRelativeTime, formatTimestamp, truncate } from '../lib/format';
import type { Account, TaskItem } from '../lib/types';
import type { ShellOutletContext } from '../components/AppShell';
import { useToast } from '../components/Toast';
import { EmptyState } from '../components/EmptyState';

type StatusFilter = 'all' | 'succeeded' | 'processing' | 'queued' | 'failed';
type KindFilter = 'all' | 'image' | 'video';

function normalizeTaskStatus(s?: string): 'succeeded' | 'processing' | 'queued' | 'failed' {
  const lower = (s || '').toLowerCase();
  if (lower === 'completed' || lower === 'succeeded' || lower.includes('done')) return 'succeeded';
  if (lower === 'processing' || lower === 'running') return 'processing';
  if (lower === 'queued' || lower === 'pending') return 'queued';
  if (lower.includes('fail') || lower.includes('error') || lower.includes('cancel')) return 'failed';
  return 'queued';
}

function formatTaskDuration(task: TaskItem): string {
  if (task.total_elapsed == null && task.queue_elapsed == null) {
    const el = task.elapsed ?? task.elapsed_sec;
    return el != null ? `${Number(el).toFixed(1)}s` : '—';
  }
  const total =
    task.total_elapsed ?? (task.created_at ? Math.max(0, Date.now() / 1000 - task.created_at) : 0);
  const norm = normalizeTaskStatus(task.status);
  const queue = norm === 'queued' ? total : task.queue_elapsed || 0;
  const gen = task.elapsed ?? (norm === 'processing' ? Math.max(0, total - queue) : 0);
  return `Q ${queue.toFixed(1)}s · G ${gen.toFixed(1)}s · T ${total.toFixed(1)}s`;
}

export function TasksPage() {
  const { autoRefresh } = useOutletContext<ShellOutletContext>();
  const { notify } = useToast();

  const [tasks, setTasks] = useState<TaskItem[]>([]);
  const [accountLabels, setAccountLabels] = useState<Record<string, string>>({});
  const [loading, setLoading] = useState(true);
  const [clearing, setClearing] = useState(false);

  const [search, setSearch] = useState('');
  const [statusFilter, setStatusFilter] = useState<StatusFilter>('all');
  const [kindFilter, setKindFilter] = useState<KindFilter>('all');
  const [dateFrom, setDateFrom] = useState('');
  const [dateTo, setDateTo] = useState('');
  const [sortDesc, setSortDesc] = useState(true);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);

  const loadTasks = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const [list, accts] = await Promise.all([
        api.listTasks(200),
        api.listAccounts().catch(() => [] as Account[]),
      ]);
      setTasks(list);
      const map: Record<string, string> = {};
      for (const a of accts) map[a.id] = a.label;
      setAccountLabels(map);
    } catch {
      // handled by AppShell
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    loadTasks();
  }, [loadTasks]);

  useEffect(() => {
    if (!autoRefresh) return;
    const id = window.setInterval(() => loadTasks(true), 8000);
    return () => window.clearInterval(id);
  }, [autoRefresh, loadTasks]);

  const handleDelete = async (tid: string) => {
    try {
      await api.deleteTask(tid);
      notify('Task removed.', 'success');
      await loadTasks(true);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to delete task', 'error');
    }
  };

  const handleClear = async () => {
    if (!window.confirm('Clear all task history? (Generated media files will not be deleted.)')) return;
    setClearing(true);
    try {
      const res = await api.clearTasks(0);
      notify(`Cleared ${res.removed ?? 0} task record(s).`, 'success');
      await loadTasks(true);
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Failed to clear tasks', 'error');
    } finally {
      setClearing(false);
    }
  };

  const stats = useMemo(() => {
    let done = 0;
    let run = 0;
    let queued = 0;
    let failed = 0;
    for (const t of tasks) {
      const n = normalizeTaskStatus(t.status);
      if (n === 'succeeded') done++;
      else if (n === 'processing') run++;
      else if (n === 'queued') queued++;
      else if (n === 'failed') failed++;
    }
    return { total: tasks.length, done, run, queued, failed };
  }, [tasks]);

  const hasFilters = Boolean(search.trim() || statusFilter !== 'all' || kindFilter !== 'all' || dateFrom || dateTo);

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    const fromTs = dateFrom ? new Date(`${dateFrom}T00:00:00`).getTime() / 1000 : 0;
    const toTs = dateTo ? new Date(`${dateTo}T23:59:59`).getTime() / 1000 : 0;

    const list = tasks.filter((item) => {
      if (statusFilter !== 'all' && normalizeTaskStatus(item.status) !== statusFilter) return false;
      if (kindFilter !== 'all' && (item.kind || '') !== kindFilter) return false;
      if (fromTs && (item.created_at || 0) < fromTs) return false;
      if (toTs && (item.created_at || 0) > toTs) return false;
      if (q) {
        const acctId = item.account || item.account_id || '';
        const acctName = accountLabels[acctId] || item.account_label || '';
        const hay = `${item.id || ''} ${item.prompt || ''} ${acctId} ${acctName} ${item.error || ''}`.toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });

    list.sort((a, b) => {
      const da = a.created_at || 0;
      const db = b.created_at || 0;
      return sortDesc ? db - da : da - db;
    });
    return list;
  }, [tasks, search, statusFilter, kindFilter, dateFrom, dateTo, sortDesc, accountLabels]);

  const totalPages = Math.max(1, Math.ceil(filtered.length / pageSize));
  const safePage = Math.min(page, totalPages);
  const pageSlice = filtered.slice((safePage - 1) * pageSize, safePage * pageSize);

  const resetFilters = () => {
    setSearch('');
    setStatusFilter('all');
    setKindFilter('all');
    setDateFrom('');
    setDateTo('');
    setPage(1);
  };

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Tasks</h1>
          <p className="m2a-page-subtitle">
            Monitor image and video generation jobs, queue vs. execution timing, and outputs.
          </p>
        </div>
        <div className="m2a-actions">
          <Button
            label="Refresh"
            variant="secondary"
            size="sm"
            icon={<RefreshCw size={14} />}
            isLoading={loading}
            onClick={() => loadTasks()}
          />
          <Button
            label="Clear History"
            variant="destructive"
            size="sm"
            icon={<Trash2 size={14} />}
            isLoading={clearing}
            isDisabled={tasks.length === 0}
            onClick={handleClear}
          />
        </div>
      </div>

      <div className="m2a-metrics-strip">
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Total Tasks</span>
          <span className="m2a-metric-value">{stats.total}</span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Completed</span>
          <span className="m2a-metric-value">{stats.done}</span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Processing / Queued</span>
          <span className="m2a-metric-value">
            {stats.run} / {stats.queued}
          </span>
        </div>
        <div className="m2a-metric-cell">
          <span className="m2a-metric-label">Failed</span>
          <span className="m2a-metric-value">{stats.failed}</span>
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-filter-bar">
          <input
            type="text"
            className="m2a-input-inline"
            style={{ flex: '1 1 200px', minWidth: 160 }}
            placeholder="Search task ID, prompt, account, error..."
            value={search}
            onChange={(e) => {
              setSearch(e.target.value);
              setPage(1);
            }}
          />
          <select
            className="m2a-select"
            style={{ height: 34 }}
            value={statusFilter}
            onChange={(e) => {
              setStatusFilter(e.target.value as StatusFilter);
              setPage(1);
            }}
            aria-label="Filter by status"
          >
            <option value="all">Status: All</option>
            <option value="succeeded">Completed</option>
            <option value="processing">Processing</option>
            <option value="queued">Queued</option>
            <option value="failed">Failed</option>
          </select>
          <select
            className="m2a-select"
            style={{ height: 34 }}
            value={kindFilter}
            onChange={(e) => {
              setKindFilter(e.target.value as KindFilter);
              setPage(1);
            }}
            aria-label="Filter by kind"
          >
            <option value="all">Kind: All</option>
            <option value="image">Image</option>
            <option value="video">Video</option>
          </select>
          <input
            type="date"
            className="m2a-input-inline"
            value={dateFrom}
            onChange={(e) => {
              setDateFrom(e.target.value);
              setPage(1);
            }}
            aria-label="From date"
          />
          <span className="m2a-muted">—</span>
          <input
            type="date"
            className="m2a-input-inline"
            value={dateTo}
            onChange={(e) => {
              setDateTo(e.target.value);
              setPage(1);
            }}
            aria-label="To date"
          />
          {hasFilters && <Button label="Reset" variant="ghost" size="sm" onClick={resetFilters} />}
        </div>

        {pageSlice.length === 0 && !loading ? (
          <EmptyState
            icon={<ListChecks size={28} />}
            title={tasks.length === 0 ? 'No tasks found' : 'No matching tasks'}
            description={
              tasks.length === 0
                ? 'Generation jobs created via /v1/images or /v1/videos will appear here.'
                : 'Try adjusting or clearing your search and date filters.'
            }
          />
        ) : (
          <div className="m2a-table-wrap">
            <table className="m2a-table">
              <thead>
                <tr>
                  <th>Task ID</th>
                  <th>Kind</th>
                  <th>Prompt / Result</th>
                  <th>Status</th>
                  <th>Duration</th>
                  <th>
                    <button
                      type="button"
                      onClick={() => {
                        setSortDesc((v) => !v);
                        setPage(1);
                      }}
                      style={{
                        background: 'none',
                        border: 'none',
                        padding: 0,
                        font: 'inherit',
                        color: 'inherit',
                        cursor: 'pointer',
                        display: 'inline-flex',
                        alignItems: 'center',
                        gap: 4,
                        textTransform: 'uppercase',
                      }}
                    >
                      <span>Created</span>
                      <ArrowUpDown size={12} />
                      <span>{sortDesc ? '↓' : '↑'}</span>
                    </button>
                  </th>
                  <th style={{ textAlign: 'right' }}>Actions</th>
                </tr>
              </thead>
              <tbody>
                {pageSlice.map((task) => {
                  const norm = normalizeTaskStatus(task.status);
                  const dotVariant =
                    norm === 'succeeded' ? 'success' : norm === 'failed' ? 'error' : 'warning';
                  const mediaLink = task.result?.url || task.media_url || task.url;
                  const resultBytes = task.result?.bytes;
                  const acctId = task.account || task.account_id;
                  const acctLabel = (acctId && accountLabels[acctId]) || task.account_label;

                  return (
                    <tr key={task.id}>
                      <td>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                          <span className="m2a-mono" style={{ fontSize: 12 }} title={task.id}>
                            {truncate(task.id, 22)}
                          </span>
                          {acctId && (
                            <span className="m2a-muted" style={{ fontSize: 11 }}>
                              {acctLabel ? `${acctLabel} (${acctId})` : acctId}
                              {task.attempt ? ` · #${task.attempt}` : ''}
                            </span>
                          )}
                        </div>
                      </td>
                      <td>
                        <span className="m2a-tag">{task.kind || task.model || '—'}</span>
                      </td>
                      <td style={{ maxWidth: 360 }}>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 2 }}>
                          <span title={task.prompt}>{truncate(task.prompt || '—', 72)}</span>
                          {mediaLink && (
                            <span className="m2a-muted" style={{ fontSize: 11.5 }}>
                              <a
                                href={mediaLink}
                                target="_blank"
                                rel="noreferrer"
                                style={{ color: 'var(--color-accent)', textDecoration: 'none' }}
                              >
                                View output ↗
                              </a>
                              {resultBytes ? ` · ${formatBytes(resultBytes)}` : ''}
                            </span>
                          )}
                          {task.error && (
                            <span className="m2a-error-text" style={{ fontSize: 11.5 }} title={task.error}>
                              {truncate(task.error, 88)}
                            </span>
                          )}
                        </div>
                      </td>
                      <td>
                        <StatusDot variant={dotVariant} label={task.status || norm} />
                      </td>
                      <td>
                        <span className="m2a-mono m2a-muted" style={{ fontSize: 11.5 }}>
                          {formatTaskDuration(task)}
                        </span>
                      </td>
                      <td title={formatTimestamp(task.created_at)}>
                        <span className="m2a-muted">{formatRelativeTime(task.created_at)}</span>
                      </td>
                      <td style={{ textAlign: 'right', whiteSpace: 'nowrap' }}>
                        <div className="m2a-row" style={{ justifyContent: 'flex-end', gap: 4 }}>
                          {mediaLink && (
                            <a
                              href={mediaLink}
                              target="_blank"
                              rel="noreferrer"
                              style={{ color: 'var(--color-text-secondary)', display: 'inline-flex', padding: 6 }}
                              title="Open output"
                            >
                              <ExternalLink size={14} />
                            </a>
                          )}
                          <Button
                            label="Delete task"
                            variant="ghost"
                            size="sm"
                            isIconOnly
                            icon={<Trash2 size={14} />}
                            onClick={() => handleDelete(task.id)}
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

        <div className="m2a-pager">
          <span>
            {hasFilters
              ? `Showing ${filtered.length} of ${tasks.length} tasks`
              : `${tasks.length} tasks total`}
            {totalPages > 1 ? ` · Page ${safePage} / ${totalPages}` : ''}
          </span>
          <div className="m2a-row" style={{ gap: 6 }}>
            <Button
              label="Prev"
              variant="secondary"
              size="sm"
              isDisabled={safePage <= 1}
              onClick={() => setPage((p) => Math.max(1, p - 1))}
            />
            <Button
              label="Next"
              variant="secondary"
              size="sm"
              isDisabled={safePage >= totalPages}
              onClick={() => setPage((p) => Math.min(totalPages, p + 1))}
            />
            <select
              className="m2a-select"
              style={{ height: 32 }}
              value={pageSize}
              onChange={(e) => {
                setPageSize(Number(e.target.value) || 20);
                setPage(1);
              }}
              aria-label="Tasks per page"
            >
              <option value={10}>10 / page</option>
              <option value={20}>20 / page</option>
              <option value={50}>50 / page</option>
            </select>
          </div>
        </div>
      </div>
    </div>
  );
}
