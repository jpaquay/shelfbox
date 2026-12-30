# Security Policy

We take the security of **`shelfbox`** and user data seriously. This policy outlines supported versions, built-in security controls across both self-hosted and Google Cloud deployments, and how to report vulnerabilities privately.

---

## Supported Versions

| Branch / Version | Supported |
| :--- | :---: |
| `main` (latest) | ✅ Yes |
| Older commits / forks | ❌ No |

---

## Security Architecture & Built-In Controls

### 1. Shift-Left BYOK API Key Vault (`internal/crypto`, `internal/vision/keycheck.go`)
- **Envelope Encryption at Rest:** User-supplied Google AI Studio API keys are encrypted server-side before persistence in SQLite or Firestore using **AES-256-GCM** with HKDF-SHA256 key derivation (`enc:v2:` by default, `enc:v3:` with length-prefixed AAD when `uid`/`purpose` contains `:`, and backward-compatible decryption/transparent upgrade of legacy SHA-256 `enc:v1:` ciphertexts) and per-user UID-bound Additional Authenticated Data (`uid:purpose`), keyed from `KEY_ENCRYPTION_SECRET`.
- **Fail-Fast Production Guard:** When `AUTH_MODE=firebase` or `STORAGE_BACKEND=firestore`, ShelfBox refuses to start unless `KEY_ENCRYPTION_SECRET` is set (`cmd/shelfbox/main.go`).
- **Write-Only Responses:** Raw API keys are never returned to the browser. Settings and quota APIs expose only non-secret metadata: masked fingerprint (`AIza…xxxx`), detected tier (`free` / `paid`), and status (`valid` / `invalid`).
- **Live Key Probe & Safe Failure:** `POST /api/settings/test-key` probes `gemini-4-helium` and `gemini-4-neon` before saving, automatically selects Free-Tier-compatible models when needed, and marks rejected user keys `invalid` (`HTTP 428 USER_KEY_INVALID`) without silently falling back to a shared server key.
- **Error Redaction:** `crypto.RedactSecrets` scrubs API key, OAuth/refresh/JWT token, `shelfbox_session` cookie, and PEM private key patterns from error messages returned to clients or persisted logs (edge cases covered by `internal/crypto/vault_edge_test.go`).

### 2. Authentication, Sessions, CSP & CSRF Protection (`internal/auth`, `internal/api`, `web`)
- **Firebase Authentication (`AUTH_MODE=firebase`):** Requires `STORAGE_BACKEND=firestore` (fail-fast startup guard prevents sharing single-tenant SQLite across users). Verifies Google Sign-In RS256 ID tokens against Google's X.509 certificates with strict input hardening (`maxIDTokenLen = 16 KiB`, `maxJWTKidLen = 256` with control-char rejection, no CRLF in token segments, non-negative/non-future `auth_time`, conflicting `sub`/`user_id` rejection, `validateUID` length/path/URL/control-char bounds, and `maxCertCacheAge = 24h` cap on cached Google certs). Exchanges verified tokens (`POST /api/auth/session`, capped at `64 KiB` JSON body with nil-user guard) for an `HttpOnly`, `SameSite=Lax`, `Secure` (over HTTPS / `https://` `PUBLIC_BASE_URL`) HMAC-SHA256-signed `shelfbox_session` cookie. `SessionManager` enforces `MinSessionSecretBytes` (`32` bytes), normalizes backslashes in `isPublicRoute`, and checks monotonic `session_revoked_after` watermarks on both session cookies and `Authorization: Bearer` Firebase ID tokens. `POST /api/auth/logout` persists the watermark (failing closed with HTTP `503` on store errors and logging redacted failures via `crypto.RedactSecrets`).
- **CSRF Origin Guard:** State-changing HTTP requests (`POST`, `PUT`, `PATCH`, `DELETE`) and cookie-authenticated WebSocket upgrades (`/ws/voice`) verify `Origin` / `Sec-Fetch-Site` against `PUBLIC_BASE_URL` and `ALLOWED_ORIGINS` (bypassed only when authenticated via a verified `Authorization: Bearer` Firebase ID token).
- **Security Response Headers:** All responses set `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: strict-origin-when-cross-origin` (preserving origin-only `Referer` headers required by HTTP referrer-restricted Firebase Web API keys on cross-origin `identitytoolkit.googleapis.com` and `securetoken.googleapis.com` calls, paired with Firebase JS SDK `13.5.1` in `web/auth.js`), `Cross-Origin-Opener-Policy: same-origin-allow-popups`, `Cross-Origin-Resource-Policy: same-origin`, `Permissions-Policy`, `Content-Security-Policy` (`default-src 'self'`, `style-src-elem 'self'`, `style-src-attr 'none'`, `object-src 'none'`, `base-uri 'self'`, `form-action 'self'`, `frame-ancestors 'none'`, `upgrade-insecure-requests`, and explicit `img-src`/`connect-src`/`frame-src` origins), and `Strict-Transport-Security: max-age=31536000; includeSubDomains; preload` over HTTPS only (omitted on plain HTTP per RFC 6797 §7.2). `/api/*` defaults to `Cache-Control: no-store`. Health endpoints expose `/livez` (GFE-safe external liveness), `/healthz` (container probes), and `/readyz`, and `/robots.txt` explicitly disallows `/api/` and `/ws/`. Regressions are enforced by `internal/api/security_headers_test.go`.
- **Safe DOM Escaping & XSS Guards (`web/`):** Client-side `url()` strips ASCII control/whitespace characters before scheme validation (blocking obfuscated `java\tscript:` URLs); templates use `esc()`, `tHtml()`, `safeColor()`, and `encodeURIComponent()` on hash/route parameters, with numeric coercion for SVG/bounding-box geometry (`web/a11y_xss_test.go`).

