package web

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestServiceWorkerBlocksActiveXMLScriptAndAttachmentsR65(t *testing.T) {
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
  fetch: async (req) => {
    let ct = 'application/json; charset=utf-8';
    let cd = null;
    if (req.url.includes('text-xml')) ct = 'text/xml; charset=utf-8';
    else if (req.url.includes('app-xml')) ct = 'application/xml';
    else if (req.url.includes('text-js')) ct = 'text/javascript; charset=utf-8';
    else if (req.url.includes('app-js')) ct = 'application/javascript';
    else if (req.url.includes('app-ecma')) ct = 'application/ecmascript';
    else if (req.url.includes('attach-resp')) cd = 'attachment; filename="dump.json"';
    return {
      ok: true,
      status: 200,
      type: 'basic',
      redirected: false,
      headers: {
        get: (h) => {
          const k = String(h).toLowerCase();
          if (k === 'content-type') return ct;
          if (k === 'content-disposition') return cd;
          return null;
        },
      },
      clone() { return this; },
    };
  },
};
vm.runInNewContext(swSource, swCtx, { filename: 'sw.js' });

async function dispatchFetch(rawUrl) {
  let responded = null;
  const ev = {
    request: new Request(rawUrl, { method: 'GET' }),
    respondWith(p) { responded = p; },
  };
  swListeners.get('fetch')(ev);
  if (!responded) return { intercepted: false };
  return { intercepted: true, response: await responded };
}

for (const bad of ['text-xml', 'app-xml', 'text-js', 'app-js', 'app-ecma', 'attach-resp']) {
  await dispatchFetch('https://shelfbox.test/api/items/' + bad);
}
await dispatchFetch('https://shelfbox.test/api/items/ok-json');
await new Promise((r) => setTimeout(r, 25));

const dataCacheMap = swStores.get('shelfbox-data-v3') || new Map();
for (const bad of ['text-xml', 'app-xml', 'text-js', 'app-js', 'app-ecma', 'attach-resp']) {
  assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/' + bad), false, bad + ' must not enter DATA_CACHE');
}
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/ok-json'), true, 'ok-json must enter DATA_CACHE');
console.log('R65_SW_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R65 SW test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R65_SW_OK") {
		t.Fatalf("missing R65_SW_OK marker:\n%s", out.String())
	}
}

func TestImportQueueClearRaceAndVoiceConnectCancelR65(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { createOfflineQueue, QUEUE_PENDING_FLAG_KEY } from './import_queue.js';

// 1. Concurrent clear() during enqueue() must not resurrect a batch in IDB or localStorage.
const memLS = new Map();
const storage = {
  getItem: (k) => (memLS.has(k) ? memLS.get(k) : null),
  setItem: (k, v) => { memLS.set(k, String(v)); },
  removeItem: (k) => { memLS.delete(k); },
};

const idbRows = new Map();
let hookOnPut = null;
const makeReq = (run) => {
  const req = { result: undefined, error: null, onsuccess: null, onerror: null };
  queueMicrotask(() => {
    try {
      req.result = run();
      if (req.onsuccess) req.onsuccess({ target: req });
    } catch (e) {
      req.error = e;
      if (req.onerror) req.onerror({ target: req });
    }
  });
  return req;
};

const fakeIDB = {
  open() {
    const req = { result: null, error: null, onupgradeneeded: null, onsuccess: null, onerror: null };
    const db = {
      objectStoreNames: { contains: () => true },
      createObjectStore() {},
      transaction() {
        const tx = { oncomplete: null, onerror: null, onabort: null, error: null };
        const store = {
          getAll: () => makeReq(() => Array.from(idbRows.values())),
          put: (val) => makeReq(() => {
            idbRows.set(val.id, val);
            if (hookOnPut) {
              const fn = hookOnPut;
              hookOnPut = null;
              fn();
            }
            return val.id;
          }),
          delete: (id) => makeReq(() => { idbRows.delete(id); }),
          clear: () => makeReq(() => { idbRows.clear(); }),
        };
        queueMicrotask(() => { if (tx.oncomplete) tx.oncomplete(); });
        tx.objectStore = () => store;
        return tx;
      },
    };
    queueMicrotask(() => {
      req.result = db;
      if (req.onsuccess) req.onsuccess({ target: req });
    });
    return req;
  },
};

const q = createOfflineQueue({ indexedDB: fakeIDB, storage });
// Trigger clear() synchronously inside the IDB put completion window.
hookOnPut = () => { q.clear(); };
let gotErr = null;
try {
  await q.enqueue({ csv: 'title\nBook One\n' }, 1, 'uid-a');
} catch (err) {
  gotErr = err;
}
assert.equal(gotErr?.code, 'QUEUE_CLEARED', 'enqueue must reject with QUEUE_CLEARED when cleared during put');
// Let any cleanup delete/clear microtasks settle.
await new Promise((r) => setTimeout(r, 20));
const remaining = await q.list();
assert.equal(remaining.length, 0, 'queue must remain empty after concurrent clear()');
assert.equal(storage.getItem(QUEUE_PENDING_FLAG_KEY), null, 'pending flag must stay cleared');

// 2. Static source guards for voice.js connect cancellation and app.js route abort on resetUserState.
const voiceSrc = fs.readFileSync('voice.js', 'utf8');
assert.ok(voiceSrc.includes('if (connectPromise === pendingPromise)'), 'voice.js must guard connectPromise clear by identity');
assert.ok(voiceSrc.includes('if (cancel) cancel();'), 'stopVoiceSession must cancel pending connectPromise');
assert.ok(voiceSrc.includes('connectTimer'), 'voice.js must track and clear connectTimer');

const appSrc = fs.readFileSync('app.js', 'utf8');
const resetIdx = appSrc.indexOf('export function resetUserState()');
assert.ok(resetIdx >= 0, 'resetUserState must exist');
const resetBody = appSrc.slice(resetIdx, resetIdx + 300);
assert.ok(resetBody.includes('activeRouteController.abort()'), 'resetUserState must abort activeRouteController');

console.log('R65_STATE_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R65 state test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R65_STATE_OK") {
		t.Fatalf("missing R65_STATE_OK marker:\n%s", out.String())
	}
}
