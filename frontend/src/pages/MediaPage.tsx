import { useCallback, useEffect, useState } from 'react';
import { Button } from '@astryxdesign/core/Button';
import { CheckboxInput } from '@astryxdesign/core/CheckboxInput';
import { Dialog, DialogHeader } from '@astryxdesign/core/Dialog';
import { RefreshCw, Trash2, Copy, ExternalLink, Images, Film, Download, Play, CheckSquare } from 'lucide-react';
import { api } from '../lib/api';
import { formatBytes, formatRelativeTime, truncate } from '../lib/format';
import type { MediaItem } from '../lib/types';
import { useToast } from '../components/Toast';
import { EmptyState } from '../components/EmptyState';

type MediaFilter = 'all' | 'image' | 'video';

function isVideoItem(item: MediaItem): boolean {
  if (item.kind === 'video') return true;
  if (item.mime_type?.startsWith('video/')) return true;
  return /\.(mp4|webm|mov|mkv)$/i.test(item.name);
}

export function MediaPage() {
  const { notify } = useToast();

  const [items, setItems] = useState<MediaItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [filter, setFilter] = useState<MediaFilter>('all');
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [deleting, setDeleting] = useState(false);
  const [preview, setPreview] = useState<MediaItem | null>(null);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(24);

  const loadMedia = useCallback(async () => {
    setLoading(true);
    try {
      const list = await api.listMedia();
      setItems(list);
      const validNames = new Set(list.map((m) => m.name));
      setSelected((prev) => new Set(Array.from(prev).filter((n) => validNames.has(n))));
    } catch {
      // auth handled by AppShell
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    loadMedia();
  }, [loadMedia]);

  const filtered = items.filter((item) => {
    if (filter === 'all') return true;
    const vid = isVideoItem(item);
    return filter === 'video' ? vid : !vid;
  });

  const totalPages = Math.max(1, Math.ceil(filtered.length / pageSize));
  const safePage = Math.min(page, totalPages);
  const pageSlice = filtered.slice((safePage - 1) * pageSize, safePage * pageSize);

  const allFilteredSelected = filtered.length > 0 && filtered.every((m) => selected.has(m.name));

  const toggleSelect = (name: string, checked: boolean) => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (checked) next.add(name);
      else next.delete(name);
      return next;
    });
  };

  const toggleSelectAll = () => {
    if (filtered.length === 0) return;
    setSelected((prev) => {
      const next = new Set(prev);
      if (allFilteredSelected) {
        filtered.forEach((m) => next.delete(m.name));
      } else {
        filtered.forEach((m) => next.add(m.name));
      }
      return next;
    });
  };

  const handleBatchDelete = async () => {
    if (selected.size === 0) return;
    if (!window.confirm(`Permanently delete ${selected.size} selected media file(s)?`)) return;
    setDeleting(true);
    try {
      const res = await api.deleteMediaBatch(Array.from(selected));
      notify(`Deleted ${res.removed ?? selected.size} file(s).`, 'success');
      setSelected(new Set());
      await loadMedia();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Batch delete failed', 'error');
    } finally {
      setDeleting(false);
    }
  };

  const handleDeleteSingle = async (item: MediaItem) => {
    if (!window.confirm(`Delete "${item.name}"? This cannot be undone.`)) return;
    try {
      await api.deleteSingleMedia(item.name);
      notify(`Deleted ${item.name}.`, 'success');
      if (preview?.name === item.name) setPreview(null);
      await loadMedia();
    } catch (err) {
      notify(err instanceof Error ? err.message : 'Delete failed', 'error');
    }
  };

  const handleCopyUrl = async (item: MediaItem) => {
    const full = new URL(item.url || `/v1/media/${encodeURIComponent(item.name)}`, window.location.origin).toString();
    try {
      await navigator.clipboard.writeText(full);
      notify('Media URL copied.', 'success');
    } catch {
      notify('Failed to copy URL.', 'error');
    }
  };

  return (
    <div className="m2a-stack" style={{ gap: 20 }}>
      <div className="m2a-page-header">
        <div>
          <h1 className="m2a-page-title">Media Library</h1>
          <p className="m2a-page-subtitle">
            Browse, preview, download, and clean up generated images and videos stored on the server.
          </p>
        </div>
        <div className="m2a-actions">
          {filtered.length > 0 && (
            <Button
              label={allFilteredSelected ? 'Deselect All' : 'Select All'}
              variant="secondary"
              size="sm"
              icon={<CheckSquare size={14} />}
              onClick={toggleSelectAll}
            />
          )}
          {selected.size > 0 && (
            <Button
              label={`Delete Selected (${selected.size})`}
              variant="destructive"
              size="sm"
              icon={<Trash2 size={14} />}
              isLoading={deleting}
              onClick={handleBatchDelete}
            />
          )}
          <Button
            label="Refresh"
            variant="secondary"
            size="sm"
            icon={<RefreshCw size={14} />}
            isLoading={loading}
            onClick={loadMedia}
          />
        </div>
      </div>

      <div className="m2a-panel">
        <div className="m2a-panel-header">
          <div className="m2a-row" style={{ gap: 6 }}>
            {(['all', 'image', 'video'] as MediaFilter[]).map((key) => (
              <Button
                key={key}
                label={key === 'all' ? `All (${items.length})` : key === 'image' ? 'Images' : 'Videos'}
                variant={filter === key ? 'primary' : 'ghost'}
                size="sm"
                onClick={() => {
                  setFilter(key);
                  setPage(1);
                }}
              />
            ))}
          </div>
          <span className="m2a-muted">{filtered.length} files</span>
        </div>

        <div className="m2a-panel-body">
          {pageSlice.length === 0 && !loading ? (
            <EmptyState
              icon={<Images size={28} />}
              title="No media files"
              description="Generated images and videos will appear here once created."
            />
          ) : (
            <div className="m2a-media-grid">
              {pageSlice.map((item) => {
                const isVid = isVideoItem(item);
                const mediaUrl = item.url || `/v1/media/${encodeURIComponent(item.name)}`;
                const thumbUrl = item.thumbnail_url || (isVid ? `/v1/media/${encodeURIComponent(item.name)}/thumbnail` : mediaUrl);
                const fileBytes = item.bytes ?? item.size;
                const isSelected = selected.has(item.name);

                return (
                  <div key={item.name} className={`m2a-media-card${isSelected ? ' selected' : ''}`}>
                    <div className="m2a-media-thumb" onClick={() => setPreview(item)}>
                      {isVid ? (
                        <>
                          {thumbUrl && (
                            <img
                              src={thumbUrl}
                              alt={item.name}
                              loading="lazy"
                              decoding="async"
                              onError={(e) => {
                                e.currentTarget.style.display = 'none';
                              }}
                            />
                          )}
                          <span className="m2a-play-badge" aria-hidden="true">
                            <Play size={16} fill="currentColor" />
                          </span>
                          <span className="m2a-kind-pill">Video</span>
                        </>
                      ) : (
                        <>
                          <img src={mediaUrl} alt={item.name} loading="lazy" decoding="async" />
                          <span className="m2a-kind-pill">Image</span>
                        </>
                      )}
                    </div>

                    <div className="m2a-media-meta">
                      <div className="m2a-row" style={{ gap: 6, minWidth: 0, flex: 1 }}>
                        <CheckboxInput
                          label={`Select ${item.name}`}
                          isLabelHidden
                          value={isSelected}
                          onChange={(checked) => toggleSelect(item.name, checked)}
                        />
                        <div style={{ minWidth: 0, flex: 1 }}>
                          <div
                            className="m2a-mono"
                            style={{ fontSize: 11.5, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                            title={item.name}
                          >
                            {truncate(item.name, 18)}
                          </div>
                          <div className="m2a-muted" style={{ fontSize: 11, display: 'flex', alignItems: 'center', gap: 4 }}>
                            {isVid && <Film size={11} />}
                            <span>{formatBytes(fileBytes)}</span>
                          </div>
                        </div>
                      </div>
                      <div className="m2a-row" style={{ gap: 2, flexWrap: 'nowrap' }}>
                        <a
                          href={mediaUrl}
                          download
                          style={{ color: 'var(--color-text-secondary)', display: 'inline-flex', padding: 5 }}
                          title="Download"
                          aria-label={`Download ${item.name}`}
                        >
                          <Download size={13} />
                        </a>
                        <Button
                          label="Copy URL"
                          variant="ghost"
                          size="sm"
                          isIconOnly
                          icon={<Copy size={13} />}
                          onClick={() => handleCopyUrl(item)}
                        />
                      </div>
                    </div>
                  </div>
                );
              })}
            </div>
          )}
        </div>

        <div className="m2a-pager">
          <span>
            {filter === 'all' ? `${filtered.length} files total` : `Showing ${filtered.length} of ${items.length} files`}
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
                setPageSize(Number(e.target.value) || 24);
                setPage(1);
              }}
              aria-label="Files per page"
            >
              <option value={12}>12 / page</option>
              <option value={24}>24 / page</option>
              <option value={48}>48 / page</option>
            </select>
          </div>
        </div>
      </div>

      <Dialog isOpen={Boolean(preview)} onOpenChange={(open) => !open && setPreview(null)} width={680} padding={4}>
        <DialogHeader
          title={preview?.name || 'Preview'}
          subtitle={
            preview
              ? `${formatBytes(preview.bytes ?? preview.size)} · ${formatRelativeTime(preview.mtime ?? preview.created_at)}`
              : undefined
          }
          onOpenChange={(open) => !open && setPreview(null)}
          hasDivider
        />
        {preview && (
          <div className="m2a-stack" style={{ marginTop: 14 }}>
            <div
              style={{
                borderRadius: 6,
                overflow: 'hidden',
                background: 'var(--color-background-muted)',
                border: '1px solid var(--color-border)',
                maxHeight: '60vh',
                display: 'flex',
                justifyContent: 'center',
              }}
            >
              {isVideoItem(preview) ? (
                <video
                  src={preview.url || `/v1/media/${encodeURIComponent(preview.name)}`}
                  controls
                  playsInline
                  autoPlay
                  style={{ maxWidth: '100%', maxHeight: '60vh' }}
                />
              ) : (
                <img
                  src={preview.url || `/v1/media/${encodeURIComponent(preview.name)}`}
                  alt={preview.name}
                  style={{ maxWidth: '100%', maxHeight: '60vh', objectFit: 'contain' }}
                />
              )}
            </div>
            <div className="m2a-row" style={{ justifyContent: 'space-between' }}>
              <Button
                label="Delete"
                variant="destructive"
                size="sm"
                icon={<Trash2 size={13} />}
                onClick={() => handleDeleteSingle(preview)}
              />
              <div className="m2a-row">
                <Button
                  label="Copy URL"
                  variant="secondary"
                  size="sm"
                  icon={<Copy size={13} />}
                  onClick={() => handleCopyUrl(preview)}
                />
                <a
                  href={preview.url || `/v1/media/${encodeURIComponent(preview.name)}`}
                  download
                  style={{ textDecoration: 'none' }}
                >
                  <Button label="Download" variant="secondary" size="sm" icon={<Download size={13} />} />
                </a>
                <a
                  href={preview.url || `/v1/media/${encodeURIComponent(preview.name)}`}
                  target="_blank"
                  rel="noreferrer"
                  style={{ textDecoration: 'none' }}
                >
                  <Button label="Open Raw" variant="primary" size="sm" icon={<ExternalLink size={13} />} />
                </a>
              </div>
            </div>
          </div>
        )}
      </Dialog>
    </div>
  );
}
