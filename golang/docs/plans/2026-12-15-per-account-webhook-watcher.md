# Muse2API (Go) — Per-Account Webhook Watcher Implementation Plan

Date: 2026-12-15
Target: `muse2api/golang/` + `muse2api/admin.html` (branch `my-fork`)

## Goal

Enable each Muse.ai account configured in Muse2API to push real-time outbound HTTP webhooks (e.g., to WA-Bot `/webhook/<path>`) whenever:
1. **`message.created`** — Muse.ai sends a proactive/unsolicited assistant message (e.g., scheduled/background task result) OR replies to a message sent directly via the Muse.ai web UI on any thread.
2. **`approval.requested`** — Muse.ai requests a new egress/connector approval (`egress.approvals`), so downstream bots (like WA-Bot) can notify the user and call `/v1/approvals/decide`.

Replies to turns triggered via `POST /v1/chat/completions` are suppressed automatically so API clients (like WA-Bot) never receive duplicate messages.

---

## Verified Muse.ai HatchRpc Protocol (Live Probe 2026-12-15)

Live read-only inspection on the active account confirmed:
- `rpc.onEvent(eventName, handler)` is exposed on the React `HatchRpc` context.
- `rpc.sendRequest("sessions.list", {limit: 20})` returns all threads with:
  - `session_id` (= `thread_id`), `title`, `status` (`completed`, etc.), `updated_at_ms`, `snippet`, `unread_count`, `archived`.
- `rpc.sendRequest("chat.history", {session_id: tid, limit: 5})` returns `chat_events[]` with:
  - `event_name: "message.assistant"`
  - `message_id` (stable unique ID for exact deduplication)
  - `display_text` (full, clean Markdown)
  - `display_text_ready: true`
  - `display_text_updated_at_ms`
  - `chat_context.chat_id` (= `thread_id`)
- `rpc.sendRequest("egress.approvals", {})` returns all globally pending approvals (`pending[]`) with `approval_id`, `thread_id`, `display_name`, `action_label`, `rich_explanation`, `decision_options`, `message_revision`, etc.

Because all three RPCs run over the existing HatchRpc WebSocket without navigating the browser page, a single persistent watcher tab per webhook-enabled account can monitor **all** threads and approvals simultaneously with negligible CPU overhead.

---

## Architecture & Changes

### 1. Account Storage Schema (`golang/internal/store/store.go`)
Add lossless `webhook` object per account in `accounts.json`:
```json
"webhook": {
  "enabled": false,
  "url": "",
  "secret": "",
  "events": ["message.created", "approval.requested"],
  "poll_interval_sec": 5
}
```
- Helper methods on `Store` / `webhook` package to normalize, validate (HTTP/HTTPS URL, clamp `poll_interval_sec` between `3` and `60`, default `5`), and persist `webhook` config atomically via `UpdateAccount`.
- Never log `secret` in plaintext.

### 2. HatchRpc Read Helpers (`golang/internal/engine/rpc.go`)
Add two clean read-only methods on `WorkerSession`:
- `ListSessionsOnCurrentPage(ctx, limit, timeout) ([]SessionSummary, error)` calling `sessions.list`.
- `GetChatHistoryOnCurrentPage(ctx, sessionID, limit, timeout) ([]ChatHistoryEvent, error)` calling `chat.history`.
- Reuse existing `ListPendingApprovalsOnCurrentPage(ctx, timeout)` for `egress.approvals`.

