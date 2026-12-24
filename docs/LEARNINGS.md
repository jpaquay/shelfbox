# ShelfBox Engineering Learnings

Concise postmortems and operational invariants captured from production deployments.

---

## 1. Firebase Google Sign-In `Error 400: redirect_uri_mismatch` + `HTTP 403` Empty-Referer Blockers

### Symptoms
- Every user attempting Google Sign-In failed at the OAuth consent step with `Error 400: redirect_uri_mismatch` referencing `https://<FIREBASE_PROJECT_ID>.firebaseapp.com/__/auth/handler`.
- Even after resolving OAuth redirect URIs, HTTP referrer-restricted Firebase Web API keys (`browserKeyRestrictions.allowedReferrers`) reject `identitytoolkit.googleapis.com` and `securetoken.googleapis.com` requests with `HTTP 403 PERMISSION_DENIED: Requests from referer <empty> are blocked`.

### Root Causes
1. **Shared / Repurposed Firebase Web OAuth 2.0 Client:** Repurposing the auto-provisioned Firebase Auth Web OAuth client for a separate OAuth application removed `https://<FIREBASE_PROJECT_ID>.firebaseapp.com/__/auth/handler` from the client's redirect URIs and rotated its secret out of sync with Identity Platform's `defaultSupportedIdpConfigs/google.com`.
2. **Firebase JS SDK `< 13.2.0` Hardcoded `referrerPolicy: "no-referrer"`:** Firebase JS SDK `11.10.0` explicitly sets `c.referrerPolicy = "no-referrer"` in `_performApiRequest` for `identitytoolkit.googleapis.com` calls (such as `accounts:signInWithIdp`), stripping the `Referer` header required by `browserKeyRestrictions`. (Fixed upstream in Firebase JS SDK `>= 13.2.0`.)
3. **Document `Referrer-Policy: same-origin`:** `securityHeaders` in `internal/api/server.go` previously emitted `Referrer-Policy: same-origin`, which suppresses `Referer` on cross-origin requests such as `securetoken.googleapis.com/v1/token` (where the SDK inherits the document policy).

### Fixes & Durable Invariants
- **Dedicated OAuth 2.0 Client for Firebase Auth:** Never share or repurpose Firebase Auth's Web OAuth client for external services. Recover safely without affecting existing Firebase Auth users by deleting only `defaultSupportedIdpConfigs/google.com` and re-provisioning Google Sign-In to create a new dedicated Web OAuth client.
- **Firebase JS SDK `13.5.1` + PWA Cache Bump:** Upgraded `web/auth.js` imports to `13.5.1` and bumped `SHELL_CACHE` in `web/sw.js` (`shelfbox-shell-v3`) so installed PWAs evict the older SDK bundle.
- **Origin-Only Cross-Origin Referrer:** `securityHeaders` now sets `Referrer-Policy: strict-origin-when-cross-origin`, sending only the HTTPS origin (zero path/query leakage) to Google Identity/Token APIs while keeping `browserKeyRestrictions` enforced.
