package web

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestServiceWorkerWaitUntilOn401And403PurgeAndVbscriptBlockR80(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const swSource = fs.readFileSync('sw.js', 'utf8');
const swStores = new Map();
const swListeners = new Map();
const waitedPromises = [];

const makeCache = (name) => {
  if (!swStores.has(name)) swStores.set(name, new Map());
  const map = swStores.get(name);
  return {
    async put(req, res) { map.set(typeof req === 'string' ? req : req.url, res); },
    async match(req) { return map.get(typeof req === 'string' ? req : req.url); },
    async addAll() {},
    async delete(req) { return map.delete(typeof req === 'string' ? req : req.url); },
  };
};

let statusToReturn = 200;
let ctToReturn = 'application/json; charset=utf-8';
const swCtx = {
  self: {
    location: { origin: 'https://shelfbox.test' },
    addEventListener(type, fn) { swListeners.set(type, fn); },
    skipWaiting: async () => {},
    clients: { claim: async () => {} },
  },
  caches: {
    async open(name) { return makeCache(name); },
    async keys() { return Array.from(swStores.keys()); },
    async delete(name) { return swStores.delete(name); },
  },
  URL,
  Response,
  Request,
  AbortController,
  setTimeout,
  clearTimeout,
  fetch: async () => ({
    ok: statusToReturn === 200,
    status: statusToReturn,
    type: 'basic',
    redirected: false,
    headers: {
      get: (h) => (String(h).toLowerCase() === 'content-type' ? ctToReturn : null),
    },
    clone() { return this; },
  }),
};
vm.runInNewContext(swSource, swCtx, { filename: 'sw.js' });

async function dispatch(rawUrl) {
  let responded = null;
  const ev = {
    request: new Request(rawUrl, { method: 'GET' }),
    respondWith(p) { responded = p; },
    waitUntil(p) { waitedPromises.push(p); },
  };
  swListeners.get('fetch')(ev);
  return await responded;
}

// 1. text/vbscript must be rejected from DATA_CACHE.
ctToReturn = 'text/vbscript';
await dispatch('https://shelfbox.test/api/items/vbs-r80');
await Promise.all(waitedPromises.splice(0));
const cacheAfterVbs = swStores.get('shelfbox-data-v3') || new Map();
assert.equal(cacheAfterVbs.has('https://shelfbox.test/api/items/vbs-r80'), false, 'text/vbscript must not enter DATA_CACHE');

// 2. Seed cache with valid JSON, then ensure 401 and 403 purge via event.waitUntil.
ctToReturn = 'application/json';
await dispatch('https://shelfbox.test/api/items/good-r80');
await Promise.all(waitedPromises.splice(0));
assert.equal((swStores.get('shelfbox-data-v3') || new Map()).has('https://shelfbox.test/api/items/good-r80'), true);

for (const st of [401, 403]) {
  ctToReturn = 'application/json';
  statusToReturn = 200;
  await dispatch('https://shelfbox.test/api/items/seed-' + st);
  await Promise.all(waitedPromises.splice(0));
  assert.equal(swStores.has('shelfbox-data-v3'), true);

  statusToReturn = st;
  const res = await dispatch('https://shelfbox.test/api/items/check-' + st);
  assert.equal(res.status, st);
  assert.ok(waitedPromises.length >= 1, 'status ' + st + ' must register event.waitUntil purge');
  await Promise.all(waitedPromises.splice(0));
  assert.equal(swStores.has('shelfbox-data-v3'), false, 'DATA_CACHE must be deleted after waitUntil resolves on ' + st);
}
console.log('SW_R80_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node sw r80 test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "SW_R80_OK") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

func TestAppClearOfflineCacheBoundsReadyPromiseR80(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

const appSrc = fs.readFileSync('app.js', 'utf8');
const match = appSrc.match(/export async function clearOfflineUserCache\(\)[\s\S]*?\n\}/);
assert.ok(match, 'clearOfflineUserCache must exist');
assert.ok(match[0].includes('setTimeout') && match[0].includes('clearTimeout'), 'clearOfflineUserCache must bound navigator.serviceWorker.ready with a cleared timer');

// Execute extracted function with a never-resolving serviceWorker.ready.
const wrapped = match[0].replace(/^export\s+/, '');
const fn = new Function('navigator', 'window', 'sendSwClearMessage', wrapped + '; return clearOfflineUserCache;');
const clearOfflineUserCache = fn(
  { serviceWorker: { controller: null, ready: new Promise(() => {}) } },
  { caches: { keys: async () => ['shelfbox-data-v3'], delete: async () => true } },
  async () => {},
);

const start = Date.now();
await clearOfflineUserCache();
const elapsed = Date.now() - start;
assert.ok(elapsed < 2000, 'clearOfflineUserCache hung waiting for serviceWorker.ready: ' + elapsed + 'ms');
console.log('READY_BOUND_R80_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node ready bound test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "READY_BOUND_R80_OK") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

func TestByokAndSettingsPreserveZeroStarterLimitsR80(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

const byokSrc = fs.readFileSync('byok_wizard.js', 'utf8');
const settingsSrc = fs.readFileSync('views/settings.js', 'utf8');

assert.equal(byokSrc.includes('starter_scans_limit) || 5'), false, 'byok_wizard.js must not coerce 0 scan limit to 5');
assert.equal(byokSrc.includes('starter_voice_limit) || 5'), false, 'byok_wizard.js must not coerce 0 voice limit to 5');
assert.equal(settingsSrc.includes('starter_scans_limit || 5'), false, 'settings.js must not coerce 0 scan limit to 5');
assert.equal(settingsSrc.includes('starter_quick_scans_limit || 25'), false, 'settings.js must not coerce 0 quick scan limit to 25');
assert.equal(settingsSrc.includes('starter_voice_limit || 5'), false, 'settings.js must not coerce 0 voice limit to 5');

// Execute nonNegLimit + renderQuotaPill with explicit 0 limits.
const helperMatch = byokSrc.match(/function nonNegLimit[\s\S]*?\n\}/);
const pillMatch = byokSrc.match(/export function renderQuotaPill[\s\S]*?\n\}/);
assert.ok(helperMatch && pillMatch);
const renderQuotaPill = new Function(
  'esc', 't',
  helperMatch[0] + '\n' + pillMatch[0].replace(/^export\s+/, '') + '; return renderQuotaPill;',
)(
  (s) => String(s),
  (k, vars) => k + ':' + JSON.stringify(vars || {}),
);
const html = renderQuotaPill({
  has_user_key: false,
  server_key_available: true,
  unlimited: false,
  starter_scans_limit: 0,
  starter_scans_used: 0,
  starter_voice_limit: 0,
  starter_voice_used: 0,
});
assert.ok(html.includes('"scanLimit":0'), 'expected scanLimit:0, got ' + html);
assert.ok(html.includes('"voiceLimit":0'), 'expected voiceLimit:0, got ' + html);
assert.ok(html.includes('"scans":0') && html.includes('"voice":0'), 'expected 0 remaining, got ' + html);
console.log('ZERO_LIMITS_R80_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node zero limits test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "ZERO_LIMITS_R80_OK") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

func TestImportQueueRemoveGenerationGuardAndFallbackPruneR80(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue, QUEUE_PENDING_FLAG_KEY } from './import_queue.js';

const lsMap = new Map();
const storage = {
  getItem: (k) => (lsMap.has(k) ? lsMap.get(k) : null),
  setItem: (k, v) => { lsMap.set(k, String(v)); },
  removeItem: (k) => { lsMap.delete(k); },
};

const idbRows = new Map();
let releaseDelete;
let deleteStarted = false;
const deleteGate = new Promise((res) => { releaseDelete = res; });

const fakeDB = {
  objectStoreNames: { contains: () => true },
  transaction() {
    const tx = { oncomplete: null, onerror: null, onabort: null };
    tx.objectStore = () => ({
      put(val) {
        const req = { onsuccess: null, onerror: null };
        queueMicrotask(() => { idbRows.set(val.id, val); req.onsuccess?.(); tx.oncomplete?.(); });
        return req;
      },
      getAll() {
        const req = { onsuccess: null, onerror: null, result: Array.from(idbRows.values()) };
        queueMicrotask(() => { req.onsuccess?.(); tx.oncomplete?.(); });
        return req;
      },
      delete(id) {
        const req = { onsuccess: null, onerror: null };
        deleteStarted = true;
        deleteGate.then(() => {
          idbRows.delete(id);
          req.onsuccess?.();
          tx.oncomplete?.();
        });
        return req;
      },
      clear() {
        const req = { onsuccess: null, onerror: null };
        queueMicrotask(() => { idbRows.clear(); req.onsuccess?.(); tx.oncomplete?.(); });
        return req;
      },
    });
    return tx;
  },
};

const fakeIdb = {
  open() {
    const req = { result: fakeDB, onupgradeneeded: null, onsuccess: null, onerror: null };
    queueMicrotask(() => { req.onsuccess?.(); });
    return req;
  },
};

const q = createOfflineQueue({ indexedDB: fakeIdb, storage });
const { entry } = await q.enqueue({ csv: 'title\nBook R80\n' }, 1, 'uid-r80');

// Simulate a stale localStorage fallback copy of the same entry plus another entry.
storage.setItem('shelfbox-import-queue-v1', JSON.stringify([entry]));
const removePromise = q.remove(entry.id);
await new Promise((r) => setTimeout(r, 10));
assert.equal(deleteStarted, true);

// Concurrent clear() runs while remove() is awaiting IndexedDB delete.
await q.clear();
assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), null);

// Put a new entry after clear? No, just let remove finish and ensure pending flag stays null.
releaseDelete();
await removePromise;
assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), null, 'stale remove must not re-enable pending flag after clear');

