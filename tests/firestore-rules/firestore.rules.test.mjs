import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
const REPO_ROOT = path.resolve(__dirname, '..', '..');
const RULES_PATH = path.join(REPO_ROOT, 'firestore.rules');
const FIREBASE_JSON_PATH = path.join(REPO_ROOT, 'firebase.json');

/**
 * Strip single-line (//) and block comments while preserving quoted strings.
 */
function stripComments(source) {
  let out = '';
  let i = 0;
  let quote = null;
  while (i < source.length) {
    const ch = source[i];
    const next = source[i + 1];
    if (quote) {
      out += ch;
      if (ch === '\\' && i + 1 < source.length) {
        out += next;
        i += 2;
        continue;
      }
      if (ch === quote) {
        quote = null;
      }
      i += 1;
      continue;
    }
    if (ch === '"' || ch === "'") {
      quote = ch;
      out += ch;
      i += 1;
      continue;
    }
    if (ch === '/' && next === '/') {
      i += 2;
      while (i < source.length && source[i] !== '\n') {
        i += 1;
      }
      continue;
    }
    if (ch === '/' && next === '*') {
      i += 2;
      while (i < source.length && !(source[i] === '*' && source[i + 1] === '/')) {
        i += 1;
      }
      i += 2;
      continue;
    }
    out += ch;
    i += 1;
  }
  return out;
}

/**
 * Parse `match <path> { ... }` blocks and their direct `allow ...;` statements
 * into a flat map of normalized full match path -> array of allow statements.
 */
function parseMatchBlocks(cleanedRules) {
  const blocks = new Map();
  const stack = [];
  let i = 0;

  while (i < cleanedRules.length) {
    // Skip whitespace
    if (/\s/.test(cleanedRules[i])) {
      i += 1;
      continue;
    }

    // Match `match <path> {` where <path> may contain wildcard segments like `{uid}` or `{document=**}`
    if (cleanedRules.startsWith('match ', i) || cleanedRules.startsWith('match\t', i)) {
      const slice = cleanedRules.slice(i);
      const m = slice.match(/^match\s+((?:[^\s{}]+|\{[^}]+\})+)\s*\{/);
      assert.ok(m, `Expected valid match block header near: ${slice.slice(0, 60)}`);
      const rawPath = m[1].trim();
      const parentPath = stack.length > 0 ? stack[stack.length - 1].fullPath : '';
      const fullPath = parentPath ? `${parentPath}${rawPath}` : rawPath;
      const entry = { rawPath, fullPath, kind: 'match' };
      stack.push(entry);
      if (!blocks.has(fullPath)) {
        blocks.set(fullPath, []);
      }
      i += m[0].length;
      continue;
    }

    // Match `service ... {`
    if (cleanedRules.startsWith('service ', i)) {
      const braceIdx = cleanedRules.indexOf('{', i);
      assert.notEqual(braceIdx, -1, 'Expected opening brace for service block');
      stack.push({ rawPath: '', fullPath: '', kind: 'service' });
      i = braceIdx + 1;
      continue;
    }

    // Match `allow ...;`
    if (cleanedRules.startsWith('allow ', i)) {
      const semiIdx = cleanedRules.indexOf(';', i);
      assert.notEqual(semiIdx, -1, 'Expected semicolon terminating allow statement');
      const stmt = cleanedRules.slice(i, semiIdx + 1).replace(/\s+/g, ' ').trim();
      const current = stack[stack.length - 1];
      assert.ok(current && current.kind === 'match', `allow statement outside match block: ${stmt}`);
      blocks.get(current.fullPath).push(stmt);
      i = semiIdx + 1;
      continue;
    }

    if (cleanedRules[i] === '}') {
      stack.pop();
      i += 1;
      continue;
    }

    // Skip other top-level statements (e.g., rules_version = '2';)
    const nextSemi = cleanedRules.indexOf(';', i);
    const nextBrace = cleanedRules.indexOf('{', i);
    const nextClose = cleanedRules.indexOf('}', i);
    const candidates = [nextSemi, nextBrace, nextClose].filter((idx) => idx !== -1);
    if (candidates.length === 0) {
      break;
    }
    const nextStop = Math.min(...candidates);
    i = nextStop === nextClose ? nextStop : nextStop + 1;
  }

  return blocks;
}

