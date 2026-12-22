# Firestore Security Rules Test Suite

ShelfBox enforces **zero-trust, API-mediated multi-tenancy**: all client reads and writes flow exclusively through the Go Cloud Run backend (`/api/*`) using server-side IAM credentials. Direct client access to Cloud Firestore is unconditionally denied in [`firestore.rules`](../../firestore.rules).

## Running Structural Verification (Zero Dependencies)

No `npm install` or Firebase Emulator is required to verify the deny-all structural invariants:

```bash
node --test tests/firestore-rules/firestore.rules.test.mjs
```

The structural suite parses `firestore.rules` (after stripping comments) and asserts:

- `rules_version = '2';` and `service cloud.firestore` with `match /databases/{database}/documents`.
- Every `allow` statement in the ruleset evaluates strictly to `if false;` (zero permissive or `request.auth`-gated allowances).
- Explicit deny-all `match` blocks exist for:
  - `/_health/{docId}` (e.g. `_health/ping`)
  - `/catalog_cache/{docId}`
  - `/users/{uid}` and all tenant subcollections (`items`, `series`, `locations`, `labels`, `scan_sessions`, `scan_sessions/{sessionId}/candidates`, `settings/{key}`)
  - `/{document=**}` (default wildcard catch-all)
- `firebase.json` references `firestore.rules`.

## Running Live Emulator Tests (`@firebase/rules-unit-testing`)

When the Firebase Firestore Emulator is available, install dev dependencies and run the full behavioral suite:

```bash
cd tests/firestore-rules
npm install
npm run test:emulator
```

When `FIRESTORE_EMULATOR_HOST` is set, the test harness dynamically loads `@firebase/rules-unit-testing` and asserts that unauthenticated, authenticated owner (`alice`), and cross-tenant (`bob`) clients are denied (`PERMISSION_DENIED`) for `get`, `set`, `update`, and `delete` operations on:

- `_health/ping`
- `catalog_cache/{docId}`
- `users/{uid}`
- `users/{uid}/settings/{key}`
- `users/{uid}/items/{itemId}`
- `users/{uid}/scan_sessions/{sessionId}/candidates/{candidateId}`
- Arbitrary paths covered by the default wildcard catch-all (`/{document=**}`)