// Normal IDB remove must also prune stale localStorage fallback copy.
const { entry: e2 } = await q.enqueue({ csv: 'title\nBook R80B\n' }, 1, 'uid-r80');
storage.setItem('shelfbox-import-queue-v1', JSON.stringify([e2]));
const oldGate = deleteGate;
void oldGate;
await q.remove(e2.id);
const lsAfter = JSON.parse(storage.getItem('shelfbox-import-queue-v1') || '[]');
assert.equal(lsAfter.length, 0, 'remove via IDB must prune stale localStorage fallback entry');
console.log('QUEUE_REMOVE_R80_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node queue remove test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "QUEUE_REMOVE_R80_OK") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}

func TestVoiceResetGuardsStaleRefreshAndDiagnoseR80(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

const voiceSrc = fs.readFileSync('voice.js', 'utf8');
assert.ok(voiceSrc.includes('let voiceStateGen = 0;'), 'voice.js must declare voiceStateGen');
const resetMatch = voiceSrc.match(/export function resetVoiceState\(\)[\s\S]*?\n\}/);
const refreshMatch = voiceSrc.match(/export async function refreshVoiceStatus\(\)[\s\S]*?\n\}/);
const diagMatch = voiceSrc.match(/async function diagnoseVoiceBYOK\(\)[\s\S]*?\n\}/);
assert.ok(resetMatch && refreshMatch && diagMatch);
assert.ok(resetMatch[0].includes('voiceStateGen += 1'), 'resetVoiceState must bump voiceStateGen');
assert.ok(refreshMatch[0].includes('if (gen !== voiceStateGen)'), 'refreshVoiceStatus must bail out when voiceStateGen changed');
assert.ok(diagMatch[0].includes('if (gen !== voiceStateGen)'), 'diagnoseVoiceBYOK must bail out when voiceStateGen changed');

