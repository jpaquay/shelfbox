package web

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestWebAppUrlAndDialogAndVoiceActionR55(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const appSource = fs.readFileSync('app.js', 'utf8');

// Verify url() control-char guard, coverImgUrl() fragment preservation,
// confirmDialog() close-event cleanup, and handleVoiceUIAction() type guards.
const staticChecks = [
  "if (/[\\x00-\\x1f\\x7f]/.test(raw)) return '';",
  "const hashIdx = base.indexOf('#');",
  "const onClose = () => finish(false);",
  "modal.addEventListener('close', onClose);",
  "modal.removeEventListener('close', onClose);",
  "const asStr = (v) => (typeof v === 'string' ? v : '');",
  "if (typeof data.item_id === 'string' && data.item_id.trim())",
  "m.resetVoiceState?.();",
];
for (const want of staticChecks) {
  assert.ok(appSource.includes(want), 'app.js missing R55 guard: ' + want);
}

// Execute url() and coverImgUrl() logic in isolation.
const urlFnMatch = appSource.match(/export function url\(path\)\s*\{[\s\S]*?\n\}/);
const safeHttpMatch = appSource.match(/export function safeHttpUrl\(raw\)\s*\{[\s\S]*?\n\}/);
const safeImgMatch = appSource.match(/export function safeImageUrl\(rawUrl\)\s*\{[\s\S]*?\n\}/);
const coverMatch = appSource.match(/export function coverImgUrl\(item\)\s*\{[\s\S]*?\n\}/);
assert.ok(urlFnMatch && safeHttpMatch && safeImgMatch && coverMatch, 'failed to extract URL helpers');

const helperCode = [
  'const BASE_PATH = "/shelfbox/";',
  'let demoMode = false;',
  'function isDemoMode() { return demoMode; }',
  safeHttpMatch[0].replace(/^export /, ''),
  urlFnMatch[0].replace(/^export /, ''),
  safeImgMatch[0].replace(/^export /, ''),
  coverMatch[0].replace(/^export /, ''),
].join('\n');

const ctx = {
  window: { location: { href: 'https://example.test/shelfbox/' } },
  URL,
};
vm.runInNewContext(helperCode, ctx, { filename: 'app-helpers-r55.js' });

// Control chars and obfuscated schemes must be blocked in both relative and absolute URLs.
assert.equal(ctx.url('api/items\r\nX-Test: 1'), '');
assert.equal(ctx.url('/api/items\x00evil'), '');
assert.equal(ctx.url('java\tscript:alert(1)'), '');
assert.equal(ctx.url('DATA:text/html,<svg/onload=alert(1)>'), '');
assert.equal(ctx.url('///example.invalid/phish'), '/shelfbox/example.invalid/phish');
assert.equal(ctx.url('/api/items'), '/shelfbox/api/items');
assert.equal(ctx.url('https://example.test/cover.jpg'), 'https://example.test/cover.jpg');

// coverImgUrl must place ?v=... before any #fragment.
assert.equal(
  ctx.coverImgUrl({ cover_url: 'https://example.test/img.jpg#frag', updated_at: '2026-01-02T03:04:05Z' }),
  'https://example.test/img.jpg?v=2026-01-02T03%3A04%3A05Z#frag',
);
assert.equal(
  ctx.coverImgUrl({ cover_url: '/api/items/1/cover?size=sm#top', updated_at: 'v2' }),
  '/shelfbox/api/items/1/cover?size=sm&v=v2#top',
);
assert.equal(
  ctx.coverImgUrl({ cover_url: '/api/items/1/cover?v=already#top', updated_at: 'v2' }),
  '/shelfbox/api/items/1/cover?v=already#top',
);

// Programmatic confirmDialog close must settle promise to false and remove listeners.
const confirmMatch = appSource.match(/export function confirmDialog\([\s\S]*?\n\}/);
assert.ok(confirmMatch, 'failed to extract confirmDialog');

const listeners = new Map();
const modalMock = {
  open: false,
  addEventListener(type, fn) {
    if (!listeners.has(type)) listeners.set(type, new Set());
    listeners.get(type).add(fn);
  },
  removeEventListener(type, fn) {
    listeners.get(type)?.delete(fn);
  },
  showModal() { this.open = true; },
  close() {
    this.open = false;
    for (const fn of Array.from(listeners.get('close') || [])) fn();
  },
};
const bodyMock = {
  innerHTML: '',
  querySelector() {
    return { addEventListener() {}, focus() {} };
  },
};
class MockHTMLElement {
  constructor() { this.isConnected = true; }
  focus() {}
}
const dlgCtx = {
  HTMLElement: MockHTMLElement,
  document: {
    activeElement: new MockHTMLElement(),
    getElementById(id) {
      if (id === 'confirm-modal') return modalMock;
      if (id === 'confirm-modal-body') return bodyMock;
      return null;
    },
  },
  window: { confirm: () => false },
  esc: (s) => String(s ?? ''),
  t: (k) => k,
  trapDialogTab: () => {},
};
vm.runInNewContext(confirmMatch[0].replace(/^export /, ''), dlgCtx, { filename: 'confirm-r55.js' });

const pending = dlgCtx.confirmDialog({ title: 'Delete', message: 'Confirm item removal?' });
assert.equal(modalMock.open, true);
assert.equal(listeners.get('close')?.size, 1);
modalMock.close();
const result = await pending;
assert.equal(result, false);
for (const evt of ['click', 'cancel', 'keydown', 'close']) {
  assert.equal(listeners.get(evt)?.size || 0, 0, 'listener leaked for event: ' + evt);
}
console.log('R55_APP_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R55 app test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R55_APP_OK") {
		t.Fatalf("missing R55_APP_OK marker:\n%s", out.String())
	}
}

