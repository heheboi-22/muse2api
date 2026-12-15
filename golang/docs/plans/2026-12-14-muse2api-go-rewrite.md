# Rencana Teknis Rewrite 1:1 Backend `muse2api` (Python → Go)

- **Tanggal**: 2026-12-14
- **Repo / Branch**: `muse2api` — branch `my-fork` (remote `fork` → `heheboi-22/muse2api`)
- **Baseline Python Audited**: `muse2api` v1.6.15 (`app.py` 3813L, `engine.py` 3549L, `store.py` 421L, `proxy.py` 261L, `config.py` 173L, `thumbnails.py` 79L, `cdp.py` 74L, `generation_timing.py` 62L, `Dockerfile`, `docker-compose.yml`, `web/js/*.js`)
- **Target Lokasi Go**: `muse2api/golang/`
- **Target Stack**: Go 1.23+, `CGO_ENABLED=0`, `net/http` stdlib (atau `github.com/go-chi/chi/v5`), custom CDP via `github.com/coder/websocket` (tanpa `chromedp`/`go-rod/rod`)
- **Prinsip Utama**: **100% 1:1 Drop-in Replacement** — identik pada semua HTTP endpoint, schema JSON, SSE framing, status code, error envelope, response header, serta kompatibel baca-tulis 100% pada volume `/app/data` yang sudah ada. Frontend `admin.html` dan `extension/` tidak diubah.

---

## 1. Ringkasan Arsitektur & Pemetaan 1:1 (Python → Go)

### 1.1 Struktur Direktori `muse2api/golang/`

```text
muse2api/golang/
├── cmd/
│   └── muse2api/
│       └── main.go                  # Entrypoint, wiring, signal shutdown, startup/daemon
├── docs/
│   └── plans/
│       └── 2026-12-14-muse2api-go-rewrite.md
├── internal/
│   ├── api/
│   │   ├── server.go                # HTTP router, CORS, Auth, OpenAI vs FastAPI error envelope
│   │   ├── models.go                # MODELS, MODEL_ALIASES, resolve_model, request/response DTOs
│   │   ├── prompts.go               # build_*_prompt, chat_images, tool protocol, estimate_tokens, paceText
│   │   ├── concurrency.go           # ConcurrencyLock, AccountPoolManager, _run_generation*, hedge, LRU thread->acc
│   │   ├── handlers_chat.go         # /v1/chat/completions, /v1/responses, /v1/messages
│   │   ├── handlers_media.go        # /v1/images/*, /v1/videos/*, /v1/media/*
│   │   ├── handlers_rpc.go          # /v1/threads/{id}/rename, /v1/approvals, /v1/approvals/decide
│   │   ├── handlers_admin.go        # /, /admin, /healthz, /readyz, /v1/models, seluruh /admin/*
│   │   └── daemon.go                # startup recovery, keepalive 15m loop, warmup, storage cleanup, updater/git
│   ├── cdp/
│   │   └── cdp.go                   # Custom WebSocket CDP client (github.com/coder/websocket) + http_json
│   ├── config/
│   │   └── config.go                # Env vars, .env loader/atomic writer, Chromium auto-detect
│   ├── engine/
│   │   ├── engine.go                # MuseEngine lifecycle (Chromium proc, Browser CDP, WorkerSession)
│   │   ├── errors.go                # Typed sentinel/struct errors (Auth, Gen, Proxy, SessionUnavailable, Refusal, Busy, RefSafety, Cancelled)
│   │   ├── session.go               # HTTP dual-layer renew (One-Tap 30d/90d + /api/session + /vm/wake), Set-Cookie harvester, CDP cookie sync
│   │   ├── media_ref.go             # MIME sniff, MP4/WebM duration parser, SSRF-safe public fetch, DOM.setFileInputFiles upload
│   │   ├── chat.go                  # _wait_ws_ready, reset_thread, _send, _poll_chat, _compute_stream_delta, chat_stream, chat image extraction
│   │   ├── generate.go              # generate, _wait_attachment, video viewer (#81/#82), builtin option, full-image viewer (#62), extract_bytes, download fallback
│   │   ├── quota.go                 # Settings panel clicker & EN/ZH-TW/ZH-CN usage parser
│   │   ├── rpc.go                   # React Fiber HatchRpc discovery, session.rename, egress.approvals, egress.approval.decide
│   │   └── js_snippets.go           # Konstanta JS verbatim dari engine.py
│   ├── proxy/
│   │   ├── proxy.go                 # normalize_server, split_proxy_url, public_proxy, http.Transport helper
│   │   ├── relay.go                 # Loopback HTTPProxyRelay (HTTP CONNECT/plain + SOCKS5 upstream, never direct)
│   │   └── socks5.go                # Pure-Go RFC 1928 SOCKS5/SOCKS5h dialer (tanpa CGO)
│   ├── store/
│   │   ├── store.go                 # JSON atomic store (accounts.json, tasks.json) dengan lossless extra-field preservation
│   │   └── cookies.go               # ESSENTIAL_COOKIES, EPHEMERAL_AUTH_COOKIES, clean_auth_cookies, account_expiry, needs_one_tap_renewal
│   ├── thumbnails/
│   │   └── thumbnails.go            # On-demand ffmpeg video thumbnailer (bounded sem=2, 32 striped locks, sha256 cache key)
│   └── timing/
│       ├── queue_policy.go          # QueueSettings & QueuePolicy (generation-queue.json, atomic+fsync)
│       └── timing.go                # TaskTiming (queued, acquired, account, error, finish)
├── Dockerfile                       # Multi-stage Go 1.23 builder + debian:bookworm-slim + Chromium + ffmpeg + fonts + tini
├── docker-compose.yml               # Side-by-side Go container di port 18611 (melawan Python 18610)
├── go.mod
└── go.sum
```

### 1.2 Tabel Pemetaan File Python → Go

| File Python | Package / File Go | Tanggung Jawab Utama & Catatan Porting |
|---|---|---|
| `config.py` | `internal/config/config.go` | Load `.env` (tanpa menimpa OS env), parse seluruh env var, `_detect_chromium()`, helper path (`data/`, `media/`, `downloads/`, `profile_dir`, `accounts.json`, `tasks.json`), atomic `_persist_env()`. |
| `proxy.py` | `internal/proxy/{proxy,relay,socks5}.go` | Validasi & normalisasi URL proxy (`http`/`socks5`/`socks5h`), loopback `HTTPProxyRelay` untuk Chromium & HTTP client SOCKS5, zero credential logging, fail-closed `502 Bad Gateway` (tidak pernah fallback direct). |
| `store.py` | `internal/store/{store,cookies}.go` | RWMutex-protected JSON store untuk `accounts.json` & `tasks.json`, atomic temp-file rename, progress disk-write throttle (`>=10` delta atau `>=3s`), perhitungan `account_expiry`, `needs_one_tap_renewal`, `pick_account` least-recently-used + exclude busy. |
| `generation_timing.py` | `internal/timing/{queue_policy,timing}.go` | `generation-queue.json` (`queue_timeout` 0..86400, default 3600, atomic+fsync) & `TaskTiming` tracker (`elapsed`, `queue_elapsed`, `total_elapsed`). |
| `thumbnails.py` | `internal/thumbnails/thumbnails.go` | Ekstraksi 1 frame JPEG via `ffmpeg` (`-protocol_whitelist file`, scale max `480x300`, `-q:v 5`, timeout 20s), max 2 worker konkuren, 32 striped mutex berdasarkan `sha256(name)`, cache filename `<sha256>-<mtime_ns_hex>-<ctime_ns_hex>-<size_hex>.jpg`. |
| `cdp.py` | `internal/cdp/cdp.go` | WebSocket client tipis memakai `github.com/coder/websocket`, read limit `256 MiB`, mutex-serialized request/response matching `id`, `JS(ctx, expr, awaitPromise, timeout)`, `Pump`, `Close`, `HTTPJSON`. |
| `engine.py` | `internal/engine/*.go` | Manajemen proses Chromium, **pengganti `threading.local()` berupa `*WorkerSession` eksplisit** (per lease), isolasi `BrowserContext`, One-Tap 30d/90d & `/api/session` + `/vm/wake`, chat streaming, image/video generation, viewer `#62` & `#81/#82`, quota parser, HatchRpc (`session.rename`, `egress.approvals`, `egress.approval.decide`). |
| `app.py` | `cmd/muse2api/main.go` + `internal/api/*.go` | Seluruh ~45 HTTP route, auth middleware, CORS, error formatting, `ConcurrencyLock`, `AccountPoolManager`, video hedge 2-akun saat overload, async image/video task workers, SSE streamers, keepalive daemon 15m, browser warmup, storage cleanup, updater/git endpoints. |
| `Dockerfile` | `golang/Dockerfile` | Multi-stage build: `golang:1.23-bookworm` (`CGO_ENABLED=0`) → `debian:bookworm-slim` + paket apt identik (`chromium`, `ffmpeg`, `fonts-wqy-zenhei`, `fonts-freefont-ttf`, `procps`, `tini`, `curl`, `git`, `ca-certificates`), copy `admin.html`, `extension/`, `tools/`, `version.json` dari repo root. |
| `docker-compose.yml` | `golang/docker-compose.yml` | Build context `..` (root repo `muse2api`), dockerfile `golang/Dockerfile`, port `127.0.0.1:18611:18610`, `init: true`, `shm_size: '2gb'`. |

> **Catatan Arsitektur Penting (Go vs Python `threading.local`)**:
> Di `engine.py`, state per-worker (`page`, `current_acc_id`, `current_context_id`, `proxy_relay`, `proxy_config`, `proxy_snapshot`, `download_dir`) disimpan di `threading.local()`. Di Go, goroutine tidak memiliki thread-local storage. Oleh karena itu, `MuseEngine` hanya memegang shared browser process (`proc`, `browser *cdp.Client`, `startMu`, `activeContexts`, `proxyRelays`, `downloadDirs`, `lastHTTPRenew`), sedangkan setiap operasi yang meminjam akun membuat **`*WorkerSession`** sendiri dan selalu memanggil `defer sess.Close()`. Desain ini 100% bebas data race dan mudah diuji dengan `go test -race`.

