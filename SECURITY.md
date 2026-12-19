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
- **Envelope Encryption at Rest:** User-supplied Google AI Studio API keys are encrypted server-side before persistence in SQLite or Firestore using **AES-256-GCM** (`enc:v1:...`) with per-user UID-bound Additional Authenticated Data (`uid:purpose`), keyed from `KEY_ENCRYPTION_SECRET`.
- **Fail-Fast Production Guard:** When `AUTH_MODE=firebase` or `STORAGE_BACKEND=firestore`, ShelfBox refuses to start unless `KEY_ENCRYPTION_SECRET` is set (`cmd/shelfbox/main.go`).
- **Write-Only Responses:** Raw API keys are never returned to the browser. Settings and quota APIs expose only non-secret metadata: masked fingerprint (`AIza…xxxx`), detected tier (`free` / `paid`), and status (`valid` / `invalid`).
- **Live Key Probe & Safe Failure:** `POST /api/settings/test-key` probes `gemini-4-hydrogen` and `gemini-4-neon` before saving, automatically selects Free-Tier-compatible models when needed, and marks rejected user keys `invalid` (`HTTP 428 USER_KEY_INVALID`) without silently falling back to a shared server key.
- **Error Redaction:** `crypto.RedactSecrets` scrubs API key patterns from error messages returned to clients or persisted logs.

### 2. Authentication, Sessions & CSRF Protection (`internal/auth`, `internal/api`)
- **Firebase Authentication (`AUTH_MODE=firebase`):** Verifies Google Sign-In RS256 ID tokens against Google's X.509 certificates and exchanges them (`POST /api/auth/session`) for an `HttpOnly`, `SameSite=Lax`, `Secure` (over HTTPS) HMAC-SHA256-signed `shelfbox_session` cookie.
- **CSRF Origin Guard:** State-changing HTTP requests (`POST`, `PUT`, `PATCH`, `DELETE`) and WebSocket upgrades verify `Origin` / `Sec-Fetch-Site` against `PUBLIC_BASE_URL` and `ALLOWED_ORIGINS`.
- **Security Response Headers:** All responses set `X-Content-Type-Options: nosniff`, `X-Frame-Options: SAMEORIGIN`, `Referrer-Policy: same-origin`, and `Cross-Origin-Opener-Policy: same-origin-allow-popups`.

### 3. Zero-Trust Multi-Tenancy & Media Hygiene (`firestore.rules`, `internal/blob`)
- **Server-Mediated Database Access:** All application reads and writes go through the Go backend; direct client SDK access to Cloud Firestore (including `users/{uid}/...` and global `catalog_cache`) is unconditionally denied in [`firestore.rules`](firestore.rules).
- **Isolated Tenant Paths:** User library records live under `users/{uid}/...` in Firestore; user-uploaded covers live under `users/{uid}/covers/` and raw shelf scans under `scans/{uid}/` in Cloud Storage (`GCS_BUCKET`). Shared deduplicated book covers (`shared/covers/{sha256}.{ext}`) contain only public book cover artwork and are never deleted by individual tenant item deletions.
- **Upload & SSRF Controls:** Image uploads enforce strict byte limits (`MAX_UPLOAD_MB`) and `http.DetectContentType` MIME allowlists. Path traversal characters are stripped in `blob.Store`. Cover downloads validate HTTP responses and block private/loopback/link-local SSRF targets.

### 4. Quota & Abuse Controls (`internal/api/quota.go`, `internal/api/ratelimit.go`)
- Shared server-key starter packs require verified Google emails (`email_verified == true`), are capped per account (`STARTER_SCAN_LIMIT`, `STARTER_VOICE_LIMIT`), and are protected by per-IP burst rate limits (`IPBurstLimiter`) plus daily global circuit breakers (`SERVER_DAILY_SCAN_CAP`, `SERVER_DAILY_VOICE_CAP`).

### 5. Operational & Container Guardrails
- **Zero Hardcoded Secrets:** Manage runtime secrets via `.env` (gitignored) locally or Google Cloud Secret Manager (`SESSION_SECRET`, `KEY_ENCRYPTION_SECRET`, `GEMINI_API_KEY`).
- **Non-Root Runtime:** Multi-stage Docker build runs cleanly as non-root (`65532:65532`) with Kubernetes `readOnlyRootFilesystem: true` manifests provided in [`k8s/`](k8s/).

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