func TestWebAuthPurgeAndSWAndQueueRaceR55(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createOfflineQueue } from './import_queue.js';

// 1. Static R55 invariants across auth.js, voice.js, and views/scan.js.
const authSrc = fs.readFileSync('auth.js', 'utf8');
assert.ok(
  authSrc.includes('else if (storageFailed || !uid || !prevUid || prevUid !== uid)'),
  'auth.js initAuth() must purge offline caches/queue when prevUid is empty',
);

const voiceSrc = fs.readFileSync('voice.js', 'utf8');
assert.ok(voiceSrc.includes('export function resetVoiceState()'), 'voice.js must export resetVoiceState()');
assert.ok(
  voiceSrc.includes("if (auth.auth_mode === 'firebase' && !auth.authenticated) {\n    throw new Error(t('voice.keyMissing'));"),
  'voice.js ensureSessionReady() must re-check auth state after refreshVoiceStatus()',
);

const scanSrc = fs.readFileSync('views/scan.js', 'utf8');
assert.ok(
  scanSrc.includes('if (auth.auth_mode === \'firebase\' && auth.authenticated) {\n        clearLocalAuthState();'),
  'views/scan.js must guard 401 shelfbox:signedout dispatch like app.js',
);

const locsSrc = fs.readFileSync('views/locations.js', 'utf8');
const abortedAfterConfirmCount = (locsSrc.match(/if \(!ok \|\| signal\?\.aborted\) return;/g) || []).length;
assert.equal(abortedAfterConfirmCount, 2, 'views/locations.js must check signal?.aborted after confirmDialog for both delete handlers');

// 2. Offline queue enqueue() vs concurrent clear() race must never resurrect cleared batches.
let releaseList;
const listStarted = new Promise((res) => { releaseList = res; });
let allowGetAll;
const getAllGate = new Promise((res) => { allowGetAll = res; });

const rows = new Map();
const idbMock = {
  open() {
    const db = {
      objectStoreNames: { contains: () => true },
      transaction(_store, _mode) {
        const tx = {
          oncomplete: null,
          onerror: null,
          onabort: null,
          objectStore() {
            return {
              getAll() {
                const req = { result: undefined, onsuccess: null, onerror: null };
                releaseList();
                getAllGate.then(() => {
                  req.result = Array.from(rows.values());
                  req.onsuccess?.();
                  tx.oncomplete?.();
                });
                return req;
              },
              put(val) {
                const req = { result: undefined, onsuccess: null, onerror: null };
                queueMicrotask(() => {
                  rows.set(val.id, val);
                  req.onsuccess?.();
                  tx.oncomplete?.();
                });
                return req;
              },
              delete(id) {
                const req = { result: undefined, onsuccess: null, onerror: null };
                queueMicrotask(() => {
                  rows.delete(id);
                  req.onsuccess?.();
                  tx.oncomplete?.();
                });
                return req;
              },
              clear() {
                const req = { result: undefined, onsuccess: null, onerror: null };
                queueMicrotask(() => {
                  rows.clear();
                  req.onsuccess?.();
                  tx.oncomplete?.();
                });
                return req;
              },
            };
          },
        };
        return tx;
      },
    };
    const openReq = { result: db, onupgradeneeded: null, onsuccess: null, onerror: null };
    queueMicrotask(() => openReq.onsuccess?.());
    return openReq;
  },
};

