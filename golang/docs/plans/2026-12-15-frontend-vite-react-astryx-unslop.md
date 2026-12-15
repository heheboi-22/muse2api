# Muse2API — Frontend Overhaul Plan (Vite + React 19 + Astryx + Unslop)

Date: 2026-12-15  
Branch: `my-fork`  
Scope: `muse2api/frontend/` (new SPA) + `muse2api/golang/` (static SPA serving & Docker multi-stage build)  
Legacy preservation: `muse2api/admin.html` and `muse2api/web/` remain untouched in the repository (not served by `muse2api-go`).

---

## 1. Locked Decisions

1. **Serving strategy:** `muse2api-go` serves **only** the new Vite production bundle (`frontend/dist/`). Legacy `admin.html` and `web/` stay intact in git for Python (`app.py`) compatibility, but are no longer served by the Go server.
2. **Design system & stack:** Vite + React 19 + TypeScript + **Meta Astryx** (`@astryxdesign/core`, `@astryxdesign/theme-stone`, `@astryxdesign/cli`), managed with `pnpm`.
3. **Theme modes:** 3-way theme selector (**Light / Dark / System**), persisted in `localStorage` (`muse2api_theme`) and synchronized with `prefers-color-scheme` and Astryx's theme provider without flash-of-wrong-theme on load.
4. **Language:** **English only** (no i18n layer). Crisp, direct engineering copy.
5. **Full feature migration + Webhooks view:** Migrate all 7 existing views (**Account Pool**, **Cookie Helper**, **Tasks**, **Media Library**, **Playground**, **API Docs**, **Settings**) and add a dedicated **Webhooks** monitor view.
6. **Design craft:** Follow [`heydamir/unslop`](https://github.com/heydamir/unslop) methodology — define a product-grounded direction up front, eliminate generic AI-dashboard slop, and apply ordered refinement passes before shipping.

---

## 2. Unslop Design Direction

### Five-Line Product Direction
- **Product:** Operational API gateway and Muse.ai account-pool console for self-hosters managing cookies, proxies, quotas, webhooks, and media generation tasks.
- **Audience:** Technical operator checking health at a glance, debugging failed accounts/webhooks, or testing OpenAI/Anthropic-compatible endpoints.
- **Character:** Quiet, utilitarian, precision instrument — dense enough for real ops work, airy enough to scan in two seconds.
- **Surface & Color:** Flat tinted stone-neutral canvas (`@astryxdesign/theme-stone`), hairline 1px borders instead of heavy shadows, three clear text roles (primary, secondary, muted), and one restrained accent reserved for primary actions and active states; semantic status colors (ok / warn / error) only on small status indicators and badges.
- **anti-slop stance:** Zero decorative gradients, zero neon glows, zero nested "card inside card" wrappers, zero emoji in UI chrome/buttons, zero identical 3-box marketing KPI rows.

### Ordered Unslop Passes (Applied During & After Implementation)
1. **Spacing:** Strict 4px rhythm (`4 / 8 / 12 / 16 / 24 / 32`). Equal elements share equal heights/padding; table columns, icons, labels, and numeric cells (`tabular-nums`) align on clean vertical axes.
2. **Color:** Strip any ad-hoc hex values; route all surfaces, borders, and states through Astryx CSS tokens. Verify WCAG AA contrast in both Light and Dark modes.
3. **Icons:** Single consistent vector icon set (`lucide-react`, 16px in controls/nav, 14px inline, `strokeWidth={1.75}`). Replace all legacy emojis (`📦`, `🔑`, `⏳`, etc.).
4. **Copy:** Short, scannable labels and status lines. Remove repetitive helper paragraphs; keep inline hints to one concise line where genuinely needed.
5. **Typography:** Clear hierarchy — page title (`20px–22px`, semibold), section headers (`14px–15px`), body (`14px`), metadata/timestamps/IDs (`12px–13px` monospace for IDs, keys, URLs, and counts).
6. **Layout:** Fixed compact sidebar (`220px` desktop, collapsible drawer on mobile) + slim top utility bar (health summary, auto-refresh indicator, API key button, Light/Dark/System switcher). Use full-width operational tables and slide-over drawers/dialogs for editing Proxy, Webhook, and Cookie details instead of sprawling inline forms.
7. **Visuals & Motion:** Subtle, fast transitions (`120–180ms` ease-out) only for drawer/modal/toast feedback; skeleton loading states instead of layout jumps; crisp media thumbnails with clean lightbox preview.

---

## 3. Repository Structure & Tech Stack (`muse2api/frontend/`)

```text
muse2api/frontend/
├── index.html
├── package.json
├── pnpm-lock.yaml
├── tsconfig.json
├── vite.config.ts
└── src/
    ├── main.tsx
    ├── App.tsx
    ├── styles/
    │   └── app.css                # Astryx CSS imports (fonts, reset, astryx, theme) + minimal layout utilities
    ├── lib/
    │   ├── api.ts                 # Typed fetch wrapper (x-api-key header, error parsing, abort support)
    │   ├── types.ts               # Exact TypeScript models mirroring Go API responses
    │   ├── theme.tsx              # Light / Dark / System provider syncing Astryx + data-theme
    │   ├── auth.tsx               # API key state (localStorage) + 401 prompt handling
    │   └── format.ts              # Relative time, expiry countdown, byte/latency formatting
    ├── components/
    │   ├── AppShell.tsx           # Sidebar nav, top bar, mobile drawer, health strip
    │   ├── StatusDot.tsx          # Semantic status dot + label
    │   ├── EmptyState.tsx         # Restrained empty/error state
    │   ├── CodeBlock.tsx          # Monospace copyable snippet
    │   └── drawers/
    │       ├── AddAccountDialog.tsx
    │       ├── ProxyDialog.tsx
    │       ├── WebhookDialog.tsx
    │       └── ReloginDialog.tsx
    └── pages/
        ├── AccountsPage.tsx       # Account pool table, keepalive, quota, proxy/webhook quick triggers
        ├── WebhooksPage.tsx       # Dedicated per-account webhook watcher status, test & config
        ├── CookieHelperPage.tsx   # Browser extension download, userscript, manual import
        ├── TasksPage.tsx          # Generation tasks list, filter, detail inspection, delete/clear
        ├── MediaPage.tsx          # Media grid, multi-select batch delete, lightbox preview
        ├── PlaygroundPage.tsx     # Chat (streaming SSE + thread_id), Image, Video testers
        ├── DocsPage.tsx           # Quickstart & OpenAI/Anthropic/Approval/Webhook API examples
        └── SettingsPage.tsx       # API key view/rotate, generation queue config, repo update check/upgrade
```

### Dependencies
- Core: `react` (^19), `react-dom` (^19), `react-router-dom` (^7), `lucide-react`
- Design system: `@astryxdesign/core`, `@astryxdesign/theme-stone`, devDep `@astryxdesign/cli` (run `pnpm exec astryx init` during scaffolding so component docs and conventions are locally queryable)
- Tooling: `vite`, `@vitejs/plugin-react`, `typescript`, `@types/react`, `@types/react-dom`

---

## 4. Client Routing & Go Backend Integration

### Avoiding Route Collisions with `/admin/*` APIs
Backend APIs live under `/v1/*`, `/admin/*`, `/healthz`, and `/readyz`. To guarantee zero overlap:
- **SPA client routes:**
  - `/` → Accounts (default landing view)
  - `/webhooks` → Webhooks Monitor
  - `/cookie-helper` → Cookie Helper
  - `/tasks` → Tasks
  - `/media` → Media Library
  - `/playground` → Playground
  - `/docs` → API Docs
  - `/settings` → Settings
- **`/admin` redirect:** `GET /admin` returns `302 Found` → `/` so existing bookmarks continue working seamlessly.

### Go Static & SPA Serving (`golang/internal/api/server.go`)
- Replace `handleAdminHTML` with a dedicated SPA handler backed by `filepath.Join(s.BaseDir, "frontend", "dist")`:
  - Serves hashed static assets under `/assets/*` with `Cache-Control: public, max-age=31536000, immutable`.
  - Serves root static files (`favicon.svg`, etc.) if present in `frontend/dist`.
  - Serves `frontend/dist/index.html` with `Cache-Control: no-store, no-cache, must-revalidate` for `/` and any unmatched non-API `GET` route (never intercepting `/v1/*`, `/admin/*`, `/healthz`, `/readyz` so missing API routes still return JSON `404`).
- **Vite dev proxy (`vite.config.ts`):** Proxy `/admin/*`, `/v1/*`, `/healthz`, `/readyz` to `http://127.0.0.1:18610` for instant HMR local development.

### Multi-Stage Docker Build (`golang/Dockerfile`)
Add a `frontend-builder` stage before `runtime`:
```dockerfile
FROM node:24-slim AS frontend-builder
WORKDIR /src/frontend
RUN corepack enable
COPY frontend/package.json frontend/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY frontend/ ./
RUN pnpm build
```
In `runtime`:
- Remove `COPY admin.html ...` and `COPY web ...` from runtime serving (keep `version.json`, `extension`, `tools`), and copy:
  `COPY --from=frontend-builder /src/frontend/dist /app/frontend/dist`
- Keep `admin.html` and `web/` untouched in git so root Python `Dockerfile` / `app.py` stays unaffected.

---

## 5. Screen-by-Screen Feature Parity Matrix

| Screen | Backend Endpoints Used | Key UX Details (Unslop) |
|---|---|---|
| **App Shell & Auth** | `GET /admin/status`, `GET /admin/keepalive/status`, `GET /admin/update/check` | Slim top bar: service/browser status dots, auto-refresh toggle, API key trigger, 3-way Light/Dark/System toggle. Clean inline API-key prompt when unauthenticated (`401`) instead of broken partial renders. |
| **Accounts (`/`)** | `GET/POST /admin/accounts`, `PATCH/DELETE /admin/accounts/{aid}`, `POST .../test`, `.../keepalive`, `.../quota`, `.../cookies`, `.../proxy/test`, `POST /admin/accounts/keepalive`, `POST /admin/relogin`, `POST /admin/quota` | Compact operational table: Account/Label, Status & Expiry, Quota bar, Proxy badge, Webhook status pill, Usage count, Action menu. Slide-over/modal editors for Add Account, Proxy, Webhook, and Relogin. |
| **Webhooks (`/webhooks`)** | `GET /admin/webhooks/status`, `POST /admin/accounts/{aid}/webhook`, `POST /admin/accounts/{aid}/webhook/test` | Dedicated monitor showing every account's watcher state (`running`, `connected`), target URL, event subscriptions, `last_poll_at`, `last_event_at`, `delivered_count`, `failed_count`, `last_error`, plus one-click **Test** and **Configure** actions. |
| **Cookie Helper (`/cookie-helper`)** | `GET /admin/extension`, `GET /admin/extension/files`, `GET /admin/cookie-helper`, `POST /admin/accounts` | Two-column structured guide: Browser Extension (ZIP download + install steps) and Userscript / Manual Cookie Paste directly into Add Account. |
| **Tasks (`/tasks`)** | `GET /admin/tasks`, `DELETE /admin/tasks/{tid}`, `POST /admin/tasks/clear` | Filterable table (All / Image / Video / Failed / Processing) with live polling while active tasks exist, prompt preview, duration, status badge, and safe clear confirmation. |
| **Media (`/media`)** | `GET /admin/media`, `GET /v1/media/{name}`, `GET /v1/media/{name}/thumbnail`, `POST /admin/media/delete`, `DELETE /admin/media/{name}` | Clean responsive thumbnail grid, subtle selection checkboxes with floating batch-delete bar, click-to-open lightbox with direct URL copy and download. |
| **Playground (`/playground`)** | `GET /v1/models`, `POST /v1/chat/completions` (SSE + non-stream + `thread_id`), `POST /v1/images/generations`, `POST /v1/videos`, `GET /v1/approvals`, `POST /v1/approvals/decide` | Mode switcher (Chat / Image / Video / Approvals). Clean split workspace: parameters & prompt on left, live output / streaming response / rendered media on right. |
| **API Docs (`/docs`)** | Uses `public_base` from `GET /admin/status` | Tabbed copyable `curl` / JS / Python examples for Chat (with `thread_id`), Vision, Images, Videos, Approvals, and Outbound Webhooks. |
| **Settings (`/settings`)** | `GET /admin/apikey`, `POST /admin/apikey/rotate`, `GET/PUT /admin/generation-queue`, `GET /admin/update/check`, `POST /admin/update/upgrade` | Grouped flat settings sections with hairline dividers: API Key management, Generation Queue concurrency & timeout controls, Deployment & Version status. |

---

## 6. Phased Execution Plan

1. **Phase 1 — Scaffold & Foundation:**
   - Initialize `muse2api/frontend/` with Vite + React 19 + TypeScript + `@astryxdesign/core` + `@astryxdesign/theme-stone` + `@astryxdesign/cli` (`pnpm exec astryx init`).
   - Build `theme.tsx` (Light/Dark/System), `auth.tsx`, typed `api.ts` + `types.ts`, and `AppShell.tsx`.
2. **Phase 2 — Core Operations (Accounts + Webhooks + Settings):**
   - Implement `AccountsPage`, `ProxyDialog`, `WebhookDialog`, `AddAccountDialog`, `ReloginDialog`, `WebhooksPage`, and `SettingsPage`.
3. **Phase 3 — Generation, Assets & Dev Tools:**
   - Implement `TasksPage`, `MediaPage`, `PlaygroundPage` (including SSE streaming + approvals), `CookieHelperPage`, and `DocsPage`.
4. **Phase 4 — Go SPA Serving & Docker Integration:**
   - Update `golang/internal/api/server.go` (SPA static serving + `/admin` redirect + unit tests in `golang/internal/api/server_spa_test.go`).
   - Update `golang/Dockerfile` with `frontend-builder` stage.
5. **Phase 5 — Unslop Review & Verification:**
   - Run full 9-pass Unslop audit across Light and Dark modes (desktop + mobile widths), fixing spacing, contrast, alignment, and copy tightness.
   - Verify:
     - `cd muse2api/frontend && pnpm tsc --noEmit && pnpm build`
     - `cd muse2api/golang && go vet ./... && go build ./... && go test -race ./...`
     - Rebuild & deploy via `tmux`: `cd muse2api/golang && HOME=/root docker compose up -d --build` (default builder `labkom`).
     - Smoke-test `/`, `/webhooks`, `/admin` redirect, `/admin/status`, `/admin/webhooks/status`, and `/v1/models` on `http://127.0.0.1:18610`.
