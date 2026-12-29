# ShelfBox (`shelfbox`)

[![CI](https://github.com/jpaquay/shelfbox/actions/workflows/ci.yml/badge.svg)](https://github.com/jpaquay/shelfbox/actions/workflows/ci.yml)
[![License: CC BY-NC-SA 4.0](https://img.shields.io/badge/License-CC%20BY--NC--SA%204.0-lightgrey.svg)](https://creativecommons.org/licenses/by-nc-sa/4.0/)
[![Author: Jerome CG Paquay](https://img.shields.io/badge/Author-Jerome%20CG%20Paquay%20(%40jpaquay)-2563EB?logo=github&logoColor=white)](https://github.com/jpaquay)
[![Go 1.26](https://img.shields.io/badge/Go-1.26%20Single%20Binary-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![AI: Gemini Decision 2 + 4 + Live 1](https://img.shields.io/badge/AI-Gemini%20Decision%202%20%2B%204%20%2B%20Live%201-8E75B2?logo=googlegemini&logoColor=white)](https://ai.google.dev/)
[![Storage: SQLite | Firestore + GCS](https://img.shields.io/badge/Storage-SQLite%20%7C%20Firestore%20%2B%20GCS-FF6F00?logo=firebase&logoColor=white)](./docs/architecture.md)
[![Security: BYOK AES-256-GCM](https://img.shields.io/badge/Security-BYOK%20AES--256--GCM%20%2B%20Zero--Trust-16A34A)](./SECURITY.md)

**ShelfBox** is a lean, single-binary book and comic-strip (**Franco-Belgian BD**, manga, graphic novel) collection manager inspired by [Homebox](https://github.com/sysadminsmedia/homebox). It pairs zero-token **Gemini Decision 2** Pass 0 triage, **Gemini 4** adaptive tiled spine vision, and **Gemini Live 1** hands-free voice control with an embedded zero-build web UI — running either **self-hosted on pure-Go SQLite** (`modernc.org/sqlite` + FTS5) or **serverlessly on Google Cloud Run + Cloud Firestore + Cloud Storage + Firebase Auth**.

> 📝 **Engineering Write-Up:** [Pass 0 Before Pixels: Teaching ShelfBox to Read 370 Comic Spines with Gemini Decision 2](https://web3.netdev.be/blog/2026-12-18-shelfbox-gemini-decision-2-pass0-bookcase-vision/) — `23.5%` → `91.4%` primary single-shelf recall, `72.0%` deduplicated Union F1 across 370 BD albums, and `5/5` generative Pass 1 skips.

---

## ✨ Key Features

- 🧠 **Zero-Token Pass 0 Triage (`gemini-decision-2`) + Gemini 4 Spine Vision**:
  - **Pass 0 (`~0.9–1.3s`, `0` output tokens)**: Evaluates 14 calibrated classification & density questions on a low-resolution frame to reject non-book photos (`HTTP 422`), skip generative Pass 1 layout detection (`5/5` benchmarked photos), detect foliage/glare/clutter hazards, and route clear sparse shelves to fast **Gemini 4 Hydrogen** while sending dense/obscured shelves to **Gemini 4 Neon**.
  - **Adaptive 24%-Overlap Shelf Tiling**: Splits dense or multi-tier bookcase photos into pixel-width-aware overlapping crops (upscaled to `>= 900px` wide) across `VISION_TILE_WORKERS` (default `4`, configurable `1`–`12`) parallel workers, re-projects bounding boxes, prunes clipped cut-edge slivers, salvages truncated JSON, and validates ISBN-10/13 check digits mathematically.
  - **24h SHA-256 Scan Deduplication**: Re-uploading an identical photo + `scan_mode` returns the existing session instead of re-spending Gemini tokens.
- 🔎 **Guided & Batch Scan Confirmation**: Review detected spines card-by-card with a rotated spine crop bar and live internet metadata match picker (`Enter` to confirm & advance, `S` to skip), or confirm batches in bulk with **count-aware cross-photo duplicate skipping** (preserving genuine side-by-side copies in one photo while skipping overlapping bay shots).
- 📚 **Async Enrichment & Content-Addressed Cover Pool**:
  - 3 background workers query **Google Books**, **Open Library**, **Apple Books**, and **Wikipedia** (`fr`, `en`, `nl`) concurrently, with optional **Gemini 4 Hydrogen + Google Search** summary fallback and shared `catalog_cache` in Firestore.
  - SSRF-safe cover downloading resizes large images (`<= 480×720` JPEG q82) and deduplicates identical artwork globally under `shared/covers/{sha256}.{ext}` with versioned (`?v=<hash12>`) `private` `ETag` / `304` HTTP caching.
- 🗂️ **Franco-Belgian Comics (BD) & Series Gap Tracking**: Automatically groups series, parses Roman numerals & `Intégrale` runs, flags missing volumes (`#1, #2, #4` → highlights `+ #3`), and adds missing albums to your wishlist in one click.
- 📱 **Mobile-First Zero-Build UI & Theme Switcher**: Native `<dialog>` swipeable navigation drawer, frosted bottom tab bar, unified SVG icon cues across all menus and sidebar filters, FOUC-free Light/Dark/System icon switcher, progressive `BarcodeDetector` camera scanner, full-text search, hierarchical Locations (`Room › Bay › Shelf`), Labels, friend Loans, and **WCAG 2.1 AA** accessibility hardening (`aria-live` status/alert regions, `:focus-visible` outlines, dialog focus restoration, and HTML/URL escaping verified by `web/a11y_xss_test.go`).
- 🎙️ **Gemini Live 1 Voice Controls & Navigation**: Real-time bidirectional voice assistant (`GET /ws/voice` → `gemini-live-1`) with 16kHz mic streaming, 24kHz PCM playback, barge-in interruption, and live tool-calling to search your catalog, inspect series gaps, open items, switch themes, and navigate pages hands-free.
- ☁️ **Single-Container OR Multi-User Serverless GCP**:
  - **Local / K3s (`STORAGE_BACKEND=sqlite`)**: Pure-Go `shelfbox.db` (WAL + triggers) + `/data/{covers,scans}` with JSON, CSV, and `VACUUM INTO` backups.
  - **Cloud Run (`STORAGE_BACKEND=firestore`)**: Per-user isolated Cloud Firestore (`users/{uid}/...` with 60s in-memory snapshot caching) + Cloud Storage (`users/{uid}/covers/`, `scans/{uid}/` with 30-day lifecycle cleanup, `shared/covers/`) + Firebase Authentication (Google Sign-In).

---

## 🖼️ GUI Snapshots

### Collection Grid & Filters (Desktop)
![ShelfBox Collection Grid](docs/screenshots/gui-collection-desktop.png)

| Guided Shelf Confirmation & Pass 0 Telemetry | Series Gap Tracker |
|---|---|
| ![ShelfBox Guided Scan Review with Pass 0 Decision 2 Telemetry](docs/screenshots/gui-scan-guided-desktop.png) | ![ShelfBox Series Gap Tracker](docs/screenshots/gui-series-desktop.png) |

| AI Vision Settings, BYOK & Portable Backups | Mobile Responsive View (`390×844`) |
|---|---|
| ![ShelfBox Settings and Exports](docs/screenshots/gui-settings-desktop.png) | <img src="docs/screenshots/gui-mobile-collection.png" alt="ShelfBox Mobile Collection View" width="240"> |

---

## 🏗️ Architecture & Flows

### 1. Bookshelf Intake & Pass 0 Decision 2 Pipeline

```mermaid
flowchart TD
    Upload["Photo Upload (Client Resize via scan_config: 2560px single_shelf default / 3400px full_shelf)"] --> ApiScan["POST /api/scans (optional SSE event: progress)"]
    ApiScan --> SaveOrig["Save scans/ blob + create scan session"]
    SaveOrig --> Pass0["Pass 0: gemini-decision-2 (~1s, 0 output tokens, 14 questions)"]

    Pass0 -->|"contains_books < 0.20"| Reject422["HTTP 422: No books detected"]
    Pass0 -->|"single_item"| SingleFast["IdentifySingleItem (1 call)"]
    Pass0 -->|"decision_fast_shelf"| FastRoute["Direct Shelf Bands -> gemini-4-hydrogen"]
    Pass0 -->|"decision_single_shelf / multi_tier"| DirectBands["Direct Shelf Bands (Pass 1 Skipped) -> gemini-4-helium (Vertex -> gemini-4-hydrogen)"]
    Pass0 -->|"layout_fallback"| Pass1["Pass 1: Layout Band Detection"]

    FastRoute --> TilePlan
    DirectBands --> TilePlan
    Pass1 --> TilePlan

    TilePlan["Plan 24%-Overlap Horizontal Tiles (px-width cap <= 2 on <700px)"] --> Workers["Concurrent Pass 2 Workers (VISION_TILE_WORKERS, high single_shelf / ultra_high full_shelf)"]
    Workers --> Post["Cut-Edge Prune + Spatial/Metadata Merge + JSON Salvage + ISBN-10/13 Checksum"]
    Post --> Persist["Persist scan_candidates + triage_json + progress_json (SQLite WAL or Firestore)"]
    SingleFast --> Persist
```

### 2. Confirmation API, Deduplication & Async Enrichment

```mermaid
sequenceDiagram
    actor User as Web / Mobile UI
    participant API as ShelfBox Go API
    participant DB as SQLite or Firestore
    participant Workers as Enrich Workers (x3)
    participant Catalogs as Google Books / Open Library / Apple Books / Wikipedia / Gemini 4

    User->>API: POST /api/scans (photo + location_id + scan_mode)
    API-->>User: 201 Created (ScanSession + candidates + Pass 0 triage)

    alt Guided 1-by-1 Review
        User->>API: GET /api/scans/{id}/candidates/{cid}/lookup
        API->>Catalogs: SearchMatches (ISBN, series+vol, title+author)
        Catalogs-->>API: Ranked cover & synopsis candidates
        User->>API: POST /api/scans/{id}/candidates/{cid}/confirm
    else Batch Confirmation
        User->>API: POST /api/scans/{id}/confirm-batch (skip_duplicates=true)
        API->>DB: ListItemSignatures + count-aware BookMatchKeys check
        Note over API,DB: Skips overlapping bay duplicates while preserving same-photo multi-copies
    end

    API->>DB: CreateItem + Link Series + Update Search Index
    API->>Workers: Enqueue(item.ID)
    API-->>User: 200 OK (confirmed items + updated session)

    Workers->>Catalogs: Check catalog_cache or concurrent metadata + cover fetch
    Workers->>Workers: SSRF-safe cover resize + SHA-256 shared/covers/ dedup
    Workers->>DB: SetItemEnrichment (cover_path, summary, isbn13, publisher)
```

For deep-dive pipeline internals, storage interfaces, and the full REST/WebSocket API table, see [`docs/architecture.md`](./docs/architecture.md).

---

## 🔐 BYOK Google AI Studio Onboarding

In multi-user mode (`AUTH_MODE=firebase`), ShelfBox minimizes shared server API exposure with a shift-left **Bring Your Own Key (BYOK)** onboarding flow:

1. **Starter Pack Allowance**: Verified Google accounts (`email_verified == true`) receive a persistent starter allowance (default `5` scans + `5` voice sessions, bounded by per-IP burst limits and global daily caps) before connecting their own key.
2. **Guided 3-Step Setup Wizard**: In-app wizard guides users to `https://aistudio.google.com/apikey`, explains **Free Tier** (`gemini-4-hydrogen` + `gemini-live-1`, \$0 billing; Google policy allows Free Tier prompt review) vs. **Paid Tier** (`gemini-4-neon` unlocked, no training on prompts), and recommends restricting keys to the *Generative Language API*.
3. **Live Probe & AES-256-GCM Encrypted Vault**: `POST /api/settings/test-key` probes the pasted key before storing it encrypted at rest (`AES-256-GCM` with `uid:purpose` AAD via `KEY_ENCRYPTION_SECRET`). User keys are write-only (only masked `AIza…xxxx` fingerprint, tier, and validity status are shown in Settings) and never fall back silently to the shared server key if rejected (`HTTP 428 USER_KEY_INVALID`).

---

## 🚀 Quickstart & Deployment

### Local Go Server

```bash
cp .env.example .env
# Optional: set GEMINI_API_KEY in .env (or connect via the in-app Settings / BYOK wizard)
go run ./cmd/shelfbox
```

Open `http://localhost:8080`.

### Docker Compose

```bash
cp .env.example .env
docker compose up -d
```

### Kubernetes & Serverless GCP

- **Kubernetes / K3s**: Single-replica `Recreate` deployment with `ReadWriteOnce` PVC, `readOnlyRootFilesystem: true`, non-root `65532:65532`, Ingress, and NetworkPolicy — see [`k8s/`](./k8s/).
- **Google Cloud Run + Firestore + GCS + Firebase Auth**: Serverless multi-user setup & deploy guide — see [`deploy/gcp/SETUP_CLOUD_RUN.md`](./deploy/gcp/SETUP_CLOUD_RUN.md).

<details>
<summary><strong>⚙️ Full Environment Variables Reference (58 options)</strong></summary>

| Variable | Default | Description |
|---|---|---|
| `PORT` | `8080` | HTTP listen port |
| `HOST` | `0.0.0.0` | HTTP listen address |
| `DATA_DIR` | `./data` | Directory for `shelfbox.db`, `covers/`, and `scans/` (SQLite/local blob mode) |
| `STORAGE_BACKEND` | `sqlite` | Persistence driver: `sqlite` or `firestore` |
| `FIRESTORE_PROJECT_ID` | _(empty)_ | GCP project ID when `STORAGE_BACKEND=firestore` |
| `FIRESTORE_DATABASE_ID` | `(default)` | Cloud Firestore database ID |
| `GCS_BUCKET` | _(empty)_ | Cloud Storage bucket for covers & scan photos (empty = local `DATA_DIR`) |
| `AUTH_MODE` | `none` | Auth mode: `none` (single-user) or `firebase` (Google Sign-In multi-user) |
| `FIREBASE_PROJECT_ID` | _(empty)_ | Firebase project ID for RS256 ID token verification |
| `FIREBASE_API_KEY` | _(empty)_ | Public Firebase Web API key |
| `FIREBASE_AUTH_DOMAIN` | _(empty)_ | Firebase Auth domain (`<project>.firebaseapp.com`) |
| `FIREBASE_APP_ID` | _(empty)_ | Public Firebase Web App ID |
| `PUBLIC_BASE_URL` | _(empty)_ | Canonical public HTTPS URL (used by CSRF Origin guard) |
| `ALLOWED_ORIGINS` | _(empty)_ | Comma-separated allowed host/origin patterns for CSRF & WebSocket checks |
| `SESSION_SECRET` | _(empty)_ | Secret for HMAC-SHA256 `shelfbox_session` cookies |
| `KEY_ENCRYPTION_SECRET` | _(empty)_ | Master secret for AES-256-GCM encryption of user AI Studio API keys (required in `firebase`/`firestore` mode) |
| `ALLOW_SERVER_GEMINI_KEY` | `true` | Allow verified users to consume `STARTER_*` quota using the shared server `GEMINI_API_KEY` |
| `STARTER_SCAN_LIMIT` | `5` | Free starter shelf scans per verified account before connecting an AI Studio key |
| `STARTER_VOICE_LIMIT` | `5` | Free starter voice sessions per verified account before connecting an AI Studio key |
| `STARTER_QUICK_SCAN_LIMIT` | `25` | Free starter single-book cover / barcode scans per verified account |
| `SERVER_DAILY_SCAN_CAP` | `25` | Global daily server-key shelf-scan circuit breaker |
| `SERVER_DAILY_VOICE_CAP` | `25` | Global daily server-key voice session circuit breaker |
| `SERVER_DAILY_QUICK_SCAN_CAP` | `250` | Global daily server-key single-cover scan circuit breaker |
| `UNLIMITED_EMAILS` | _(empty)_ | Comma-separated verified Google account emails granted unlimited server-key scans & voice (bypasses starter, IP burst, and global daily caps) |
| `USER_QUOTA_OVERRIDES` | _(empty)_ | Per-email starter overrides (`email:scans:voice` or `email:scans:voice:quick_scans`) for verified accounts while keeping `STARTER_*` defaults for others |
| `GEMINI_API_KEY` | _(empty)_ | Server Google AI Studio API key for starter pack or single-user mode |
| `GEMINI_VISION_MODEL` | `gemini-4-helium` | Default Pass 2 shelf reader (`gemini-4-helium` [mapped to `gemini-4-hydrogen` on Vertex], `gemini-4-neon`, `gemini-4-hydrogen`, `gemini-4-carbon`, `gemini-3.8-flash`, `gemini-3.5-flash-lite`) |
| `GEMINI_SUMMARY_MODEL` | `gemini-3.5-flash-lite` | Fallback summary model when public APIs lack a synopsis |
| `GEMINI_LIVE_MODEL` | `gemini-live-1` | Bidirectional voice navigation model (`gemini-live-1`) |
| `GEMINI_SERVER_BACKEND` | `auto` | Execution backend: `auto`, `aistudio`, or `vertex` (alias `AI_BACKEND`; BYOK user keys always pin to AI Studio) |
| `VERTEX_PROJECT_ID` | *(empty)* | GCP project for Vertex AI ADC mode (alias `VERTEX_AI_PROJECT`, falls back to `GOOGLE_CLOUD_PROJECT`) |
| `VERTEX_LOCATION` | `us-central1` | Vertex AI region for vision/enrichment/live endpoints (alias `VERTEX_AI_LOCATION`) |
| `ENABLE_GEMINI_SEARCH_GROUNDING` | `false` | Opt-in Google Search grounding during enrichment summaries |
| `GEMINI_SUMMARY_THINKING_LEVEL` | `minimal` | Summary thinking budget (`minimal`, `low`, `medium`, `high`) |
| `GEMINI_SUMMARY_MAX_OUTPUT_TOKENS` | `256` | Hard output token cap per enrichment summary |
| `SERVER_DAILY_ENRICH_CAP` | `100` | Daily cap for shared server-key enrichment calls |
| `SERVER_DAILY_GROUNDING_CAP` | `50` | Daily cap for shared grounded search queries |
| `ENRICH_MISSING_BATCH_LIMIT` | `200` | Max items queued by bulk missing-metadata enrichment |
| `GEMINI_LIVE_VOICE` | `Puck` | Default prebuilt Gemini Live voice (`Puck`, `Aoede`, `Sulafat`, `Kore`, `Fenrir`, `Charon`, `Zephyr`, `Leda`) |
| `MAX_UPLOAD_MB` | `20` | Max uploaded photo size in MB |
| `SCAN_DEFAULT_MODE` | `single_shelf` | Default bookshelf scan mode (`single_shelf` or `full_shelf`), exposed via `/api/settings` `scan_config` |
| `SCAN_MAX_DIM_SINGLE_SHELF` | `2560` | Client-side max photo edge (px) for `single_shelf` uploads |
| `SCAN_MAX_DIM_FULL_SHELF` | `3400` | Client-side max photo edge (px) for `full_shelf` uploads |
| `SCAN_MAX_DIM_QUICK_IDENTIFY` | `1600` | Client-side max photo edge (px) for quick single-cover ID |
| `SCAN_MAX_DIM_COVER` | `1200` | Client-side max photo edge (px) for manual item cover uploads |
| `SCAN_POLL_INTERVAL_MS` | `2000` | UI polling interval (ms) for active `analyzing`/`processing` scan sessions |
| `SCAN_STREAM_KEEPALIVE_SEC` | `10` | SSE heartbeat interval (seconds) while streaming `POST /api/scans` progress |
| `VISION_SINGLE_SHELF_RESOLUTION` | `high` | Media resolution assigned to `single_shelf` Pass 2 tile workers |
| `VISION_FULL_SHELF_RESOLUTION` | `ultra_high` | Media resolution assigned to `full_shelf` Pass 2 tile workers |
| `VISION_TILE_TIMEOUT_SEC` | `75` | Per-tile Pass 2 Gemini call timeout (seconds) |
| `VISION_TILE_MAX_RETRIES` | `2` | Max retry attempts per Pass 2 tile on timeout or transient error |
| `VISION_TILE_RETRY_BASE_MS` | `500` | Base exponential backoff delay (ms) between Pass 2 tile retries |
| `VISION_TILE_WORKERS` | `4` | Max concurrent Pass 2 tile workers |
| `VISION_BOOKS_PER_TILE` | `20` | Target spines per horizontal tile before splitting |
| `VISION_MAX_TILES` | `14` | Hard cap on horizontal tiles generated per scan |
| `VISION_TRIAGE_TIMEOUT_SEC` | `12` | Pass 0 bookshelf `gemini-decision-2` triage timeout (seconds) |
| `VISION_SINGLE_TRIAGE_TIMEOUT_SEC` | `8` | Pass 0 single-cover `gemini-decision-2` triage timeout (seconds) |
| `HTTP_WRITE_TIMEOUT_SEC` | `240` | HTTP server `WriteTimeout` (seconds; SSE scans extend per-request write deadline) |

</details>

---

## 🧪 Testing & Live Evaluation

```bash
# Unit, regression & race tests (offline, mocked HTTP/WebSocket dependencies)
# Includes PRs #9-#15 suites: search/FTS5 & item validation (internal/db),
# vault edge cases (internal/crypto), CSP/HSTS & API/rate-limit/quota hardening
# (internal/api), aiclient/enrich/vision/voice edge cases, blob os.Root/symlink
# guards (internal/blob), Firebase auth hardening (internal/auth), and web
# a11y/XSS/sample reconciliation invariants (web)
go vet ./... && go test -count=1 -race -v ./...

# Targeted package runs (fast iteration)
go test -count=1 -race ./internal/db ./internal/crypto ./internal/blob ./internal/auth
go test -count=1 -race ./internal/api ./internal/aiclient ./internal/enrich ./internal/vision ./internal/voice ./web

# Validate zero-build vanilla ES modules, Firestore rules, and live smoke auditor tests
for f in web/*.js web/views/*.js web/locales/*.js; do node --check "$f"; done
node --test tests/firestore-rules/firestore.rules.test.mjs
node --test scripts/audit_live_site.test.mjs

# Optional live vision benchmark against a custom image manifest
SHELFBOX_EVAL_MANIFEST=/path/to/manifest.json \
SHELFBOX_EVAL_OUT=/path/to/eval.json \
GEMINI_API_KEY=... \
  go test -v -run TestLiveEval -timeout 360s ./internal/vision

# Multi-run variance & capture A/B (e.g. Iter 6 capture set, 2 runs per frame)
SHELFBOX_EVAL_SET=iter6-capture \
SHELFBOX_EVAL_RUNS=2 \
SHELFBOX_EVAL_MANIFEST=/path/to/iter6-manifest.json \
SHELFBOX_EVAL_OUT=/path/to/iter6-eval.json \
GEMINI_API_KEY=... \
  go test -v -run TestLiveEval -timeout 600s ./internal/vision
```

---

## 🛡️ Security

ShelfBox enforces AES-256-GCM BYOK secret encryption (`enc:v3:`/`enc:v2:` with HKDF-SHA256 and `uid:purpose` AAD), zero-trust [`firestore.rules`](./firestore.rules) (denying direct client SDK access), strict CSP (`style-src-elem 'self'`, `style-src-attr 'none'`, `frame-ancestors 'none'`) with HTTPS-only HSTS preload, CSRF `Origin`/`Sec-Fetch-Site` guards, Firebase JWT/UID/cert-cache validation, `os.Root` symlink-safe blob containment, transactional SQLite/quota bounds, sharded rate limiting, redacted API error responses, SSRF-safe outbound cover fetching, and safe DOM escaping (`web/a11y_xss_test.go`). See [`SECURITY.md`](./SECURITY.md) for the security baseline and private vulnerability reporting.

---

## 🤝 Contributing

Contributions, issues, and feature requests are welcome! Please review [`CONTRIBUTING.md`](./CONTRIBUTING.md) before submitting pull requests.

---

## 👏 Credits & Author

Designed, architected, and maintained by **Jerome CG Paquay (`@jpaquay`)** — [https://github.com/jpaquay](https://github.com/jpaquay).

---

## 📜 License

This project is licensed under the **Creative Commons Attribution-NonCommercial-ShareAlike 4.0 International License (`CC BY-NC-SA 4.0`)** — Copyright © 2026 **Jerome CG Paquay (`@jpaquay`)**. See [`LICENSE.md`](./LICENSE.md) for full legal terms.

<!-- BEGIN_FOOTER -->
---
*Built with ❤️ by the Agentic Platform Team at ⚡[web3.netdev.be](https://web3.netdev.be/)⚡*
<!-- END_FOOTER -->
