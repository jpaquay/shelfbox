# ShelfBox Release Checklist

This checklist covers pre-deploy verification, safe `firestore:rules` deployment, Cloud Run rollout checks, post-deploy live smoke auditing, and rollback procedures for ShelfBox.

---

## 1. Pre-Deploy Verification

Run all local and CI gates against the release commit before deploying:

```bash
# Formatting & static analysis
gofmt -l .
go vet ./...

# Unit, integration, hardening regressions (PRs #9-#15), and fuzz seed corpus tests with race detector
go test -count=1 -race ./...

# Optional time-bounded Go fuzzing pass on parsers & validators
go test -fuzz=FuzzParseAndSortShelfResponse -fuzztime=10s ./internal/vision
go test -fuzz=FuzzSanitizeCSVCell -fuzztime=10s ./internal/api

# Zero-dep Firestore Security Rules structural invariants
node --test tests/firestore-rules/firestore.rules.test.mjs

# Live smoke auditor unit tests
node --test scripts/audit_live_site.test.mjs

# Embedded JS syntax validation
for f in web/*.js web/views/*.js web/locales/*.js; do [ -f "$f" ] && node --check "$f"; done

# Secret scanning (must exit 0 with zero findings)
trivy fs --scanners secret --exit-code 1 .
```

### Configuration & Secret Readiness

- [ ] `AUTH_MODE=firebase` and `STORAGE_BACKEND=firestore` are set for production Cloud Run.
- [ ] `SESSION_SECRET` and `KEY_ENCRYPTION_SECRET` are provisioned in Google Cloud Secret Manager and mounted into Cloud Run (ShelfBox fails fast at startup if `KEY_ENCRYPTION_SECRET` is missing in production modes).
- [ ] `PUBLIC_BASE_URL` and `ALLOWED_ORIGINS` match the exact HTTPS production origin(s) — no wildcards (`*`).
- [ ] `FIREBASE_PROJECT_ID`, `FIREBASE_API_KEY`, `FIREBASE_AUTH_DOMAIN`, and `FIREBASE_APP_ID` match the target Firebase project.
- [ ] Vertex AI ADC (`GEMINI_SERVER_BACKEND=vertex`, `VERTEX_PROJECT_ID`, `VERTEX_LOCATION=global` in `deploy/gcp/deploy-cloudrun.sh`; Go config default `us-central1`) or `GEMINI_API_KEY` secret is configured for shared starter-pack vision/voice.
- [ ] Hardening suites from PRs #9–#15 pass under `go test -count=1 -race ./...` (including `internal/api/security_headers_test.go`, `internal/api/harden_test.go`, `internal/auth/firebase_test.go`, `internal/blob/blob_test.go`, `internal/db/db_test.go`, `internal/db/search_test.go`, `internal/crypto/vault_edge_test.go`, `internal/aiclient/edge_test.go`, `internal/enrich/edge_test.go`, `internal/vision/edge_test.go`, `internal/voice/edge_test.go`, and `web/a11y_xss_test.go`).
- [ ] Any VPC Service Controls perimeter changes remain in **`DRY_RUN`** mode until audit logs confirm zero unintended denials.

---

## 2. Firestore Security Rules Deploy Safety (`firestore:rules`)

ShelfBox enforces **zero-trust, API-mediated multi-tenancy**: all browser/mobile traffic goes through the Go Cloud Run backend, and direct client SDK access to Cloud Firestore must remain unconditionally denied (`allow read, write: if false;`).

Before deploying rules:

1. **Verify structural deny-all invariants:**
   ```bash
   node --test tests/firestore-rules/firestore.rules.test.mjs
   ```
2. **Run full emulator behavioral tests (recommended before any `firestore.rules` change):**
   ```bash
   cd tests/firestore-rules
   npm ci
   npm run test:emulator
   ```
3. **Confirm target project & diff before deploying:**
   ```bash
   firebase use --add   # verify active project matches production
   git diff origin/main -- firestore.rules firebase.json
   ```
4. **Deploy rules only (never combine with unreviewed hosting/functions changes):**
   ```bash
   firebase deploy --only firestore:rules
   ```