### 3. Zero-Trust Multi-Tenancy, Storage Containment & Input Hygiene (`firestore.rules`, `internal/blob`, `internal/db`, `internal/api`)
- **Server-Mediated Database Access:** All application reads and writes go through the Go backend; direct client SDK access to Cloud Firestore (including `users/{uid}/...` and global `catalog_cache`) is unconditionally denied in [`firestore.rules`](firestore.rules).
- **Isolated Tenant Paths & Blob Containment:** User library records live under `users/{uid}/...` in Firestore; user-uploaded covers live under `users/{uid}/covers/` and raw shelf scans under `scans/{uid}/` in Cloud Storage (`GCS_BUCKET`). Shared deduplicated book covers (`shared/covers/{sha256}.{ext}`) contain only public book cover artwork and are never deleted by individual tenant item deletions. `blob.LocalStore` confines operations via Go `os.Root`, rejects symlink path components (`checkNoSymlinkComponents`) and control characters, requires regular files (`IsRegular()`), and uses CSPRNG temp suffixes for atomic writes (`Put`). `blob.GCSStore` enforces strict tenant UID validation (`isValidTenantUID`) and cancels failed upload writer contexts.
- **Transactional SQLite & Query Hygiene:** `internal/db` executes location creation/subtree cycle checks and scan candidate mutations (`AddScanCandidate`, `ConfirmScanCandidate`, `ConfirmScanCandidatesBatch`, `SetScanCandidateStatus`, `DeleteScanSession`) inside transactions, checks `RowsAffected()` to return `ErrNotFound` reliably, validates `triage_json`/`progress_json` with `json.Valid`, uses parameterized `VACUUM INTO ?` for backups, validates paths in `StripSettingFromSQLiteFile`, escapes cover URLs (`url.PathEscape`/`url.QueryEscape`), and guards `computeSeriesMetrics` against `NaN`/`Inf`/out-of-range volume floats.
- **API Bounds, Upload & Error Hygiene:** Handlers validate path/resource IDs (`isValidResourceID`), blob filenames (`isSafeBlobFilename`), URL schemes (`http`/`https` only), query/field lengths (`maxQueryParamLen = 512`, `maxItemLabels = 50`, `maxBatchCandidateIDs = 500`), and `min_confidence` enums. Image uploads enforce strict byte limits (`MAX_UPLOAD_MB` for scans, `6 MiB` max body for covers), `4 MiB` multipart in-memory caps with `RemoveAll()` temp-file cleanup, and `http.DetectContentType` MIME allowlists. `recentScans` cache is capped at `5000` entries with expiry/oldest eviction. Raw internal blob, image decoder, cover download, and vision analysis errors are logged server-side (redacted) and never returned in HTTP JSON responses. Cover downloads block private/loopback/link-local SSRF targets.

