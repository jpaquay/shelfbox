# ShelfBox Architecture & API Reference

## Vision & Intake Pipeline Design

ShelfBox processes uploaded bookshelf photographs through an adaptive, multi-stage pipeline in `internal/vision/` configured dynamically from `internal/config/config.go` (`SCAN_*`, `VISION_*`, `HTTP_WRITE_TIMEOUT_SEC`) and exposed to the browser via `GET /api/settings` (`scan_config`):

1. **Pass 0 — Zero-Token Triage (`decision.go` / `gemini-decision-2`)**:
   - Calls `/v1beta/decisions` (`MediaResolutionLow`, bounded by `VISION_TRIAGE_TIMEOUT_SEC`, `0` output tokens) with 14 structured `noul` (yes/no), `choice`, and `score` questions.
   - Outputs `ScanTriage` telemetry (`route`, `skipped_pass1`, `reader_model`, `tile_count`, foliage/glare/narrow-spine/clutter probabilities).
   - Rejects non-book images early with `ErrNoBooksDetected` (`HTTP 422`).
2. **Tile Planning (`tile.go`)**:
   - Defaults to `single_shelf` (`SCAN_DEFAULT_MODE=single_shelf`) unless `full_shelf` is chosen. Uses Pass 0 coarse vertical boundaries (`decision_single_shelf`, `decision_fast_shelf`, `decision_multi_tier`) when confidence thresholds are met, bypassing generative Pass 1 layout calls.
   - Falls back cleanly to Pass 1 (`detectShelfBands` on `DefaultLayoutVisionModel`, resolving `gemini-4-helium` to `gemini-4-hydrogen` on Vertex AI ADC) if Pass 0 is unavailable or uncertain.
   - Splits wide dense bands into horizontal overlapping tiles (`24%` overlap, capped at `<= 2` splits on narrow `< 700px` portrait images, up to `VISION_MAX_TILES`, bilinearly upscaled to `>= 900px` width) and assigns `VISION_SINGLE_SHELF_RESOLUTION` (`high`) for `single_shelf` or `VISION_FULL_SHELF_RESOLUTION` (`ultra_high`) for `full_shelf`.
3. **Pass 2 Workers & Live Progress Streaming (`gemini.go`, `tile.go`, `isbn.go`, `dedup.go`, `handlers_scans.go`)**:
   - Runs up to `VISION_TILE_WORKERS` concurrent tile workers with `VISION_TILE_TIMEOUT_SEC` and `VISION_TILE_MAX_RETRIES` retries, dynamically assembling collection & hazard prompts (`buildAdaptiveTilePrompt`) and mapping `gemini-4-helium` transparently to `gemini-4-hydrogen` on Vertex AI ADC while retaining `gemini-4-helium` on AI Studio BYOK.
   - Emits live `ScanProgress` updates (`stage`, `message`, `tiles_total`, `tiles_completed`, `tile_retries`, `books_found`, `elapsed_ms`, `updated_at`) persisted in `progress_json` (SQLite `migrateV3` / Firestore) and streamed as Server-Sent Events (`event: progress`, `Accept: text/event-stream` or `?stream=1`, with `SCAN_STREAM_KEEPALIVE_SEC` heartbeats and cleared write deadlines), while the UI automatically polls active `analyzing`/`processing` scans at `SCAN_POLL_INTERVAL_MS`.
   - Re-projects tile coordinates to global `[0..1000]`, prunes internal cut-edge slivers, merges overlap duplicates without collapsing same-tile physical duplicates, salvages complete JSON items if truncated (`recoverTruncatedItems`), filters generic placeholders (`isPlaceholderTitle`), and strips invalid ISBNs (`SanitizeISBN` modulo-10/11).
4. **Decision-Routed Single-Book Cover Scan (`POST /api/quick-identify`, `TriageSingleItem`)**:
   - Runs a 5-question `gemini-decision-2` gate (`0` output tokens) to reject non-books (`422`), route crisp covers/ISBN barcodes to `gemini-3.5-flash-lite` (`<=1024px`, `ThinkingLevelMinimal`), escalate degraded/spine shots to `gemini-4-helium`, and automatically retry on `gemini-4-helium` if the fast path returns empty/unusable output.

