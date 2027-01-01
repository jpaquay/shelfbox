package web

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestServiceWorkerBlocksExtraActiveTypesAndGenLeakAcrossAwaitR75(t *testing.T) {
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
let matchGate = null;
let failFetch = false;

const makeCache = (name) => {
  if (!swStores.has(name)) swStores.set(name, new Map());
  const map = swStores.get(name);
  return {
    async put(req, res) { map.set(typeof req === 'string' ? req : req.url, res); },
    async match(req) {
      const val = map.get(typeof req === 'string' ? req : req.url);
      if (matchGate) {
        const g = matchGate;
        matchGate = null;
        await g;
      }
      return val;
    },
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
    if (failFetch) throw new Error('offline');
    let ct = 'application/json; charset=utf-8';
    let cd = null;
    if (req.url.includes('rss-xml')) ct = 'application/rss+xml';
    else if (req.url.includes('atom-xml')) ct = 'application/atom+xml; charset=utf-8';
    else if (req.url.includes('xslt-xml')) ct = 'application/xslt+xml';
    else if (req.url.includes('text-xsl')) ct = 'text/xsl';
    else if (req.url.includes('text-css')) ct = 'text/css';
    else if (req.url.includes('bare-svg')) ct = 'image/svg';
    else if (req.url.includes('text-csv')) ct = 'text/csv';
    else if (req.url.includes('multi-part')) ct = 'multipart/form-data; boundary=abc';
    else if (req.url.includes('shell-attach')) { ct = 'application/octet-stream'; cd = 'attachment; filename="x.bin"'; }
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

for (const bad of ['rss-xml', 'atom-xml', 'xslt-xml', 'text-xsl', 'text-css', 'bare-svg', 'text-csv', 'multi-part']) {
  await dispatchFetch('https://shelfbox.test/api/items/' + bad);
}
await dispatchFetch('https://shelfbox.test/api/items/ok-json-r75');
await dispatchFetch('https://shelfbox.test/shell-attach');
await new Promise((r) => setTimeout(r, 25));

const dataCacheMap = swStores.get('shelfbox-data-v3') || new Map();
for (const bad of ['rss-xml', 'atom-xml', 'xslt-xml', 'text-xsl', 'text-css', 'bare-svg', 'text-csv', 'multi-part']) {
  assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/' + bad), false, bad + ' must not enter DATA_CACHE');
}
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/ok-json-r75'), true, 'ok-json-r75 must enter DATA_CACHE');

const shellCacheMap = swStores.get('shelfbox-shell-v10') || new Map();
assert.equal(shellCacheMap.has('https://shelfbox.test/shell-attach'), false, 'attachment shell response must not enter SHELL_CACHE');

// Verify CLEAR_USER_CACHE arriving mid-match prevents leaking previous user's cached response.
failFetch = true;
let releaseMatch;
matchGate = new Promise((r) => { releaseMatch = r; });
const pendingFallback = dispatchFetch('https://shelfbox.test/api/items/ok-json-r75');
await new Promise((r) => setTimeout(r, 10));

let waitPromise = null;
swListeners.get('message')({
  data: { type: 'CLEAR_USER_CACHE' },
  waitUntil(p) { waitPromise = p; },
});
await waitPromise;
releaseMatch();

const out = await pendingFallback;
assert.equal(out.response.status, 503, 'offline fallback must return 503 after CLEAR_USER_CACHE invalidated generation mid-match');
console.log('R75_SW_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R75 SW test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R75_SW_OK") {
		t.Fatalf("missing R75_SW_OK marker:\n%s", out.String())
	}
}

func TestItemDetailOverlappingModalCleanupGuardsR75(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';

const src = fs.readFileSync('views/item_detail.js', 'utf8');
assert.ok(src.includes('let activeItemModalGen = 0;'), 'item_detail.js must guard overlapping openItemModal fetches by generation');
assert.ok(src.includes('let activeItemModalCleanup = null;'), 'item_detail.js must track activeItemModalCleanup');
assert.ok(src.includes('if (modalGen !== activeItemModalGen) return;'), 'openItemModal must ignore stale fetch results');
assert.ok(src.includes('modal.removeEventListener(\'close\', restoreOpenerFocus);'), 'item_detail.js cleanup must remove previous close listener');
assert.ok(src.includes('let activeAddModalCleanup = null;'), 'item_detail.js must track activeAddModalCleanup');
assert.ok(src.includes('modal.removeEventListener(\'close\', onAddModalClose);'), 'openAddItemModal cleanup must remove previous close listener');
console.log('R75_ITEM_DETAIL_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R75 item_detail test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R75_ITEM_DETAIL_OK") {
		t.Fatalf("missing R75_ITEM_DETAIL_OK marker:\n%s", out.String())
	}
}