---

## 2. Inventaris Lengkap Endpoint & Kontrak I/O

### 2.1 Middleware Global: CORS, Auth & Error Envelope

1. **CORS** (semua route):
   - `Access-Control-Allow-Origin: *`
   - `Access-Control-Allow-Methods: GET, POST, PUT, PATCH, DELETE, OPTIONS`
   - `Access-Control-Allow-Headers: *`
   - `Access-Control-Expose-Headers: *`
   - `Access-Control-Max-Age: 600`
2. **Autentikasi (`auth`)**:
   - Jika `CFG.APIKey == ""`: lolos (`true`).
   - Prioritas ekstraksi token: header `x-api-key` (trimmed) lebih dulu; jika kosong, `Authorization` dengan prefix case-insensitive `bearer ` (ambil token setelah spasi pertama, trimmed).
   - Jika tidak cocok dengan `CFG.APIKey`: HTTP `401` dengan pesan `"API key 无效或缺失 (需提供 x-api-key 或 Authorization: Bearer)"`.
   - **Route TANPA auth** (publik):
     - `GET /`, `GET /admin`
     - `GET /healthz`, `GET /readyz`
     - `GET /v1/media/{name}`, `GET /v1/media/{name}/thumbnail`
     - `GET /admin/cookie-helper`, `GET /admin/extension`, `GET /admin/extension/files`
     - `GET /admin/update/check`, `GET /admin/repo/status`
3. **Format Error Response (WAJIB 1:1)**:
   - **Path diawali `/v1/`** → OpenAI error envelope:
     ```json
     {"error": {"message": "<detail>", "type": "<err_type>", "param": null, "code": <status_code>}}
     ```
     Pemetaan `_err_type(status)`: `404` → `"not_found_error"`, `429` → `"rate_limit_error"`, `>=500` → `"server_error"`, lainnya → `"invalid_request_error"`.
   - **Path TIDAK diawali `/v1/`** (semua `/admin/*`, dll) → FastAPI envelope (dipakai `web/js/core.js`!):
     ```json
     {"detail": "<message atau array validation errors>"}
     ```
   - **Sanitasi Validation Error (`422`)**: Jangan pernah meng-echo field `input` atau `ctx` agar kredensial proxy tidak bocor ke response. Untuk `/v1/*`: `message = "请求参数校验失败：" + summary[:400]`.

### 2.2 Health, Frontend & Model Discovery

| Method | Path | Auth | Request | Response & Status Code |
|---|---|---|---|---|
| `GET` | `/` | Tidak | — | `200 text/html; charset=utf-8` — isi `admin.html` dari `BASE_DIR` (fallback HTML minimal jika hilang). Header: `Cache-Control: no-store, no-cache, must-revalidate`, `Pragma: no-cache`. |
| `GET` | `/admin` | Tidak | — | Identik dengan `GET /`. |
| `GET` | `/healthz` | Tidak | — | `200 {"status":"ok","time":<unix_sec>}` (Catatan: `app.py` tidak punya `/health`; `web/js/updater.js` memanggil `/healthz`. Boleh tambah alias `GET /health` jika diperlukan, tetapi `/healthz` dan `/readyz` wajib 1:1). |
| `GET` | `/readyz` | Tidak | — | `200 {"status":"ready"|"no_account","accounts":<enabled_count>,"browser_running":<bool>}`. |
| `GET` | `/v1/models` | Ya | — | `200 {"object":"list","data":[muse-spark, muse-image, muse-video]}` (3 model exact dari `MODELS`). |

> **`MODEL_ALIASES`**: Pertahankan seluruh 37 alias exact dari `app.py` baris 349–373 (`muse-text`, `koda`, `gpt-4o`, `gpt-5-codex`, `claude-sonnet-4`, `deepseek-chat`, `gemini-2.5-pro`, `dall-e-3`, `flux`, `sora-2`, `veo-3`, `kling`, `runway`, dll). `resolve_model(name, default)` mengembalikan `aliases[lower(trim(name))]` atau `lower(trim(name))` atau `default`.

### 2.3 Chat, Responses, Anthropic Messages, Thread Rename & Approvals (`/v1/*`)