// Run extracted functions to verify stale await does not mutate state.quota or open wizard.
let resolveSettings;
let wizardOpened = false;
const state = { quota: null };
const harnessBody = [
  'let voiceStateGen = 0;',
  "let voiceStatus = { default_voice: 'Puck', available_voices: ['Puck'] };",
  "let selectedVoice = 'Puck';",
  'let transcriptLines = [];',
  "let currentUserText = '';",
  "let currentModelText = '';",
  'function renderTranscripts() {}',
  resetMatch[0].replace(/^export\s+/, ''),
  refreshMatch[0].replace(/^export\s+/, ''),
  diagMatch[0],
  'return { resetVoiceState, refreshVoiceStatus, diagnoseVoiceBYOK };',
].join('\n');
const harness = new Function(
  'api', 'getAuthState', 'state', 'renderVoiceQuotaBar', 'openByokWizard', 'document', 'esc',
  harnessBody,
)(
  (path) => path === '/api/settings' ? new Promise((r) => { resolveSettings = r; }) : Promise.resolve({ enabled: true }),
  () => ({ auth_mode: 'firebase', authenticated: true }),
  state,
  () => { throw new Error('must not render stale quota bar'); },
  () => { wizardOpened = true; },
  { getElementById: () => null },
  (s) => String(s),
);

const pRefresh = harness.refreshVoiceStatus();
harness.resetVoiceState();
resolveSettings({ quota: { starter_voice_limit: 5, starter_voice_used: 5, server_key_available: true } });
await pRefresh;
assert.equal(state.quota, null, 'stale refreshVoiceStatus must not write state.quota after resetVoiceState');

const pDiag = harness.diagnoseVoiceBYOK();
harness.resetVoiceState();
resolveSettings({ quota: { user_key_status: 'invalid' } });
await pDiag;
assert.equal(state.quota, null, 'stale diagnoseVoiceBYOK must not write state.quota after resetVoiceState');
assert.equal(wizardOpened, false, 'stale diagnoseVoiceBYOK must not open BYOK wizard after resetVoiceState');
console.log('VOICE_RESET_R80_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node voice reset test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "VOICE_RESET_R80_OK") {
		t.Fatalf("unexpected output: %s", out.String())
	}
}