### 3. Webhook Dispatcher & Per-Account Watcher (`golang/internal/webhook/`)
Create a focused package `golang/internal/webhook/`:
- **`types.go`**: `Config`, `Payload`, `WatcherStatus`, event constants (`message.created`, `approval.requested`, `webhook.test`).
- **`dispatcher.go`**:
  - HTTP `POST` with `Content-Type: application/json`, `User-Agent: muse2api-webhook/1.0`, `X-Muse2API-Event: <event>`, and `X-Webhook-Secret: <secret>` (if non-empty, matching WA-Bot's webhook secret check).
  - Bounded timeout (10s) and 3-attempt exponential backoff (1s, 3s, 7s) on network / 5xx errors; never retry 4xx.
  - Non-blocking delivery queue per account so slow webhook receivers never stall polling.
- **`watcher.go` (`Manager`)**:
  - Manages one background goroutine + persistent `WorkerSession` per enabled account whose `webhook.enabled && webhook.url != ""`.
  - **Initial baseline (no historical spam):** On watcher start, snapshots current `session_id -> updated_at_ms`, latest `message_id`s, and currently pending `approval_id`s without emitting webhooks.
  - **Loop:** Every `poll_interval_sec` (default 5s):
    1. Ensures page & live HatchRpc WS (`EnsurePage` + `WaitWSReady`), re-using refreshed cookies from `Store`.
    2. If `message.created` enabled: calls `sessions.list` (limit 25). For any thread whose `updated_at_ms > lastSeenUpdatedAt` and `status == "completed"`, calls `chat.history` (limit 5) and inspects new `event_name == "message.assistant"` items with `display_text_ready == true` and unseen `message_id`.
    3. **API-originated suppression:** Before dispatching `message.created`, checks `SuppressTracker`. Whenever `handlers_chat.go` starts/finishes a `/v1/chat/completions` turn on `(account_id, thread_id)`, it marks that thread as active/recently-API-handled (e.g. matching normalized text prefix or timestamp window + recording the returned `message_id`), preventing double delivery to WA-Bot.
    4. If `approval.requested` enabled: calls `egress.approvals` and dispatches any unseen `approval_id`.
    5. Persists bounded seen-ID ring buffer in memory (capped at 500 IDs per account) to avoid unbounded RAM growth.
  - **Reconcile on config change:** Calling `Manager.Reconcile()` immediately starts newly enabled watchers, restarts changed ones, and cleanly closes tabs (`sess.Close()`) for disabled/deleted accounts.
  - **Graceful shutdown:** Cancels all watchers and closes sessions on server shutdown.

### 4. Webhook Payload Contract
**`message.created`:**
```json
{
  "event": "message.created",
  "account_id": "3507cc8fa0ef",
  "account_label": "akukatiga-muse",
  "thread_id": "9d33a76b-39d4-4a7b-8fd0-e8d7b24f3c47",
  "thread_title": "nadIF",
  "message_id": "assistant-msg-...",
  "role": "assistant",
  "content": "Full clean Markdown text...",
  "timestamp": 1797305608
}
```
**`approval.requested`:**
```json
{
  "event": "approval.requested",
  "account_id": "3507cc8fa0ef",
  "account_label": "akukatiga-muse",
  "thread_id": "9d33a76b-39d4-4a7b-8fd0-e8d7b24f3c47",
  "approval": {
    "approval_id": "...",
    "display_name": "...",
    "action_label": "...",
    "approval_phrase": "...",
    "rich_explanation": "...",
    "payload_preview": "...",
    "reason": "...",
    "decision_options": ["allow_once", "deny"],
    "message_revision": 1,
    "requested_at_ms": 1797305608692,
    "request_expires_at_ms": 1797306208692
  },
  "timestamp": 1797305608
}
```

### 5. Admin API & Server Wiring (`golang/internal/api/`)
- Wire `webhook.Manager` into `Server` (`server.go`, `cmd/muse2api/main.go`).
- Hook `handlers_chat.go` (`handleChatCompletions`) to register API-originated turns with `webhook.Manager.MarkAPITurn(...)` (both before send and after completion with `thread_id` + emitted text hash) for reliable anti-duplication.
- Add Admin endpoints in `handlers_admin.go` + `server.go`:
  - `POST /admin/accounts/{id}/webhook` — update per-account webhook config and call `Reconcile()`.
  - `POST /admin/accounts/{id}/webhook/test` — fire a synchronous `webhook.test` POST and return HTTP status + latency + error (if any).
  - `GET /admin/webhooks/status` — return runtime status per account (`running`, `connected`, `last_poll_at`, `last_event_at`, `last_error`, `delivered_count`).

### 6. Admin Web UI (`admin.html`)
- Add a compact **Webhook** button/badge on each account row/card (showing active/inactive state).
- Add a clean **Webhook Settings Modal** per account:
  - Toggle: Enable Webhook
  - Input: Webhook URL (e.g., `http://.../webhook/muse-events`)
  - Input: Secret (`X-Webhook-Secret`, password-masked with show toggle)
  - Checkboxes: `message.created` (Pesan proaktif / web), `approval.requested` (Permintaan approval)
  - Input: Poll interval (seconds, default `5`)
  - Actions: **Test Webhook** (shows live status code/response) and **Save**.

---

## Verification Plan
1. Unit tests (`golang/internal/webhook/watcher_test.go`):
   - Baseline snapshot does not fire historical messages/approvals.
   - New `message.assistant` with `display_text_ready: true` fires `message.created` once (deduped by `message_id`).
   - API-originated turn on the same `(account_id, thread_id)` is suppressed and does not double-fire.
   - New pending approval fires `approval.requested` once (deduped by `approval_id`).
   - Dispatcher sends `X-Webhook-Secret`, retries on 5xx, and does not retry on 4xx.
   - Admin API handlers test save/test/status endpoints.
2. Run `go vet ./...`, `go build ./...`, and `go test -race ./...`.
3. Rebuild & restart `muse2api-go`, verify Admin UI modal + `POST /admin/accounts/{id}/webhook/test` against WA-Bot.