## Storage Backends, Caching & Media Deduplication (`internal/db/`, `internal/blob/`, `internal/enrich/`)

ShelfBox programs against unified `db.Store` and `blob.Store` interfaces with tenant scoping via `db.WithUserID`:

- **SQLite (`STORAGE_BACKEND=sqlite`, default)**: Pure-Go `modernc.org/sqlite` with `WAL` mode, `foreign_keys = ON`, `busy_timeout = 5000`, and an FTS5 virtual table (`items_fts`) kept in sync via triggers (`migrations/001_init.sql` + `migrateV2` + `migrateV3` for `progress_json`). Media lives in `DATA_DIR/{covers,scans,shared/covers}`.
- **Cloud Firestore + Cloud Storage (`STORAGE_BACKEND=firestore`, `GCS_BUCKET=...`)**:
  - **Firestore Per-User Isolation & Snapshot Cache**: User library data is isolated under `users/{uid}/{items,series,locations,labels,scan_sessions,settings}` with a 60-second write-invalidated in-memory snapshot cache (`fsUserSnapshot`) for low-read single-pass hydration. Direct client Firestore SDK access is unconditionally denied in [`firestore.rules`](../firestore.rules).
  - **Shared Metadata Cache (`catalog_cache/{isbn13}_{lang}`)**: Global server-managed cache preventing redundant Google Books / Open Library / Gemini enrichment calls across users.
  - **GCS Tenant Isolation, Shared Covers & 30d Scan Lifecycle**: Per-user custom covers live at `users/{uid}/covers/{file}`, content-addressed public covers (resized `<= 480×720` JPEG q82) live at `shared/covers/{sha256}.{ext}` (served on `/api/items/{id}/cover?v=<hash12>` with `ETag` + `If-None-Match` → `304` and `Cache-Control: private, max-age=31536000, immutable` when `?v=` matches, or `private, no-cache` unversioned), and raw scan uploads live at `scans/{uid}/{file}` with a 30-day GCS lifecycle deletion rule ([`deploy/gcp/gcs-lifecycle.json`](../deploy/gcp/gcs-lifecycle.json)).

## Authentication, BYOK Vault & Gemini Live 1 Voice (`internal/auth/`, `internal/crypto/`, `internal/voice/`)

- **Firebase Auth (`AUTH_MODE=firebase`)**: Uses Firebase JS SDK `13.5.1` with a dedicated Firebase-managed OAuth 2.0 Web Client (`https://<project>.firebaseapp.com/__/auth/handler`) and `Referrer-Policy: strict-origin-when-cross-origin` so HTTP referrer-restricted Web API keys receive origin-only `Referer` headers. The Go backend requires `STORAGE_BACKEND=firestore` in Firebase mode, verifies Google Sign-In RS256 ID tokens against Google's X.509 certificates, mints `HttpOnly` HMAC-SHA256 `shelfbox_session` cookies with monotonic `session_revoked_after` revocation (blocking pre-logout ID tokens and failing closed on store errors), and enforces `Origin`/`Sec-Fetch-Site` CSRF guards across state-changing REST routes and `/ws/voice`. Static `WebFS` assets rewrite ES module imports with atomic `?v=<hash>` versions and serve pre-compressed `gzip` + `ETag`/`304` responses (leaving dynamic `/api/*` responses uncompressed against BREACH).
- **BYOK Vault & Starter Quotas (`internal/crypto/vault.go`, `internal/api/quota.go`, `internal/vision/keycheck.go`)**:
  - Encrypts user Google AI Studio keys at rest with AES-256-GCM (`enc:v1:` / `enc:v2:` / length-prefixed `enc:v3:` with transparent re-encryption) bound to `uid:gemini_api_key` AAD via `KEY_ENCRYPTION_SECRET`.
  - Probes keys live via `POST /api/settings/test-key` (`gemini-4-hydrogen` vs. `gemini-4-neon`), auto-tunes Free Tier keys to `gemini-4-hydrogen`, never falls back silently to the shared server key (`428 USER_KEY_INVALID`), and bounds shared starter pack consumption per verified account and daily server cap (supporting both Vertex AI ADC via `GEMINI_SERVER_BACKEND=vertex` and shared `GEMINI_API_KEY`).
