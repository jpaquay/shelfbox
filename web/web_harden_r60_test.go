package web

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

func TestServiceWorkerWSAndUnsafeContentTypesR60(t *testing.T) {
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
    let ct = 'application/json';
    if (req.url.includes('xhtml-resp')) ct = 'application/xhtml+xml; charset=utf-8';
    else if (req.url.includes('svg-resp')) ct = 'image/svg+xml';
    else if (req.url.includes('html-resp')) ct = 'text/html; charset=utf-8';
    return {
      ok: true,
      status: 200,
      type: 'basic',
      redirected: false,
      headers: { get: (h) => (String(h).toLowerCase() === 'content-type' ? ct : null) },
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

// 1. WebSocket routes (including encoded variants) must bypass SW interception completely.
for (const wsUrl of [
  'https://shelfbox.test/ws',
  'https://shelfbox.test/ws/voice',
  'https://shelfbox.test/sub/ws/voice',
  'https://shelfbox.test/%77s/voice',
  'https://shelfbox.test/%2577s/voice',
]) {
  const out = await dispatchFetch(wsUrl);
  assert.equal(out.intercepted, false, 'SW must not intercept WS route: ' + wsUrl);
}
assert.equal(swStores.size, 0, 'WS routes must not create or populate any cache');

// 2. Active markup Content-Types on /api/* must never be persisted to DATA_CACHE.
await dispatchFetch('https://shelfbox.test/api/items/xhtml-resp');
await dispatchFetch('https://shelfbox.test/api/items/svg-resp');
await dispatchFetch('https://shelfbox.test/api/items/html-resp');
await dispatchFetch('https://shelfbox.test/api/items/valid-json');
await new Promise((r) => setTimeout(r, 20));

const dataCacheMap = swStores.get('shelfbox-data-v3') || new Map();
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/xhtml-resp'), false, 'XHTML must not enter DATA_CACHE');
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/svg-resp'), false, 'SVG must not enter DATA_CACHE');
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/html-resp'), false, 'HTML must not enter DATA_CACHE');
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/valid-json'), true, 'JSON must enter DATA_CACHE');
console.log('R60_SW_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R60 SW test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R60_SW_OK") {
		t.Fatalf("missing R60_SW_OK marker:\n%s", out.String())
	}
}