const memStore = new Map();
const storageMock = {
  getItem: (k) => (memStore.has(k) ? memStore.get(k) : null),
  setItem: (k, v) => { memStore.set(k, String(v)); },
  removeItem: (k) => { memStore.delete(k); },
};

const q = createOfflineQueue({ indexedDB: idbMock, storage: storageMock });
const enqueuePromise = q.enqueue({ csv: '9780143127550,Example Title\n' }, 1, 'acct-a');
await listStarted;
await q.clear();
allowGetAll();

let enqueueErr = null;
try {
  await enqueuePromise;
} catch (err) {
  enqueueErr = err;
}
assert.ok(enqueueErr && enqueueErr.code === 'QUEUE_CLEARED', 'expected QUEUE_CLEARED error, got: ' + enqueueErr);
assert.equal(rows.size, 0, 'cleared queue must remain empty after stale enqueue');

// 3. Service worker must not cache 200 OK text/html proxy responses in DATA_CACHE.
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
    const ct = req.url.includes('html-login') ? 'text/html; charset=utf-8' : 'application/json';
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

async function dispatchSwFetch(rawUrl) {
  let responded = null;
  const ev = {
    request: new Request(rawUrl, { method: 'GET' }),
    respondWith(p) { responded = p; },
  };
  swListeners.get('fetch')(ev);
  if (responded) await responded;
}

await dispatchSwFetch('https://shelfbox.test/api/items/html-login');
await dispatchSwFetch('https://shelfbox.test/api/items/ok-json');
await new Promise((r) => setTimeout(r, 20));

const dataCacheMap = swStores.get('shelfbox-data-v3') || new Map();
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/html-login'), false, 'HTML response must not enter DATA_CACHE');
assert.equal(dataCacheMap.has('https://shelfbox.test/api/items/ok-json'), true, 'JSON response must enter DATA_CACHE');
console.log('R55_AUTH_SW_QUEUE_OK');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node R55 auth/sw/queue test failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "R55_AUTH_SW_QUEUE_OK") {
		t.Fatalf("missing R55_AUTH_SW_QUEUE_OK marker:\n%s", out.String())
	}
}

func TestWebEmbedHTTPHandlerIsolationAndRaceR55(t *testing.T) {
	fileSrv := http.FileServerFS(Assets)
	ts := httptest.NewServer(fileSrv)
	defer ts.Close()

	blocked := []string{
		"/embed.go",
		"/web_harden_r55_test.go",
		"/../go.mod",
		"/views/../embed.go",
		"/%2e%2e/go.mod",
	}
	for _, p := range blocked {
		resp, err := ts.Client().Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s failed: %v", p, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("GET %s unexpectedly returned 200 OK", p)
		}
	}

	allowed := []string{
		"/index.html",
		"/app.js",
		"/auth.js",
		"/sw.js",
		"/voice.js",
		"/import_queue.js",
		"/views/scan.js",
		"/views/locations.js",
		"/locales/en.js",
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				for _, p := range allowed {
					resp, err := ts.Client().Get(ts.URL + p)
					if err != nil {
						t.Errorf("GET %s failed: %v", p, err)
						continue
					}
					body, readErr := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if readErr != nil || resp.StatusCode != http.StatusOK || len(body) == 0 {
						t.Errorf("GET %s: status=%d len=%d err=%v", p, resp.StatusCode, len(body), readErr)
					}
				}
			}
		}()
	}
	wg.Wait()

	// Ensure no dummy secret prefixes accidentally exist in embedded JS/HTML/CSS assets.
	forbiddenDummyRe := regexp.MustCompile(`\b(?:AIzaSy|ghp_|sk-)[A-Za-z0-9_-]*`)
	err := fs.WalkDir(Assets, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		b, rErr := fs.ReadFile(Assets, p)
		if rErr != nil {
			return rErr
		}
		if match := forbiddenDummyRe.FindString(string(b)); match != "" {
			t.Errorf("embedded asset %s contains forbidden token prefix %q", p, match)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk Assets: %v", err)
	}
}