test('firestore.rules structural zero-trust invariants', async (t) => {
  const rawRules = fs.readFileSync(RULES_PATH, 'utf8');
  const cleaned = stripComments(rawRules);
  const blocks = parseMatchBlocks(cleaned);
  const rootPrefix = '/databases/{database}/documents';

  await t.test('uses rules_version 2 and targets cloud.firestore', () => {
    assert.match(cleaned, /rules_version\s*=\s*'2'\s*;/);
    assert.match(cleaned, /service\s+cloud\.firestore\s*\{/);
    assert.ok(blocks.has(rootPrefix), `Missing ${rootPrefix} root match block`);
  });

  await t.test('firebase.json points to firestore.rules', () => {
    const firebaseConfig = JSON.parse(fs.readFileSync(FIREBASE_JSON_PATH, 'utf8'));
    assert.equal(firebaseConfig?.firestore?.rules, 'firestore.rules');
  });

  await t.test('contains zero permissive allow rules anywhere in the ruleset', () => {
    const allowMatches = [...cleaned.matchAll(/\ballow\b[^;]*;/g)].map((m) =>
      m[0].replace(/\s+/g, ' ').trim()
    );
    assert.ok(allowMatches.length >= 10, `Expected at least 10 explicit deny-all allow rules, got ${allowMatches.length}`);

    for (const stmt of allowMatches) {
      assert.match(
        stmt,
        /^allow\s+read,\s*write:\s*if\s+false;$/,
        `Found non-deny-all rule statement: ${stmt}`
      );
    }

    assert.doesNotMatch(cleaned, /\bif\s+true\b/, 'Rules must never contain `if true`');
    assert.doesNotMatch(cleaned, /\brequest\.auth\b/, 'Zero-trust rules must not grant direct client access via request.auth');
  });

  const requiredDenyPaths = [
    `${rootPrefix}/_health/{docId}`,
    `${rootPrefix}/catalog_cache/{docId}`,
    `${rootPrefix}/users/{uid}`,
    `${rootPrefix}/users/{uid}/items/{itemId}`,
    `${rootPrefix}/users/{uid}/series/{seriesId}`,
    `${rootPrefix}/users/{uid}/locations/{locationId}`,
    `${rootPrefix}/users/{uid}/labels/{labelId}`,
    `${rootPrefix}/users/{uid}/scan_sessions/{sessionId}`,
    `${rootPrefix}/users/{uid}/scan_sessions/{sessionId}/candidates/{candidateId}`,
    `${rootPrefix}/users/{uid}/settings/{key}`,
    `${rootPrefix}/{document=**}`,
  ];

  for (const fullPath of requiredDenyPaths) {
    await t.test(`explicitly denies client read/write on ${fullPath}`, () => {
      assert.ok(blocks.has(fullPath), `Missing match block for ${fullPath}`);
      const stmts = blocks.get(fullPath);
      assert.ok(
        stmts.includes('allow read, write: if false;'),
        `Expected 'allow read, write: if false;' in ${fullPath}, got: ${JSON.stringify(stmts)}`
      );
    });
  }
});

const emulatorHost = process.env.FIRESTORE_EMULATOR_HOST || '';

test(
  'firestore.rules live emulator deny-all behavioral verification',
  {
    skip: emulatorHost
      ? false
      : 'FIRESTORE_EMULATOR_HOST not set; run with `firebase emulators:exec --only firestore` to execute live emulator tests',
  },
  async (t) => {
    const { initializeTestEnvironment, assertFails } = await import('@firebase/rules-unit-testing');
    const { doc, getDoc, setDoc, updateDoc, deleteDoc } = await import('firebase/firestore');

    const [host, portStr] = emulatorHost.split(':');
    const port = Number(portStr || 8080);
    const rules = fs.readFileSync(RULES_PATH, 'utf8');

    const testEnv = await initializeTestEnvironment({
      projectId: 'shelfbox-rules-test',
      firestore: { rules, host, port },
    });

    t.after(async () => {
      await testEnv.cleanup();
    });

    const contexts = [
      { label: 'unauthenticated', ctx: testEnv.unauthenticatedContext() },
      { label: 'owner (alice)', ctx: testEnv.authenticatedContext('alice', { email_verified: true }) },
      { label: 'cross-tenant (bob)', ctx: testEnv.authenticatedContext('bob', { email_verified: true }) },
    ];

    const targetDocs = [
      { name: '_health/ping', segments: ['_health', 'ping'] },
      { name: 'catalog_cache/9780140449136_en', segments: ['catalog_cache', '9780140449136_en'] },
      { name: 'users/alice', segments: ['users', 'alice'] },
      { name: 'users/alice/settings/gemini_api_key', segments: ['users', 'alice', 'settings', 'gemini_api_key'] },
      { name: 'users/alice/items/item-1', segments: ['users', 'alice', 'items', 'item-1'] },
      {
        name: 'users/alice/scan_sessions/s1/candidates/c1',
        segments: ['users', 'alice', 'scan_sessions', 's1', 'candidates', 'c1'],
      },
      { name: 'wildcard catch-all (arbitrary_col/doc-1)', segments: ['arbitrary_col', 'doc-1'] },
    ];

    for (const { name, segments } of targetDocs) {
      for (const { label, ctx } of contexts) {
        await t.test(`denies ${label} read/write on ${name}`, async () => {
          const ref = doc(ctx.firestore(), ...segments);
          await assertFails(getDoc(ref));
          await assertFails(setDoc(ref, { probe: true }));
          await assertFails(updateDoc(ref, { probe: false }));
          await assertFails(deleteDoc(ref));
        });
      }
    }
  }
);