### 4. Quota & Abuse Controls (`internal/api/quota.go`, `internal/api/ratelimit.go`, `internal/db/db.go`)
- Shared server-key starter packs (via `GEMINI_API_KEY` or Vertex AI ADC) require verified Google emails (`email_verified == true`), fail closed when configured limits/caps are `0` or when stored SQLite quota/daily counters are corrupt or negative, reject unknown quota kinds (`INVALID_QUOTA_KIND`), guard against integer overflow (`math.MaxInt`, `inFlight >= limit-used`), serialize per-user reads/writes with 64 sharded locks (`quotaLockShards`), and atomically persist starter and daily counters via `db.AtomicQuotaStore` transactions (`context.WithoutCancel` with 5s timeout on commit).
- Per-IP burst rate limits (`userRateLimiter`) enforce zero-window clamping, nil-map safety, 1-second sweep throttling, bounded map capacity (`maxRateLimiterEntries = 10000`, intentionally failing closed for unseen keys during distributed saturation bursts), and right-to-left proxy-aware `X-Forwarded-For` parsing (`maxXFFHops = 32`, `maxFallbackIPLen = 128`), alongside daily global circuit breakers (`SERVER_DAILY_SCAN_CAP`, `SERVER_DAILY_VOICE_CAP`, `SERVER_DAILY_ENRICH_CAP`, `SERVER_DAILY_GROUNDING_CAP`) pre-reserved durably via `db.AtomicQuotaStore` before AI dispatch.
- **Documented Security & Portability Tradeoffs:**
  - `revocationCacheTTL = 5s` caches `session_revoked_after` per Cloud Run instance to reduce Firestore reads, creating up to a 5-second cross-instance revocation lag on logout.
  - `GET /api/export/json` applies spreadsheet-safe formula prefixing (`sanitizeCSVCell`, including `=`, `+`, `-`, `@`, `|`, fullwidth/small/minus variants, and invalid leading UTF-8) to protect downstream JSON-to-CSV conversions; legitimate values starting with those characters (e.g., `"-273°C"`) are exported with a leading `'`.
  - `auth.IsRequestHTTPS` trusts `X-Forwarded-Proto` for Cloud Run/GFE TLS termination; self-hosted plain-HTTP deployments must sit behind a trusted proxy that strips and overwrites client-supplied `X-Forwarded-Proto` headers.

### 5. Operational & Container Guardrails
- **Zero Hardcoded Secrets:** Manage runtime secrets via `.env` (gitignored) locally or Google Cloud Secret Manager (`SESSION_SECRET`, `KEY_ENCRYPTION_SECRET`, `GEMINI_API_KEY`).
- **Non-Root Runtime:** Multi-stage Docker build runs cleanly as non-root (`65532:65532`) with Kubernetes `readOnlyRootFilesystem: true` manifests provided in [`k8s/`](k8s/).
- **Regression Verification:** Offline security & hardening coverage runs under `go test -count=1 -race ./...` across `internal/api/security_headers_test.go`, `internal/api/harden_test.go`, `internal/api/items_crud_validation_test.go`, `internal/auth/firebase_test.go`, `internal/blob/blob_test.go`, `internal/crypto/vault_edge_test.go`, `internal/db/db_test.go`, `internal/db/search_test.go`, `internal/db/items_validation_test.go`, and `web/a11y_xss_test.go`.

---

## Reporting a Vulnerability

If you discover a security vulnerability in ShelfBox:

1. **Do NOT open a public GitHub issue or Pull Request with exploit details.**
2. Submit a private report via GitHub Private Vulnerability Reporting:  
   👉 **https://github.com/jpaquay/shelfbox/security/advisories/new**
3. Alternatively, contact **Jerome CG Paquay (`@jpaquay`)** through [web3.netdev.be](https://web3.netdev.be/).
4. Please include:
   - Affected endpoint, file, or deployment component and potential impact.
   - Reproduction steps or minimal proof of concept.
   - Suggested remediation, if known.

---

## Response & Disclosure Timeline

- **Acknowledgement:** Within **48 hours** of report receipt.
- **Remediation:** Confirmed vulnerabilities are prioritized and patched on `main` before public disclosure.
- **Coordinated Disclosure:** Please allow reasonable time to release fixes before publishing details.