| Method | Path | Auth | Request Schema | Response, Header & Status Code |
|---|---|---|---|---|
| `POST` | `/v1/chat/completions` | Ya | `ChatRequest`: `model` (def `"muse-spark"`), `messages[]` (`role`, `content` str/list, `name`, `tool_call_id`, `tool_calls`), `stream` (bool), `temperature`, `max_tokens`, `timeout`, `prompt`, `thread_id`, `account_id`, `thread_title`, `tools`, `tool_choice`, `response_format`, `stream_options`. Abaikan field tak dikenal. | **Non-stream (`200`)**: `{"id":"chatcmpl-<24hex>","object":"chat.completion","created":<ts>,"model":<m>,"choices":[{"index":0,"finish_reason":"stop"|"tool_calls","message":{"role":"assistant","content":<str|null>,"tool_calls"?:[...]}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + field opsional top-level: `thread_id`, `account_id`, `pending_approvals`, `pending_approval` (`[0]`).<br>**Response Headers (non-stream)**: `X-Muse-Thread-Id` (jika ada), `X-Muse-Account-Id` (jika ada), `X-Muse-Pending-Approvals` (`strconv.Itoa(len)` jika ada), `X-Muse2api-Usage: estimated` (jika `MUSE2API_ESTIMATE_USAGE=1`).<br>**Stream (`200 text/event-stream`)**: Header `Cache-Control: no-cache, no-transform`, `X-Accel-Buffering: no`, `Connection: keep-alive` (+ `X-Muse2api-Usage: estimated` jika aktif). Frame 1 langsung `delta: {"role":"assistant"}`; token chunks lewat `_pace_text` (chunk 2 rune, delay 12ms jika `len > 3`); jika `tool_protocol=true` dan `req.tools` ada, buffer awal cek `{`/`[`/` ``` ` lalu parse `tool_calls` (2 frame: id+name lalu arguments, `finish_reason: "tool_calls"`); finish chunk `delta: {}`, `finish_reason: "stop"`; jika `stream_options.include_usage=true`, kirim chunk `choices: []` + `usage`; tutup dengan `data: [DONE]\n\n`. Error mid-stream dikirim sebagai `data: {"error":{"message":...,"type":"auth_error"|"server_error","code":401|502|500}}\n\n`.<br>**Errors**: `400` (messages kosong / invalid image ref / no account), `401` (`MuseAuthError`), `502` (`MuseGenerationError`). |
| `POST` | `/v1/responses` | Ya | `ResponsesRequest`: `model`, `input` (str/list of message/`input_text`/`input_image`/`function_call_output`/`function_call`), `instructions`, `stream`, `max_output_tokens`, `timeout`, `tools`, `store`. | **Non-stream (`200`)**: `{"id":"resp_<24hex>","object":"response","created_at":<ts>,"status":"completed","model":<m>,"output":[{"type":"message","id":"msg_<24hex>","role":"assistant","status":"completed","content":[{"type":"output_text","text":<t>,"annotations":[]}]}],"usage":{"input_tokens":...,"output_tokens":...,"total_tokens":...}}` + `X-Muse2api-Usage` jika aktif.<br>**Stream (`200 text/event-stream`)**: Named SSE events (`event: <name>\ndata: <json>\n\n`): `response.created` → `response.output_item.added` → `response.content_part.added` → N× `response.output_text.delta` → `response.output_text.done` → `response.output_item.done` → `response.completed` (atau `response.failed` saat error). |
| `POST` | `/v1/messages` | Ya | `AnthropicMessagesRequest`: `model` (def `"claude-3-5-sonnet-20241022"`), `messages[]`, `system` (str/list), `max_tokens` (def `4096`), `stream`, `temperature`, `tools`. | **Non-stream (`200`)**: `{"id":"msg_<24hex>","type":"message","role":"assistant","model":<m>,"content":[{"type":"text","text":<t>}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":...,"output_tokens":...}}` + `X-Muse2api-Usage` jika aktif.<br>**Stream (`200 text/event-stream; charset=utf-8`)**: `message_start` → `content_block_start` → N× `content_block_delta` (`text_delta`, via `_pace_text`) → `content_block_stop` → `message_delta` (`stop_reason: "end_turn"`) → `message_stop` (atau `event: error` dengan `authentication_error`/`api_error`). |
| `POST` | `/v1/threads/{thread_id}/rename` | Ya | `ThreadRenameRequest`: `title` (wajib, non-empty), `account_id` (opsional), `timeout` (def `30`). | `200 {"ok":true,"thread_id":<tid>,"title":<title>,"updated":true,"account_id":<aid>}`. Errors: `400` (`thread_id` kosong/`"new"` atau `title` kosong atau no account), `401`, `502`. |
| `GET` | `/v1/approvals` | Ya | Query: `account_id` (opsional), `timeout` (def `30`). | `200 {"ok":true,"account_id":<aid>,"count":<n>,"pending":[<normalized_approval>...]}`. Errors: `400`, `401`, `502`. |
| `POST` | `/v1/approvals/decide` | Ya | `ApprovalDecideRequest`: `approval_id`, `decision` (def `"allow_once"`; valid: `allow_once`, `allow_session`, `allow_always`, `deny`, `deny_always`), `expected_message_revision` (int/null), `all` (bool), `account_id`, `timeout` (def `30`). | `200 {"ok":<bool>,"decision":<dec>,"count":<n>,"decided":[...],"errors":[...],"account_id":<aid>,"approval"?:{...}}`. Errors: `400`, `401`, `502`. |

### 2.4 Image, Video & Media Endpoints (`/v1/*`)

| Method | Path | Auth | Request Schema | Response & Status Code |
|---|---|---|---|---|
| `POST` | `/v1/images/generations` | Ya | `ImageRequest`: `prompt` (wajib), `model` (def `"muse-image"`), `n` (def 1), `size`, `aspect_ratio`, `response_format` (`"url"`\|`"b64_json"`), `timeout` (`1..600`), `extra`, `image`, `images[]`, `videos[]`, `audios[]`, `files[]`, `reference_image`, `async` (bool). | Jika `async=true`: delegasi ke `_queue_image` → `202 {"id":<tid>,"task_id":<tid>,"object":"image.task","status":"queued","progress":0,"created_at":<ts>}`.<br>Sync: `200 {"created":<ts>,"data":[{"revised_prompt":<p>,"url"|"b64_json":...,"size":<sz|"auto">,"kind":<k>,"bytes":<n>}]}`. Errors: `400`, `401`, `502`. |
| `POST` | `/v1/images/edits` | Ya | Mendukung **`multipart/form-data`** (`image`, `image[]`, `video`, `audio`, `file` repeatable max 10, `prompt`, `model`, `size`, `aspect_ratio`, `response_format`, `timeout`, `async`) DAN **`application/json`** (`images`, `videos`, `audios`, `files`, legacy `reference_image`/`image_url`/`image`). Prompt kosong fallback ke `"参考此图片并进行生图创作"`. | Identik dengan `/v1/images/generations` (sync `200` atau `async=true` → `202`). |
| `POST` | `/v1/images/tasks` | Ya | `ImageRequest` + header opsional `Idempotency-Key` (max 256 char). | `202 {"id":<tid>,"task_id":<tid>,"object":"image.task","status":"queued"|"processing"|"completed"|"failed","progress":<p>,"created_at":<ts>}`. `409` jika `Idempotency-Key` sama dengan request hash berbeda; `429` jika active image tasks (`queued`/`processing`) `>= 8`. |
| `GET` | `/v1/images/tasks/{task_id}` | Ya | Path: `task_id` | `200` task object; jika `status=="completed"`, merge hasil `_image_response(...)` (`created`, `data`). `404` jika tidak ada atau `kind != "image"`. |
| `POST` | `/v1/videos` & `/v1/videos/generations` | Ya | `VideoRequest`: `prompt`, `model`, `duration`, `size`, `aspect_ratio`, `resolution`, `timeout`, `extra`, `image`, `images[]`, `videos[]`, `audios[]`, `files[]`, `image_url`, `reference_image`. | `200 {"id":<tid>,"task_id":<tid>,"object":"video.task","status":"queued","progress":10,"created_at":<ts>}` (catatan: Python return `200`, bukan `202`!). |
| `GET` | `/v1/videos/{task_id}` & `/v1/videos/generations/{task_id}` | Ya | Path: `task_id` | `200` task object (normalisasi `succeeded`/`success`/`done` → `"completed"`, `completed` → `progress=100`, `processing` → `progress=max(progress, 15)`, pastikan `url` dan `video: {"url": vurl}` terisi jika ada). `404` jika tidak ditemukan. |
| `GET`, `HEAD` | `/v1/videos/{task_id}/content` | Ya | Path: `task_id` | `200 video/mp4` streaming file dengan `Content-Disposition: attachment; filename="<name>"`, `Cache-Control: private, no-store` (support `HEAD` & Range via `http.ServeContent`). `404` jika task/file tidak ada atau bukan video. |
| `GET` | `/v1/media/{name}` | Tidak | Path: `name` (tolak `/`, `\`, `..` → `400`) | `200` file bytes dengan MIME sesuai ekstensi. `404` jika tidak ada. |
| `GET` | `/v1/media/{name}/thumbnail` | Tidak | Path: `name` (query `?v=...` diabaikan server, untuk cache-busting browser) | `200 image/jpeg`, `Cache-Control: public, max-age=86400`. `400` (invalid name/format), `404` (file tidak ada), `503` (`ThumbnailUnavailable`). |

### 2.5 Admin APIs (`/admin/*`) — Kontrak `admin.html` (`web/js/*.js`)

| Method | Path | Auth | Request | Response & Status Code |
|---|---|---|---|---|
| `GET` | `/admin/status` | Ya | — | `200 {"accounts":[...],"stats":{...},"generation_queue":{...},"tasks":[max 20],"media_count":<n>,"browser_running":<bool>,"essential_cookies":["hatch_sess"],"base_url":<base+"/v1"|"">,"config":{"site","cdp_port","image_timeout","video_timeout","host","port","public_base"}}`. |
| `GET` | `/admin/accounts` | Ya | — | `200 {"accounts":[...],"stats":{...}}`. |
| `POST` | `/admin/accounts` | Ya | `AccountRequest`: `label`, `cookies`, `cookie_header`, `batch`, `expires`, `proxy` (`AccountProxy`). | `200 {"added":[{"id","label","cookie_count","expires_at"}],"count":<n>,"essential_missing":[...],"warning":<str>}`. `400` jika tidak ada cookie ter-parse. |
| `PATCH` | `/admin/accounts/{aid}` | Ya | `AccountPatch`: `label?`, `enabled?`, `proxy?` (bedakan field `proxy` tidak dikirim vs `proxy: null` untuk hapus proxy!). | `200` `public_account(acc)`. `404` jika tidak ada; `409` jika ubah `proxy` saat akun di `busy_accounts`. Jika `proxy` berubah, reset `synced_at/last_keepalive/checked_at=0`, `ok=null`, adopt `_PROXY_TEST_RECEIPTS` jika hash cocok & TTL ≤ 300s. |
| `DELETE` | `/admin/accounts/{aid}` | Ya | — | `200 {"deleted":true,"id":<aid>}`. `404` jika tidak ada. |
| `POST` | `/admin/accounts/{aid}/proxy/test` | Ya | Optional `ProxyTestRequest` (`{"proxy": ...}`). | `200 {"ok","proxy_configured","proxy_reachable","exit_ip","session_ok","workspace_status","message","tested_saved_proxy"}`. Cek exit IP via `https://api.ipify.org?format=json` (timeout connect 5s / read 10s, no redirect) lalu `renew_session_http(wake_vm=false)`. Simpan receipt in-memory & update `proxy_status` jika sama dengan saved proxy. `400`/`404`/`409`. |
| `POST` | `/admin/accounts/{aid}/test` | Ya | — | `200 {"ok":true,"message":...,"synced":...,"quota":...,"quota_error":...}` atau `200 {"ok":false,"message":...}` (perhatikan: gagal probe tetap HTTP `200` dengan `ok:false`!). `400`/`404`/`409`. |
| `POST` | `/admin/accounts/{aid}/relogin` | Ya | — | Delegasi identik ke `POST /admin/accounts/{aid}/test`. |
| `POST` | `/admin/accounts/{aid}/cookies` | Ya | `{"cookies"?:{...},"cookie_header"?:str,"expires"?:{...}}` | `200 {"ok":true,"id":<aid>,"cookie_count":<n>,"expires_at":<ts>}` (reset `expiry_anchor=now`, `ok=null`, `note="已更新 cookie"`). `400`/`404`. |
| `POST` | `/admin/relogin` | Ya | — | Pick 1 akun → `engine.refresh(...)` → `200 {"ok":true,"account":<aid>}` atau `502 {"ok":false,"error":...}`. |
| `POST` | `/admin/accounts/{aid}/quota` | Ya | — | `200` quota dict (`plan`, `weekly_reset`, `weekly_used_pct`, `extra_used_pct`, `extra_left`, `extra_expires`, `found`, `raw`, `checked_at`). `400`/`401`/`404`/`409`/`502`. |
| `POST` | `/admin/quota` | Ya | — | Pick 1 akun → delegasi ke `POST /admin/accounts/{aid}/quota`. |
| `POST` | `/admin/accounts/keepalive` | Ya | Query `force` (bool, def `true`). | Jika sedang running: `200 {"status":"busy","message":"保活任务正在执行中，请稍候"}`. Else: `200 {"checked_at","refreshed_count","refreshed":[...],"skipped_count","skipped":[...]}`. |
| `POST` | `/admin/accounts/{aid}/keepalive` | Ya | — | `200` hasil `_probe_account_sync(aid, check_quota=false)`. |
| `GET` | `/admin/keepalive/status` | Ya | — | `200 {"running","last_run","last_result","next_run"}`. |
| `GET` | `/admin/generation-queue` | Ya | — | `200 {"queue_timeout":<int>}`. |
| `PUT` | `/admin/generation-queue` | Ya | `{"queue_timeout": 0..86400}` (tolak extra fields → `422`). | `200 {"queue_timeout":<int>}`. |
| `GET` | `/admin/apikey` | Ya | — | `200 {"api_key","base_url","models_url","media_url"}`. |
| `POST` | `/admin/apikey/rotate` | Ya | — | Generate `"m2a_" + 48 hex chars`, tulis atomic ke `.env`, update `CFG.APIKey` live → `200 {"ok":true,"api_key","previous","message"}`. |
| `GET` | `/admin/cookie-helper` | Tidak | Query `download` (int, def `0`). | `200 text/x-python` file `tools/get_muse_cookie.py` (+ `Content-Disposition: attachment` jika `download!=0`). |
| `GET` | `/admin/extension` | Tidak | — | `200 application/zip` zip on-the-fly dari folder `extension/` dengan root prefix `muse2api-extension/`, `Cache-Control: no-store`. |
| `GET` | `/admin/extension/files` | Tidak | — | `200 {"files":[sorted relative paths]}`. |
| `GET` | `/admin/tasks` | Ya | Query `limit` (def `50`). | `200 {"tasks":[...]}` (sorted `created_at` desc). |
| `DELETE` | `/admin/tasks/{tid}` | Ya | — | `200 {"deleted":true}` atau `404`. |
| `POST` | `/admin/tasks/clear` | Ya | `{"keep"?: int}` (def `0`). | `200 {"removed":<n>}`. |
| `GET` | `/admin/media` | Ya | — | `200 {"media":[{"name","url","bytes","mtime","kind","thumbnail_url"?}],"count":<n>}` (sorted `mtime` desc). |
| `POST` | `/admin/media/delete` | Ya | `{"names": str | list[str]}` | `200 {"removed":<n>,"errors":[...]}` + hapus thumbnail cache. |
| `DELETE` | `/admin/media/{name}` | Ya | — | `200 {"status":"ok","deleted":<name>}` + hapus thumbnail cache. `400`/`404`/`500`. |
| `GET` | `/admin/update/check` & `/admin/repo/status` | Tidak | Query `force` (bool, def `false`). | `200` status update (cache 90s): `repo_url`, `repo_ref`, `has_git`, `local_version`, `local_sha`, `remote_version`, `remote_sha`, `remote_commit`, `remote_msg`, `remote_time`, `has_update`, `up_to_date`, `local_dirty`, `check_error`, `managed_deployment`, `highlights`, `highlights_en`, `recent_commits`, `checked_at`. |
| `POST` | `/admin/update/upgrade` & `/admin/repo/pull` | Ya | `{"restart"?: bool}` (def `true`). | `200 {"ok":true,"via":"git"|"tarball","installed_sha","message","status"}` (`409` jika `MANAGED_DEPLOYMENT=1` atau ada job/task aktif; `502` jika remote SHA invalid). Jika `restart=true`, stop engine & `os.Exit(0)` setelah 500ms. |
| `POST` | `/admin/repo/push` | Ya | `{"message"?:str,"github_token"?:str}` | `200 {"ok":true,"committed":<bool>,"message","status"}` (mask token pada error message). |

---

## 3. Kontrak Storage & Konfigurasi

### 3.1 Daftar Lengkap Environment Variables (`config.py` + `app.py`)

`.env` di `<MUSE2API_HOME>/.env` dibaca saat startup tanpa menimpa environment variable OS yang sudah ada (strip kutip `'`/`"` pada value).

| Env Var | Sumber | Default | Tipe / Parsing |
|---|---|---|---|
| `MUSE2API_HOME` | `config.py` | Direktori repo/binary | `string` (`base_dir`) |
| `MUSE2API_HOST` | `config.py` | `"0.0.0.0"` | `string` |
| `MUSE2API_PORT` | `config.py` | `18610` | `int` |
| `MUSE2API_CHROMIUM` | `config.py` | Auto-detect (`/usr/bin/chromium`, `/usr/bin/chromium-browser`, `/snap/bin/chromium`, `/usr/bin/google-chrome`, dll) | `string` |
| `MUSE2API_CDP_PORT` | `config.py` | `19210` | `int` |
| `MUSE2API_HOME_DIR` | `config.py` | `os.UserHomeDir()` | `string` |
| `MUSE2API_EXTRA_PATH` | `config.py` | `"/snap/bin"` | `string` |
| `MUSE2API_SITE` | `config.py` | `"https://muse.ai/"` | `string` |
| `MUSE2API_LOGIN_WAIT` | `config.py` | `60` | `int` (detik) |
| `MUSE2API_PROFILE_ROOT` | `config.py` | `<HOME>/muse2api-profiles` | `string` (wajib di bawah `$HOME` untuk Snap Chromium AppArmor) |
| `MUSE2API_KEY` | `config.py` | `""` (auto-generate `"m2a_" + 48hex` ke `.env` saat startup jika kosong) | `string` |
| `MUSE2API_PUBLIC_BASE` | `config.py` | `""` | `string` |
| `MUSE2API_CORS_ORIGINS` | `config.py` | `"https://muse.ai,https://www.muse.ai"` | `string` |
| `MUSE2API_IMAGE_TIMEOUT` | `config.py` | `240` | `int` (detik) |
| `MUSE2API_VIDEO_TIMEOUT` | `config.py` | `600` | `int` (detik) |
| `MUSE2API_CHAT_TIMEOUT` | `config.py` | `300` | `int` (detik) |
| `MUSE2API_CONCURRENCY` | `config.py` | `8` (`max(1, v)`) | `int` |
| `MUSE2API_REF_IMAGE_LOCAL_FILES` | `config.py` | `"0"` (`== "1"`) | `bool` |
| `MUSE2API_REF_IMAGE_PRIVATE_FETCH` | `config.py` | `"0"` (`== "1"`) | `bool` |
| `MUSE2API_TOOL_PROTOCOL` | `config.py` | `"0"` (`!= "0"`) | `bool` |
| `MUSE2API_ESTIMATE_USAGE` | `config.py` | `"0"` (`== "1"`) | `bool` |
| `MUSE2API_KEEPALIVE_DISABLED_ACCOUNTS` | `config.py` | `"0"` (`!= "0"`) | `bool` |
| `MUSE2API_DOWNLOAD_TEMP_TTL` | `config.py` | `7200` (`max(600, v)`) | `int` (detik) |
| `MUSE2API_MEDIA_RETENTION_DAYS` | `config.py` | `0` (`max(0, v)`) | `int` (hari; 0 = permanen) |
| `MUSE2API_BUSY_RETRIES` | `app.py` | `3` (`max(0, v)`) | `int` |
| `MUSE2API_BUSY_RETRY_DELAY` | `app.py` | `20.0` (`max(0, v)`) | `float64` (detik) |
| `MUSE2API_BUSY_RETRY_MIN_REMAINING` | `app.py` | `180.0` (`max(0, v)`) | `float64` (detik) |
| `MUSE2API_VIDEO_HEDGE` | `app.py` | `"1"` (`!= "0"`) | `bool` |
| `MUSE2API_VIDEO_HEDGE_WINDOW` | `app.py` | `1200.0` (`max(0, v)`) | `float64` (detik) |
| `MUSE2API_VIDEO_HEDGE_LEASE_TIMEOUT` | `app.py` | `5.0` (`max(0.1, v)`) | `float64` (detik) |
| `MUSE2API_REPOSITORY` | `app.py` | `"czg86389-hub/muse2api"` (regex `[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+`) | `string` |
| `MUSE2API_REPO_REF` | `app.py` | `"main"` | `string` |
| `MUSE2API_MANAGED_DEPLOYMENT` | `app.py` | `"0"` (`== "1"`) | `bool` |
| `MUSE2API_BUILD_SHA` | `app.py` | `""` | `string` |
| `GITHUB_TOKEN` | `app.py` | `""` (fallback baca dari `.env`) | `string` |

### 3.2 Skema Exact File Persisten di `/app/data`

Semua write file JSON **wajib atomic** (`os.CreateTemp(dir, ...)` → write UTF-8 JSON `indent=1` tanpa escape HTML (`enc.SetEscapeHTML(false)`) → `Close` → `os.Rename`).

1. **`/app/data/accounts.json`** — JSON Array of Account objects:
   - Field standar per objek:
     ```json
     {
       "id": "a1b2c3d4e5f6",
       "label": "Account 1",
       "cookies": {"hatch_sess": "...", "hatch_vml": "...", "__Host-hatch_one_tap": "..."},
       "cookies_exp": {"hatch_sess": 1799999999, "hatch_vml": 1797000000},
       "expires_at": 1797000000,
       "expiry_anchor": null,
       "enabled": true,
       "created_at": 1796800000,
       "last_used": 1796812345.67,
       "last_keepalive": 1796812000,
       "use_count": 5,
       "ok": true,
       "note": "会话正常 (VM: RUNNING)",
       "synced_at": 1796812000,
       "checked_at": 1796812000,
       "proxy": {"server": "http://host:port", "username": "u", "password": "p"},
       "proxy_status": {"ok": true, "exit_ip": "1.2.3.4", "checked_at": 1796812000, "...": "..."},
       "quota": {"plan": "Free plan", "weekly_used_pct": 1, "found": true, "checked_at": 1796812000}
     }
     ```
   - **Kompatibilitas Lossless**: Go wajib mempertahankan semua unknown/extra keys (mis. field legacy di `accounts.example.json`) saat membaca & menulis ulang `accounts.json`.
   - **Aturan `clean_auth_cookies`**: Buang value kosong dan 9 `EPHEMERAL_AUTH_COOKIES`: `hatch_native_auth_csrf`, `hatch_native_auth_state`, `hatch_native_auth_temp`, `hatch_native_auth_save_login`, `hatch_native_auth_provider_sso`, `hatch_native_auth_provider_disclosure`, `hatch_native_auth_provider_completion`, `oauth_csrf_token`, `hatch_post_login_oauth_url`. Buang `cookies_exp` yang `<= 0`.
   - **Aturan `account_expiry(cookies_exp, base_ts)`**:
     1. Jika `cookies_exp["hatch_vml"] > 0` → `exp = hatch_vml`.
     2. Else jika `base_ts > 0` → `exp = base_ts + 2*86400` (`VML_TTL`).
     3. Else → `min_expiry(cookies_exp)` (min positif dari `ESSENTIAL_COOKIES` `("hatch_sess",)`, fallback min positif dari semua key).
     4. Jika `cookies_exp["hatch_sess"] > 0` → `exp = min(exp, hatch_sess)`.
   - **Aturan `needs_one_tap_renewal(cookies, cookies_exp, now)`**:
     - Wajib punya `__Host-hatch_one_tap` dan jika `cookies_exp[ONE_TAP_COOKIE] > 0` harus `> now`.
     - Return `true` jika: (a) `hatch_sess` kosong, ATAU (b) `hatch_sess_exp - now < 15*86400`, ATAU (c) punya `hatch_native_auth_device` dan `device_exp - now < 15*86400`, ATAU (d) `one_tap_exp - now < 30*86400`.
   - **Aturan `list_accounts()` computed fields** (tidak ditulis ke disk, hanya di response API):
     - Strip `cookies`, transform `proxy` → `public_proxy` (`{server, username, has_password}` atau `null`).
     - Tambah: `vml_expires_at`, `sess_expires_at`, `onetap_expires_at`, `device_expires_at`, `one_tap_ready`, `one_tap_due`, `cookie_count`, `essential_ok`, `expires_estimated` (`!isPos(cookies_exp["hatch_vml"])`).
2. **`/app/data/tasks.json`** — JSON Object mapping `task_<20hex>` → Task object:
   - Field: `id`, `object` (`"task"`), `kind` (`"image"`\|`"video"`), `prompt`, `api_prompt`, `status` (`"queued"`\|`"processing"`\|`"completed"`\|`"failed"`), `created_at`, `updated_at`, `started_at`, `progress`, `queue_elapsed`, `elapsed`, `total_elapsed`, `account`, `attempt`, `last_error`, `error`, `url`, `video`, `result`, `size`, `response_format`, `image_request_key`, `image_request_hash`.
   - **Write Throttling**: Jika update hanya mengubah subset dari `{"progress", "queue_elapsed"}`, flush ke disk **hanya jika** `abs(newProgress - oldProgress) >= 10` ATAU `time.Since(lastTaskDiskWrite) >= 3s`.
   - **Startup Recovery**: Saat server boot, semua task `image`/`video` yang berstatus `queued`/`processing` di-mark `status="failed"`, `error="服务重启中断了任务，请重新提交"`.
3. **`/app/data/generation-queue.json`**: `{"queue_timeout": 3600}` (atomic write + `fsync`).
4. **Direktori & File Lain**:
   - `/app/data/media/<32hex><ext>`: file gambar/video hasil generate.
   - `/app/data/thumbnails/<sha256(name)>-<mtime_ns_hex>-<ctime_ns_hex>-<size_hex>.jpg`: cache thumbnail video.
   - `/app/data/downloads/context-*/`: folder download per `BrowserContext`, dibersihkan saat `WorkerSession.Close()` dan berkala oleh `_cleanup_storage_sync` (TTL `MUSE2API_DOWNLOAD_TEMP_TTL`).
   - `/app/data/chromium.log`, `/app/data/.installed_sha`, `/app/data/debug-<tag>.json`.
   - `<profile_root>/generate/muse2api-refs-*/`: folder staging file upload referensi (wajib di bawah `profile_dir` agar Snap Chromium bisa membacanya).

---

## 4. Spesifikasi Custom CDP, Browser Lifecycle & HatchRpc

### 4.1 Custom CDP Client (`internal/cdp/cdp.go`)
- Library: **`github.com/coder/websocket`** (pure Go, zero CGO).
- `Dial(ctx, wsURL, defaultTimeout)`:
  - Dial WebSocket dan set `conn.SetReadLimit(256 << 20)` (**256 MiB** — penting untuk ekstraksi video base64 besar via `Runtime.evaluate`).
- `Send(ctx, method, params, timeout) (map[string]any, error)`:
  - Serialized dengan `sync.Mutex` (`id++`).
  - Kirim `{"id": id, "method": method, "params": params}` (default `{}`).
  - Loop baca pesan sampai `msg["id"] == id` atau deadline habis; abaikan CDP event (pesan tanpa `"id"` yang cocok) selama menunggu response.
  - Jika response berisi `"error"`, return `CDPError`.
- `JS(ctx, expr, awaitPromise, timeout) (any, error)`:
  - Panggil `Runtime.evaluate` dengan `{"expression": expr, "returnByValue": true, "awaitPromise": awaitPromise}`.
  - Jika `result.result` mengandung `"value"`, return `value`; selain itu return `result`.
- `EvalObjectID(ctx, expr, timeout) (string, error)`:
  - Dipakai `_set_input_files`: `Runtime.evaluate` dengan `returnByValue: false`, ambil `result.result.objectId`.
- `HTTPJSON(ctx, url, timeout)`: GET `http://127.0.0.1:<cdp_port>/json/version` untuk mengambil `webSocketDebuggerUrl`.

### 4.2 Browser Lifecycle & Isolated `WorkerSession` (`internal/engine/engine.go`)
- **Launch Chromium (`Start`)**:
  - Proteksi dengan `startMu`. Jika proses masih hidup & `browser != nil`, return.
  - Coba reuse CDP eksisting di `http://127.0.0.1:<cdp_port>/json/version` (timeout 1s) jika `proc == nil`.
  - Hapus lock file `SingletonLock`, `SingletonSocket`, `SingletonCookie` di `profile_dir`.
  - Buka `/app/data/chromium.log` (`O_CREATE|O_WRONLY|O_APPEND`), jalankan Chromium dengan 13 flag exact:
    `--headless=new`, `--no-sandbox`, `--disable-gpu`, `--disable-dev-shm-usage`, `--disable-background-networking`, `--no-first-run`, `--no-default-browser-check`, `--autoplay-policy=no-user-gesture-required`, `--window-size=1440,2400`, `--remote-debugging-port=<cdp_port>`, `--remote-allow-origins=*`, `--user-data-dir=<profile_dir>`, `about:blank`.
  - Poll `/json/version` max 90 kali (interval 1s), lalu dial `browser` CDP (timeout 180s).
  - Reaping (`reapProc`): kirim `SIGTERM` tunggu 10s → jika belum exit kirim `SIGKILL` tunggu 5s → tutup log file.
- **Per-Account Isolated Page (`openPage` di `WorkerSession`)**:
  - Jika akun punya proxy: nyalakan `HTTPProxyRelay` loopback (`127.0.0.1:0`), lalu `Target.createBrowserContext({"proxyServer": relay.URL, "proxyBypassList": "<-loopback>"})`. Tanpa proxy: `Target.createBrowserContext({})`.
  - `Target.createTarget({"url": "about:blank", "browserContextId": ctxID})`.
  - Dial page WS `ws://127.0.0.1:<cdp_port>/devtools/page/<targetID>` (timeout 180s).
  - Enable domains: `Network.enable`, `Page.enable`, `Runtime.enable`, dan `Browser.setDownloadBehavior({"behavior": "allow", "downloadPath": tempDir, "browserContextId": ctxID})`.
  - Jika gagal di tahap mana pun: tutup page, dispose context, tutup relay, return `MuseProxyError` (jika pakai proxy) atau `MuseGenerationError` — **tidak pernah fallback ke tab shared atau direct**.
- **Cookie Injection (`applyCookies`) & Readback (`readCookies`)**:
  - `Network.clearBrowserCookies`.
  - Skip cookie kosong atau anggota `EPHEMERAL_AUTH_COOKIES`.
  - `exp_val`: hanya set jika `expires[name] > 0`, di-clamp ke `max(raw_exp, now+300)` (jangan pernah memalsukan 7 hari!).
  - Jika `strings.HasPrefix(name, "__Host-")`: panggil `Network.setCookie` **tanpa `domain`**, dengan `url: "https://muse.ai/"`, `path: "/"`, `secure: true`, `httpOnly: true`, `sameSite: "Strict"`.
  - Selain `__Host-`: set untuk `domain: ".muse.ai"` dan `domain: "muse.ai"`, `path: "/"`, `secure: true`.
  - `readCookies`: `Network.getCookies({"urls": [CFG.SiteURL]})`. Saat `_sync_cookies` di `app`, untuk `_CORE_AUTH_KEYS` (`hatch_sess`, `hatch_vml`, `__Host-hatch_one_tap`, `hatch_native_auth_device`, `hatch_gw`), hanya update `cookies_exp[k]` jika belum ada di store ATAU nilai cookie berubah.

### 4.3 Dual-Layer Silent Session Renewal (`internal/engine/session.go`)
1. **Layer 1 — Native One-Tap (`_renew_one_tap_with_proxy`)**:
   - Dipicu proaktif jika `needs_one_tap_renewal(...) == true`, ATAU reaktif jika `/api/session` mengembalikan HTTP `401` dan akun memiliki `__Host-hatch_one_tap`.
   - Bangun `flow_jar` tanpa `hatch_sess`/`hatch_vml` (pertahankan `__Host-hatch_one_tap`, `hatch_native_auth_device`, `datr`, dll).
   - `POST https://muse.ai/api/auth/native/restart` (`{}`) → harvest `Set-Cookie` (urutan exact header, hormati penghapusan `Max-Age=0`) → ambil `csrf_token` & `saved_accounts`.
   - Jika `saved_accounts` kosong → `POST /api/auth/native/saved-accounts` dengan header `X-Hatch-CSRF-Token`.
   - Pilih kandidat dengan `saved_account_id != ""` dan `one_tap_available != false`.
   - `POST /api/auth/native/one-tap-login` (`{"saved_account_id": ..., "security_key_related_origins": false}`) dengan `X-Hatch-CSRF-Token`. Tolak jika `one_tap=="unavailable"`, `registration_state=="two_factor_required"`, `reactivation_required==true`, atau `hatch_sess` tidak terbit.
   - Jika proaktif One-Tap gagal dengan `MuseAuthError`: buang `__Host-hatch_one_tap` dari `cur_cookies`/`cur_exp` agar tidak loop tiap 15 menit, lalu lanjutkan dengan `hatch_sess` jika masih ada.
2. **Layer 2 — `/api/session` & `/api/hatch/vm/wake`**:
   - `GET https://muse.ai/api/session` (`allow_redirects=false`, via per-account proxy).
   - `407` → `MuseProxyError`; `401` → coba One-Tap reaktif 1× jika belum dicoba, jika masih `401` → `MuseAuthError`.
   - Harvest `Set-Cookie` (`ignore_deletions=true`) SEBELUM cek `status == "assigned"`. Jika bukan `"assigned"`, return `MuseSessionUnavailable` membawa cookie yang ter-rotasi agar pemanggil tetap menyimpannya ke store!
   - Jika `wake_vm && vm_id != "" && vm_state != "DISABLED"`: `POST /api/hatch/vm/wake` (`{vm_id, retry_count: 0, connect_attempt_id: uuid4}`), lalu verifikasi dengan `GET /api/session` kedua untuk konfirmasi `vm_state == "RUNNING"`.

### 4.4 Two-Stage Navigation, Chat Stream, `_compute_stream_delta` & Approval Blocker
- **`ensurePage`**:
  - Jika `login_wait > 20s`: tunggu fase 1 `min(45s, login_wait*0.5)` via `_wait_ws_ready` (cek `readyState==='complete'`, ada `textarea` tidak disabled, `[data-hatch-shell-hydration-state]==='hydrated'`, body tidak mengandung `'Connecting...'`). Jika belum siap, cek `fast_fail` (proxy error / login screen); jika tidak fast-fail, kirim ulang `Page.navigate("https://muse.ai/thread/new")` dan tunggu `max(15s, login_wait-first_wait)`.
- **`resetThread(forChat, threadID)`**:
  - Jika `threadID != "" && threadID != "new"`: navigasi ke `/thread/<threadID>` jika path beda atau halaman stuck (`Stop` button / `Still sending` / `Connecting...`), tunggu `textarea` (max 12s, fallback `/thread/new`), lalu tunggu jumlah bubble stabil 3× berturut-turut (max 4s).
  - Jika `forChat=true` tanpa `threadID`: reuse tab panas selama tidak stuck, tidak ada attachment, dan `bubbleCount < 24`.
- **`_send(prompt)`**:
  - Scroll & focus `textarea`, kirim mouse click (`mousePressed`/`mouseReleased`) di tengah rect, lalu inject text via **React 18 prototype setter** (`HTMLTextAreaElement.prototype.value` + dispatch `input` & `change` events) agar payload 100KB+ selesai `<1s`. Fallback `Input.insertText` hanya jika `val_len == 0 && len(prompt) < 500`.
  - Poll `_CLICK_SEND_JS` max 3s (interval 80ms); fallback `Ctrl+Enter` lalu `Enter`.
- **`_compute_stream_delta(sent, cur, newBubble)`** (PERHATIAN UTF-8 di Go!):
  - Implementasi identik dengan `engine.py:2616-2639`:
    - Jika `cur == ""` → `("", sent)`.
    - Jika `newBubble` → `("\n\n"+cur` jika `sent != ""` else `cur, cur)`.
    - Jika `sent == ""` → `(cur, cur)`.
    - Jika `strings.HasPrefix(cur, sent)` → `(cur[len(sent):], cur)`.
    - Re-render anchor: `tailSrc = strings.TrimRightFunc(sent, unicode.IsSpace)`. **Gunakan slice rune** (bukan byte) untuk `searchFrom = max(0, len(tailRunes)-160)` dan `anchorLen` berturut-turut `32, 20, 12` agar tidak memotong karakter CJK/emoji di tengah!
    - Fallback jika `len(curRunes) > len(sentRunes)`: return suffix rune setelah `len(sentRunes)`.
- **Deteksi Approval Blocker di `_chat_stream_turn`**:
  - Sebelum `_send`: ambil `base_approval_ids` via `_list_pending_approvals_on_current_page(5s)` jika `approval_sink != nil`.
  - Trigger `_check_new_approvals()`: kembalikan `pending` jika ada item dengan (1) `approval_id` tidak ada di `base_approval_ids`, ATAU (2) `item.thread_id == current_thread_id`, ATAU (3) `item.requested_at_ms >= t_sent_ms - 5000`.
  - Cek periodik setiap `2.5s`:
    - Fase menunggu first token (60ms poll, deadline 40s, diperpanjang +15s jika `has_stop`): setelah `elapsed >= 2.0s`.
    - Saat first token timeout sebelum raise error.
    - Fase streaming: saat `!has_stop && stable >= 10` (0.6s debounce `#85`), DAN saat `has_stop && stable >= 65` (~4s stall).
    - Jika non-stream `/v1/chat/completions` mendapat `pending_approvals` dan teks kosong: set teks `"Menunggu approval user di Muse."`, header `X-Muse-Pending-Approvals: <n>`, dan field JSON `pending_approvals` + `pending_approval`.
- **Chat Image Materialization (`_emit_chat_images`)**:
  - Setelah teks selesai, kumpulkan `<img>` baru di bubble agent / attachment (tunggu hingga 6s jika `pending`), filter noise (`__m2aIsNoiseImg`: skip svg, avatar/emoji/favicon, `<80px` max side / `<48px` min side), materialisasi hingga 8 gambar: `data:` decode langsung, external public HTTP(S) non-`muse.ai`/`meta.ai`/`fbcdn.net` langsung dipakai, sisanya extract via CDP (plus `#62` full-image viewer jika `att_tid` ada dan `max(w,h)<1000`) lalu simpan ke `media_dir` dan yield `\n\n![alt](url)`.

### 4.5 Media Generation, Full-Image Viewer `#62`, Video Viewer `#81/#82` & HatchRpc
- **`_wait_attachment`** (poll 0.6s + `_scroll_bottom`):
  - **Strict modal matching**: Untuk `expect=="video"`, hanya terima `hasVideo || vSrc != "" || suffix(.mp4/.webm/.mov) || videoWrapper`. Jangan pernah terima poster `<img>` sebagai hasil video!
  - **Lazy-loaded video viewer (`#81/#82`)**: Jika `videoWrapper` ada tanpa `vSrc`, klik tombol poster (`_OPEN_VIDEO_VIEWER_JS`), tunggu `<video>` baru di `[role=dialog],[aria-modal=true]` (`videoWidth>0 && videoHeight>0 && isFinite(duration) && duration>0`) stabil 2× (retry tiap 20s). Selalu panggil `_close_viewer()` di `defer`.
  - **Built-in channel auto-pick (`#79`)**: Jika `expect=="video"`, `option_clicks < 3`, agent bubble baru muncul tanpa `Stop` dan tanpa attachment, stabil 3× → jalankan `_click_builtin_option()` (`_BUILTIN_OPTION_JS` + fallback CDP mouse click jika `_ACTIVITY_JS` tidak berubah setelah 1.5s).
  - **Unsent rescue**: Setelah 25s tanpa balasan & composer masih berisi teks/lampiran → klik send 1×; setelah 60s → raise `MuseGenerationError`.
  - **Refusal / Busy / Stalled**: Cek kuota habis, `Still sending` (>30s), `_media_refusal_text` (stabil 4×, >8s), prose non-pending (stabil 15×, >8s → `_media_service_busy` → `MuseServiceBusyError`, else `MuseModelRefusalError`), dan stalled `/thread/new` (>180s elapsed & >90s idle).
- **Full-Image Viewer (`#62`)**:
  - Untuk `expect=="image"` dengan `max(w, h) < 1000`: jalankan `_OPEN_VIEWER_JS`, poll `_VIEWER_IMG_JS` (cari `<img>` di luar attachment container dengan `naturalWidth > w`, stabil 2×, timeout 20s), extract via `extract_bytes`, lalu `_close_viewer()` (urutan wajib: tombol Close dialog → CDP real `Escape` keyDown/keyUp → fallback synthetic JS `Escape`).
- **React Fiber HatchRpc (`internal/engine/rpc.go`)**:
  - Jalankan `_FIND_HATCH_RPC_JS` (DFS atas `__reactFiber$` / `__reactContainer$` mencari `memoizedProps.value` yang punya `typeof sendRequest === 'function' && 'gatewayUrl' in value`).
  - Panggil `await rpc.ensureLiveConnection()` jika `!rpc.isReady`.
  - 3 RPC methods:
    1. `session.rename` → params `{session_id: tid, title: newTitle}`, verifikasi `res.updated === true`.
    2. `egress.approvals` → params `{}`, normalisasi array `res.pending` via `_normalize_approval`.
    3. `egress.approval.decide` → params `{approval_id, decision, expected_message_revision?}` (jika `expected_message_revision == nil` pada single decide, auto-lookup dari `egress.approvals` dulu; jika `decide_all == true`, iterasi semua pending dan kumpulkan `decided` + `errors`).

---

## 5. Fase Eksekusi Bertahap untuk Agent Implementator

> **Aturan untuk Agent Implementator**:
> - Jangan lompat fase sebelum Verification Gate fase sebelumnya hijau 100%.
> - Semua unit test dijalankan dengan `go test -race ./...` di dalam `muse2api/golang/`.
> - Jangan memodifikasi file Python atau `admin.html` / `extension/`.

### Phase 1: Bootstrap Modul Go, Config & Proxy Layer
- **File dibuat**:
  - `golang/go.mod`, `golang/go.sum` (`go 1.23`, deps: `github.com/coder/websocket`, `github.com/go-chi/chi/v5`)
  - `golang/internal/config/config.go` + `config_test.go`
  - `golang/internal/proxy/proxy.go`, `relay.go`, `socks5.go` + `proxy_test.go`
- **Checklist & Edge-Case**:
  - [ ] `.env` loader tidak menimpa OS env var; strip quote `'`/`"`; `_persist_env` atomic replace.
  - [ ] Semua 35 env var (Tabel 3.1) ter-parse dengan aturan default & bool (`== "1"` vs `!= "0"`) yang identik.
  - [ ] `normalize_server` & `split_proxy_url` (IDNA/punycode host, IPv6 `[host]`, Latin-1 validation untuk username/password, reject `:` / control chars di username, reject SOCKS5 cred > 255 bytes).
  - [ ] `HTTPProxyRelay`: baca header sampai `\r\n\r\n` tanpa menelan byte TLS pasca-`CONNECT`, strip `Proxy-Authorization`/`Proxy-Connection`/`Connection`, dukung upstream HTTP & SOCKS5/SOCKS5h (RFC 1928 IPv4/IPv6/domain), track & force-close semua socket saat `Close()`, gagal upstream selalu balas `502 Bad Gateway` (tidak pernah direct).
- **Verification Gate**:
  - Unit test `config_test.go`: parsing semua env var, `.env` precedence, `_persist_env`.
  - Unit test `proxy_test.go`: `normalize_server`, `split_proxy_url`, `public_proxy`, mock HTTP proxy + mock SOCKS5 server + relay CONNECT tunnel + fail-closed 502 test.
  - Command: `cd muse2api/golang && go test -race ./internal/config/... ./internal/proxy/...`

### Phase 2: Persistent Store, Cookie Logic, Timing & Thumbnails
- **File dibuat**:
  - `golang/internal/store/cookies.go`, `store.go` + `store_test.go`
  - `golang/internal/timing/queue_policy.go`, `timing.go` + `timing_test.go`
  - `golang/internal/thumbnails/thumbnails.go` + `thumbnails_test.go`
- **Checklist & Edge-Case**:
  - [ ] `accounts.json` & `tasks.json` lossless round-trip (unknown fields dipertahankan utuh saat baca-tulis).
  - [ ] `clean_auth_cookies` membuang 9 `EPHEMERAL_AUTH_COOKIES` & timestamp `<= 0`.
  - [ ] `account_expiry` (prioritas `hatch_vml` → `base_ts + 48h` → `min_expiry`, lalu `min` dengan `hatch_sess`) dan `expiry_anchor` rules di `UpdateAccount`.
  - [ ] `needs_one_tap_renewal` (15d `hatch_sess`, 15d `device`, 30d `one_tap`, expired `one_tap` return `false`).
  - [ ] `PickAccount` (filter enabled + cookies, exclude busy IDs, preferred sticky jika `ok != false`, sort `(last_used, use_count)` ascending).
  - [ ] `UpdateTask` disk-write throttling (progress-only hanya flush jika delta `>=10` atau `>=3s`).
  - [ ] `QueuePolicy` atomic + `fsync`, validasi `0 <= queue_timeout <= 86400`, tolak unknown JSON fields.
  - [ ] `thumbnails.VideoThumbnail`: 32 striped locks, sem=2, validasi path traversal/symlink, `-protocol_whitelist file`, atomic rename + prune versi lama.
- **Verification Gate**:
  - Unit test membaca file fixture `data/accounts.example.json` dan memverifikasi hasil write bisa dibaca ulang Python `store.py` tanpa kehilangan field.
  - Unit test `thumbnails_test.go` (validasi nama, format, cache key format `<sha256>-<mtime_hex>-<ctime_hex>-<size_hex>.jpg`, dan mock/real ffmpeg jika tersedia).
  - Command: `cd muse2api/golang && go test -race ./internal/store/... ./internal/timing/... ./internal/thumbnails/...`

### Phase 3: Custom CDP Client & Browser/Session Lifecycle
- **File dibuat**:
  - `golang/internal/cdp/cdp.go` + `cdp_test.go`
  - `golang/internal/engine/errors.go`, `engine.go`, `session.go`, `js_snippets.go` + `session_test.go`
- **Checklist & Edge-Case**:
  - [ ] `cdp.Client` memakai `github.com/coder/websocket` dengan `SetReadLimit(256 << 20)`, thread-safe `Send`, `JS`, `EvalObjectID`, `Pump`, `Close`.
  - [ ] `MuseEngine.Start` (reuse CDP, hapus `Singleton*`, 13 flags Chromium, poll `/json/version` 90×, `reapProc` SIGTERM→SIGKILL).
  - [ ] `WorkerSession` isolated `BrowserContext` + per-account `HTTPProxyRelay` + temp `download_dir` + `defer Close()` cleanup.
  - [ ] `ApplyCookies` (`__Host-` RFC host-only vs `.muse.ai`+`muse.ai`, no fake 7d expiry) & `ReadCookies`.
  - [ ] `RenewSessionHTTP` & `RenewOneTapHTTP`: urutan `Set-Cookie` parsing (`Max-Age=0` delete vs `ignore_deletions=true`), proaktif & reaktif 401 One-Tap, pruning dead `ONE_TAP_COOKIE`, `MuseSessionUnavailable` tetap membawa rotated cookies, `/api/hatch/vm/wake` + verifikasi `/api/session` kedua.
  - [ ] `EnsurePage` two-stage `Page.navigate` retry (`login_wait > 20s`).
- **Verification Gate**:
  - Unit test `cdp_test.go` dengan local WebSocket mock server (interleaved events + matching `id` + error + timeout + large payload).
  - Unit test `session_test.go` dengan `httptest.Server` mensimulasikan `/api/auth/native/*`, `/api/session` (200 assigned, 200 unassigned+rotated cookie, 401→One-Tap recovery, 407 proxy error), dan `/api/hatch/vm/wake`.
  - Command: `cd muse2api/golang && go test -race ./internal/cdp/... ./internal/engine/...`

### Phase 4: Reference Media Pipeline, Quota & HatchRpc
- **File dibuat**:
  - `golang/internal/engine/media_ref.go` + `media_ref_test.go`
  - `golang/internal/engine/quota.go` + `quota_test.go`
  - `golang/internal/engine/rpc.go` + `rpc_test.go`
- **Checklist & Edge-Case**:
  - [ ] `_sniff_mime` (PNG, JPEG, GIF, WEBP, WAV, MP4/MOV/M4A/HEIC/HEIF/AVIF/3GP `ftyp`, WebM, MP3, AAC, OGG/Opus, FLAC, PDF).
  - [ ] `_mp4_duration` (`moov/mvhd` v0 & v1) & `_webm_duration` (EBML `Segment/Info` `TimecodeScale` + float32/64 `Duration`), fail-closed jika unknown/corrupt atau `> 120s`.
  - [ ] `_open_public_ref_image`: custom `DialContext` pinning IP global hasil `LookupIPAddr` sambil mempertahankan original `Host` & TLS `ServerName` (anti DNS-rebinding), max 10 redirect (validasi ulang tiap hop), tolak private/loopback/link-local/CGNAT kecuali `MUSE2API_REF_IMAGE_PRIVATE_FETCH=1`, tolak local file kecuali `MUSE2API_REF_IMAGE_LOCAL_FILES=1`.
  - [ ] `_attach_images`: limit 10 file, 40 MiB/file, 100 MiB total, tulis ke `<profile_dir>/muse2api-refs-*`, upload 1 per 1 via `DOM.setFileInputFiles` dengan 8s retry, kembalikan SHA-256 hash set.
  - [ ] `_parse_quota`: NFKC normalization, potong antara `Usage/用量/使用量` dan `Language/语言/語言`, parse EN/ZH-TW/ZH-CN, `found = weekly_used_pct != nil`.
  - [ ] `rpc.go`: `_FIND_HATCH_RPC_JS`, `RenameThread`, `ListApprovals`, `DecideApprovals` (validasi 5 decisions, auto-lookup `expected_message_revision`, `decide_all` partial error collection).
- **Verification Gate**:
  - Unit test `media_ref_test.go` (magic bytes, MP4/WebM binary duration fixtures, SSRF block `127.0.0.1`/`169.254.169.254`/`::ffff:127.0.0.1`, redirect-to-private block, size/count limits).
  - Unit test `quota_test.go` (EN, ZH-TW, ZH-CN fixtures).
  - Unit test `rpc_test.go` (`_normalize_approval`, decision validation, mock CDP responses).
  - Command: `cd muse2api/golang && go test -race ./internal/engine/...`

### Phase 5: Chat Stream & Media Generation Engine
- **File dibuat**:
  - `golang/internal/engine/chat.go` + `chat_test.go`
  - `golang/internal/engine/generate.go` + `generate_test.go`
- **Checklist & Edge-Case**:
  - [ ] `ChatStream` (return channel/callback dengan `ctx.Done()` sebagai pengganti `stop_event`): `resetThread`, optional `reference_images` upload, `_send` via React 18 prototype setter, 60ms poll loop, `_compute_stream_delta` (rune-safe anchor 32/20/12), debounce 10× saat `!has_stop`, tunggu hingga 1500× (~90s) saat `has_stop`, deteksi approval blocker (`base_approval_ids`, `2.5s` poll, `stable >= 65`), `_emit_chat_images` (materialize max 8 gambar), auto-rename di `defer` jika `thread_title != ""`.
  - [ ] `Generate` & `_generate_attached`: baseline sources, SHA-256 upload-echo filtering, `_wait_attachment` (strict modal matching, lazy video viewer `#81/#82`, built-in channel auto-pick `#79`, unsent 25s/60s rescue, refusal/busy/stalled detection), full-image viewer `#62` (`max(w,h)<1000`), `_close_viewer` (button → real Escape → synthetic Escape), `extract_bytes` (4 retries, timeout 600s), `_download_fallback` (fail-closed local attachment button), `_debug_dump`.
- **Verification Gate**:
  - Unit test `chat_test.go`: `_compute_stream_delta` (prefix, new bubble, mid-stream markdown re-render, CJK/emoji UTF-8 safety), approval blocker trigger conditions.
  - Unit test `generate_test.go`: `_media_status_pending`, `_media_service_busy`, `_media_refusal_text`, `_pick_ext`, upload-echo hash skip logic.
  - Command: `cd muse2api/golang && go test -race ./internal/engine/...`

### Phase 6: API Prompts, Tool Protocol, Concurrency, Pool & Video Hedge
- **File dibuat**:
  - `golang/internal/api/models.go`
  - `golang/internal/api/prompts.go` + `prompts_test.go`
  - `golang/internal/api/concurrency.go` + `concurrency_test.go`
- **Checklist & Edge-Case**:
  - [ ] `build_image_prompt` & `build_video_prompt` (exact Chinese prompt templates, `[图N]/[视频N]/[音频N]/[文档N]` legend, aspect ratio 9:16/16:9/1:1/4:3/3:4, watermark removal note, video built-in channel directive).
  - [ ] `build_chat_prompt` (single user turn passthrough, `danger-full-access` → `standard-workspace-access`, `tool` & `assistant.tool_calls` formatting) + `chat_images` (dedup by sha256, keep latest 10).
  - [ ] `build_tools_prompt` & `parse_tool_calls` (fenced JSON, bare JSON, embedded JSON, `call_<20hex>` IDs).
  - [ ] `estimate_tokens` (CJK regex `[\u3040-\u30ff\u3400-\u4dbf\u4e00-\u9fff\uac00-\ud7af\uf900-\ufaff]` = 1, non-CJK ceil(/4)).
  - [ ] `ConcurrencyLock` (counting semaphore `max_concurrency` + `ActiveCount`/`Locked`).
  - [ ] `AccountPoolManager` (`sync.Cond`, `busy_accounts`, `Acquire`/`Release`, `accountOperation` 404/409).
  - [ ] `_run_generation`, `_run_generation_locked` (2 attempts + up to `BUSY_RETRIES` dengan delay & remaining budget check), `_run_generation_hedged` (2 akun paralel saat overload window aktif & `>=2` idle accounts & extra slot tersedia, cancel loser via `context.CancelFunc`).
  - [ ] `_THREAD_ACCOUNTS` bounded LRU map (max 2000 entries).
- **Verification Gate**:
  - Unit test `prompts_test.go`: parity output string untuk image/video/chat/tool prompts & `estimate_tokens` terhadap kasus di `tests/test_estimated_usage.py`, `tests/test_chat_vision.py`, `tests/test_reference_media.py`.
  - Unit test `concurrency_test.go`: concurrent leases tanpa double-booking akun, video hedge winner-takes-all & loser cancellation, busy retry budget.
  - Command: `cd muse2api/golang && go test -race ./internal/api/...`

### Phase 7: HTTP Server & Seluruh Endpoint Handlers (`/v1/*` & `/admin/*`)
- **File dibuat**:
  - `golang/internal/api/server.go`
  - `golang/internal/api/handlers_chat.go`
  - `golang/internal/api/handlers_media.go`
  - `golang/internal/api/handlers_rpc.go`
  - `golang/internal/api/handlers_admin.go`
  - `golang/internal/api/handlers_test.go`
- **Checklist & Edge-Case**:
  - [ ] Semua ~45 route pada Section 2 terdaftar dengan method, path, query, header, dan auth yang identik.
  - [ ] `Flusher` dipanggil setelah setiap SSE event di `/v1/chat/completions`, `/v1/responses`, `/v1/messages`.
  - [ ] `PATCH /admin/accounts/{aid}` membedakan field `proxy` absent vs `null` vs object (gunakan custom `Optional[T]` atau `map[string]json.RawMessage`).
  - [ ] `POST /v1/images/edits` mendukung `multipart/form-data` (streaming cap 40 MiB/file, 100 MiB total, max 10 file) dan `application/json`.
  - [ ] `POST /v1/images/tasks`: `Idempotency-Key` SHA-256 + `request_hash` (409 conflict) + active image task cap `>= 8` (429).
  - [ ] `GET/HEAD /v1/videos/{task_id}/content`: `video/mp4`, `Cache-Control: private, no-store`.
  - [ ] `GET /admin/extension`: zip in-memory `archive/zip` dengan prefix `muse2api-extension/` dan urutan direktori/file ter-sort.
  - [ ] `GET /admin/update/check`, `POST /admin/update/upgrade`, `POST /admin/repo/push` (git CLI + tarball fallback, mask token di error).
- **Verification Gate**:
  - HTTP handler test (`httptest`) mencakup: auth 401, OpenAI vs FastAPI error envelopes, CORS preflight, `/v1/models`, `/v1/chat/completions` (stream + non-stream + headers + approvals + tool_calls), `/v1/responses` (stream + non-stream), `/v1/messages` (stream + non-stream), `/v1/images/*`, `/v1/videos/*`, `/v1/threads/{id}/rename`, `/v1/approvals*`, dan seluruh `/admin/*`.
  - Command: `cd muse2api/golang && go test -race ./internal/api/...`

### Phase 8: Background Daemon, Entrypoint & Docker Packaging
- **File dibuat**:
  - `golang/internal/api/daemon.go`
  - `golang/cmd/muse2api/main.go`
  - `golang/Dockerfile`
  - `golang/docker-compose.yml`
- **Checklist & Edge-Case**:
  - [ ] Startup: mark stale `queued`/`processing` tasks as `failed`, `_seed_overload_from_tasks` (200 task terakhir), auto-generate `MUSE2API_KEY` ke `.env` jika kosong, jalankan `_keepalive_loop` goroutine.
  - [ ] `_keepalive_loop`: sleep 1s → `_cleanup_storage_sync` → `_check_update_sync(true)` → `_warmup_browser_sync` → loop setiap 15 menit (cleanup tiap 4 tick = 1 jam, update check, `run_keepalive_all(false)`).
  - [ ] Graceful shutdown (`SIGINT`/`SIGTERM`): cancel daemon context, `http.Server.Shutdown`, `engine.Stop()` (dispose contexts, close relays, reap Chromium).
  - [ ] `golang/Dockerfile`:
    - Stage 1: `FROM golang:1.23-bookworm AS builder` → `CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/muse2api ./cmd/muse2api`.
    - Stage 2: `FROM debian:bookworm-slim` → install paket apt identik dengan `Dockerfile` Python (`chromium`, `ffmpeg`, `fonts-wqy-zenhei`, `fonts-freefont-ttf`, `procps`, `tini`, `curl`, `git`, `ca-certificates`), copy binary `/app/muse2api`, copy `admin.html`, `version.json`, `extension/`, `tools/` dari repo root, `ENTRYPOINT ["/usr/bin/tini", "--"]`, `CMD ["/app/muse2api"]`.
  - [ ] `golang/docker-compose.yml`: `container_name: muse2api-go`, port `127.0.0.1:18611:18610`, `shm_size: '2gb'`, `init: true`, volume data terpisah untuk pengujian paralel sebelum cutover.
- **Verification Gate**:
  - `cd muse2api/golang && CGO_ENABLED=0 go build -o /tmp/muse2api ./cmd/muse2api && go test -race ./...`
  - `docker compose -f muse2api/golang/docker-compose.yml build` sukses tanpa error.

---

## 6. Side-by-Side Parity Test Plan (Go `:18611` vs Python `:18610`)

### 6.1 Persiapan Lingkungan Paralel (Aman untuk Data Produksi)
1. Pastikan container Python tetap berjalan di `http://127.0.0.1:18610`.
2. Untuk uji paralel awal (agar kedua container tidak saling berebut write ke `accounts.json` yang sama sekaligus), salin direktori `data/` ke `golang/data-parity/` (atau mount read-write hanya saat uji interoperabilitas volume secara bergantian).
3. Jalankan container Go di `http://127.0.0.1:18611` dengan `MUSE2API_KEY` dan `MUSE2API_PUBLIC_BASE` yang sama:
   ```bash
   docker compose -f muse2api/golang/docker-compose.yml up -d --build
   ```

### 6.2 Matriks Uji Paritas Otomatis (Contract & Schema Diff)

Jalankan skrip perbandingan HTTP terhadap `:18610` (Python) dan `:18611` (Go) dan pastikan status code, header kunci, serta struktur JSON identik:

| Kategori | Endpoint / Skenario | Kriteria Lulus 1:1 |
|---|---|---|
| **Health & Static** | `GET /`, `GET /admin`, `GET /healthz`, `GET /readyz`, `GET /v1/models` | Byte-for-byte HTML identik, JSON key set & tipe data identik, `Cache-Control` identik. |
| **Auth & Error Envelope** | Request tanpa key ke `/v1/models` dan `/admin/status`; payload invalid (`422`) ke `/v1/images/generations` dan `/admin/generation-queue` | `/v1/*` mengembalikan `{"error":{"message","type","param":null,"code"}}`; `/admin/*` mengembalikan `{"detail":...}`; tidak ada leak kredensial proxy di `422`. |
| **CORS** | `OPTIONS /admin/accounts` dengan `Origin: https://muse.ai` | Header `Access-Control-Allow-Origin`, `Allow-Methods`, `Expose-Headers`, `Max-Age` identik. |
| **Admin UI E2E** | Buka `http://127.0.0.1:18611/` di browser | Semua tab (`账号池`, `工作台`, `任务`, `媒体`, `设置`, `文档`) load tanpa console error; download `/admin/extension` menghasilkan zip valid. |
| **Chat Non-Stream & Stream** | `POST /v1/chat/completions` (`stream: false` & `stream: true`, `stream_options.include_usage: true`) | Non-stream: `X-Muse-Thread-Id`, `X-Muse-Account-Id`, `thread_id`, `account_id`, `usage`. Stream: chunk 1 `role:"assistant"`, token chunks, `finish_reason:"stop"`, usage chunk, `data: [DONE]`. |
| **Thread Continuity & Rename** | Chat turn 1 (`thread_title` set) → turn 2 dengan `thread_id` & `account_id` → `POST /v1/threads/{id}/rename` | Turn 2 mengingat konteks turn 1; `session.rename` mengembalikan `{"ok":true,"updated":true}`. |
| **Vision Chat** | `POST /v1/chat/completions` & `/v1/responses` dengan `image_url` / `input_image` (Data URL & public URL + uji SSRF blokir `http://127.0.0.1/...` → `400`) | Gambar terunggah & dibaca model; private IP ditolak `400`. |
| **Responses & Anthropic** | `POST /v1/responses` & `POST /v1/messages` (stream & non-stream) | Urutan named SSE events (`response.created`..`response.completed` dan `message_start`..`message_stop`) dan schema JSON identik. |
| **Approvals (HatchRpc)** | `GET /v1/approvals`, `POST /v1/approvals/decide`, serta chat yang memicu approval blocker | `pending` schema identik; `X-Muse-Pending-Approvals` + `pending_approvals` muncul pada chat blocker; `decide` berhasil meneruskan eksekusi. |
| **Image Gen, Edit & Tasks** | `POST /v1/images/generations` (url & b64_json), `POST /v1/images/edits` (multipart & JSON), `POST /v1/images/tasks` (dengan `Idempotency-Key` → 202 replay & 409 mismatch) | Full-image viewer `#62` mengambil resolusi penuh (`>=1000px`); file tersimpan di `data/media/` dan bisa diakses via `GET /v1/media/{name}`. |
| **Video Gen, Content & Thumb** | `POST /v1/videos` → poll `GET /v1/videos/{id}` → `GET/HEAD /v1/videos/{id}/content` → `GET /v1/media/{name}/thumbnail` | Video viewer `#81/#82` mengekstrak `.mp4` asli (bukan poster); `/content` mengembalikan `video/mp4`; `/thumbnail` menghasilkan JPEG `<=480x300`. |
| **Proxy & One-Tap Keepalive** | `POST /admin/accounts/{id}/proxy/test`, `POST /admin/accounts/{id}/keepalive`, `POST /admin/accounts/{id}/quota` | Exit IP terdeteksi via proxy; One-Tap & `/api/session` + `/vm/wake` berjalan lewat proxy terisolasi; quota EN/ZH ter-parse dan ter-cache. |

### 6.3 Uji Kompatibilitas Volume `/app/data` (Bidirectional) & Cutover
1. **Python → Go**: Hentikan Python sementara, mount volume `/app/data` asli ke container Go (`:18611`), verifikasi `GET /admin/accounts`, `GET /admin/tasks`, `GET /admin/media`, dan `GET /admin/generation-queue` membaca seluruh data lama tanpa error atau re-import.
2. **Go → Python (Rollback Safety)**: Lakukan mutasi via Go (update label/keepalive/create task), hentikan Go, nyalakan kembali Python (`:18610`), pastikan Python membaca `accounts.json`, `tasks.json`, dan `generation-queue.json` tanpa error atau kehilangan field.
3. **Cutover**: Setelah seluruh matriks parity & bidirectional volume test lulus 100%, pindahkan port `18610` ke container Go (`muse2api-go`) dan simpan image Python sebagai fallback rollback.