- **Gemini Live 1 Voice (`GET /ws/voice`)**: Bidirectional WebSocket bridge (`gemini-live-1`) streaming 16kHz PCM mic audio and 24kHz PCM spoken responses, with real-time `toolCall` execution (`navigate_to`, `search_collection`, `open_item`, `get_library_stats`, `get_series_gaps`, `list_locations`, `set_theme`, `open_quick_add`, `update_reading_status`) that dispatches `UI_ACTION` updates directly to the web UI.

## REST & WebSocket API Endpoints (`internal/api/server.go`)

| Group | Method & Path | Purpose |
|---|---|---|
| Health | `GET /livez`, `GET /healthz`, `GET /readyz` | Public liveness (`/livez` for Cloud Run external checks, `/healthz` for container probes) and storage readiness (`/readyz`) |
| Stats & BYOK Settings | `GET /api/stats`, `GET/PUT /api/settings`, `POST /api/settings/test-key`, `DELETE /api/settings/api-key`, `POST /api/enrich/missing` | KPIs, quota/BYOK vault state, live key probe, key deletion, bulk enrichment |
| Items | `GET/POST /api/items`, `GET/PUT/DELETE /api/items/{id}` | CRUD + FTS5/in-memory search, location subtree, label, type, status, loaned, series filters |
| Covers & Loans | `GET/POST/DELETE /api/items/{id}/cover`, `POST /api/items/{id}/enrich`, `POST /api/items/{id}/loan`, `POST /api/items/{id}/return` | Shared (`ETag` + `304`) & custom cover serving, SSRF-safe caching, enrich, loans |
| Series | `GET /api/series`, `GET/PUT /api/series/{id}`, `POST /api/series/{id}/wishlist-missing` | Series aggregation, integer gap calculation, one-click wishlist creation |
| Locations & Labels | `GET/POST/PUT/DELETE /api/locations...`, `GET/POST/PUT/DELETE /api/labels...` | Recursive room/bay/shelf tree and color-coded tags |
| Lookup & Quick ID | `GET /api/lookup`, `POST /api/quick-identify` | Concurrent Google Books / Open Library / Apple Books / Wikipedia search & single-cover/barcode ID |
| Bookshelf Scans | `GET/POST /api/scans`, `GET/DELETE /api/scans/{id}`, `GET /api/scans/{id}/image` | Scan session lifecycle (24h SHA-256 dedup), SSE live progress (`stream=1`), `progress_json`, stored photo serving, and Pass 0 `triage` telemetry |
| Scan Review | `GET /api/scans/{id}/candidates/{cid}/lookup`, `POST .../confirm`, `.../skip`, `.../reopen`, `POST /api/scans/{id}/candidates`, `POST /api/scans/{id}/confirm-batch`, `POST /api/scans/{id}/skip-batch` | Guided 1-by-1 and batch confirmation with count-aware `skip_duplicates` |
| Auth | `GET /api/auth/config`, `GET /api/auth/me`, `POST /api/auth/session`, `POST /api/auth/logout` | Public Firebase Web config and `shelfbox_session` cookie lifecycle |
| Voice | `GET /api/voice/status`, `GET /ws/voice` | Gemini Live 1 capability metadata and bidirectional audio/tool WebSocket bridge |
| Exports | `GET /api/export/json`, `GET /api/export/csv`, `GET /api/backup/db` | Portable JSON/CSV exports and live SQLite `VACUUM INTO` snapshot (`sqlite` backend) |

## Published Write-Up

- **Technical Monograph**: [Pass 0 Before Pixels: Teaching ShelfBox to Read 370 Comic Spines with Gemini Decision 2](https://web3.netdev.be/blog/2026-12-18-shelfbox-gemini-decision-2-pass0-bookcase-vision/) — documents the 370-album Franco-Belgian BD benchmark, 5 evaluation rounds (`23.5%` recall → `72.0%` deduplicated Union F1, `91.4%` primary single-shelf recall), and Pass 0 `gemini-decision-2` latency/routing results.