5. **Never** add `if true` or `request.auth != null` allowances to `firestore.rules`. Sensitive per-user settings (including encrypted BYOK Gemini API keys under `users/{uid}/settings/{key}`) and global `catalog_cache` rely on hard client deny-all.

---

## 3. Application Deployment (Cloud Run)

- [ ] Build and push the container image via Cloud Build (`deploy/gcp/cloudbuild.yaml`) or `deploy/gcp/deploy-cloudrun.sh`.
- [ ] Confirm the container runs as non-root (`65532:65532`).
- [ ] Route traffic gradually or verify the new revision's health probes (`/livez`, `/healthz` inside cluster/container, and `/readyz`) before shifting 100% traffic.

---

## 4. Post-Deploy Live Smoke Audit

Run the zero-dependency read-only live smoke auditor immediately after traffic cutover (defaults to `--liveness-path /livez` because Cloud Run GFE intercepts `/healthz`; pass `--liveness-path /healthz` for local or K8s Ingress audits):

```bash
# Human-readable output
node scripts/audit_live_site.mjs --base-url https://<your-shelfbox-domain>

# Markdown report (paste into release notes or PR/incident thread)
node scripts/audit_live_site.mjs --base-url https://<your-shelfbox-domain> --markdown

# Machine-readable JSON output for CI/CD gates
node scripts/audit_live_site.mjs --base-url https://<your-shelfbox-domain> --json --timeout-ms 8000
```

### Verified Invariants

| Check ID | Expected Result |
| :--- | :--- |
| `livez` | `GET /livez` returns HTTP `200` JSON `{"status":"ok"}` within bounded timeout |
| `readyz` | `GET /readyz` returns HTTP `200` JSON `{"status":"ready"}` (Firestore connectivity OK) |
| `header-hsts` | `Strict-Transport-Security` present with `max-age >= 31536000` on HTTPS (`includeSubDomains; preload`, omitted on plain HTTP) |
| `header-nosniff` | `X-Content-Type-Options: nosniff` |
| `header-csp` | `Content-Security-Policy` present with `default-src`, `style-src-elem` without `'unsafe-inline'`, `frame-ancestors 'none'`, `object-src 'none'`, `base-uri 'self'`, and `form-action 'self'` (`style-src-attr 'none'` additionally asserted in `internal/api/security_headers_test.go`) |
| `header-frame-protection` | Both `X-Frame-Options: DENY` and CSP `frame-ancestors 'none'` enforced |
| `header-referrer-policy` | Strict `Referrer-Policy` (`same-origin`, `no-referrer`, or `strict-origin*`) |
| `header-permissions-policy` | `Permissions-Policy` present with `geolocation=()` and no wildcard `*` allowances |
| `header-coop` | `Cross-Origin-Opener-Policy` set to `same-origin-allow-popups` or `same-origin` |
| `header-corp` | `Cross-Origin-Resource-Policy: same-origin` |
| `spa-root-cache` | `GET /` returns HTTP `200` `text/html` with `Cache-Control: no-cache` |
| `sw-js-cache` | `GET /sw.js` returns HTTP `200` JavaScript with `Cache-Control: no-cache` |
| `api-items-unauth-401` | Unauthenticated `GET /api/items` fails closed with HTTP `401` and `Cache-Control: no-store` |

### Manual Post-Deploy Spot Checks

- [ ] Sign in with a test Google account and verify `POST /api/auth/session` sets `HttpOnly`, `Secure`, `SameSite=Lax` cookie.
- [ ] Confirm `/api/settings` exposes only masked API key metadata (never raw key material).
- [ ] Check Cloud Run logs for unexpected `5xx` errors, vault decryption errors, or quota limiter spikes.

---

## 5. Rollback Procedure

If the live smoke audit fails or elevated `5xx` errors appear:

1. **Shift Cloud Run traffic back to the previous known-good revision:**
   ```bash
   gcloud run services update-traffic shelfbox \
     --region europe-west1 \
     --to-revisions <PREVIOUS_REVISION>=100
   ```
2. **If `firestore.rules` was modified**, revert `firestore.rules` to the last known-good commit and re-run:
   ```bash
   node --test tests/firestore-rules/firestore.rules.test.mjs
   firebase deploy --only firestore:rules
   ```
3. **Re-run the live smoke auditor** against the rolled-back service and confirm exit code `0`.
