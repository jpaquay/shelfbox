package web

import (
	"bytes"
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

func TestR41HardeningStaticInvariants(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	appJS := read("app.js")
	for _, want := range []string{
		`clearLocalAuthState`,
		`signOutInFlight`,
		`typeof data.error === 'string'`,
		`if (!ctx)`,
		`voiceInitPromise = null;`,
		`byokModulePromise = null;`,
		`importModulePromise = null;`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing R41 invariant %q", want)
		}
	}

	authJS := read("auth.js")
	for _, want := range []string{
		`export function clearLocalAuthState()`,
		`badRespErr.code = 'INVALID_RESPONSE';`,
		`err?.code !== 'INVALID_RESPONSE'`,
		`sessionStorage.removeItem(STORAGE_AUTH_REDIRECT);`,
		`!isPlainObject(sessionResp)`,
		`authState.offline = false;`,
		`storageFailed`,
	} {
		if !strings.Contains(authJS, want) {
			t.Errorf("auth.js missing R41 invariant %q", want)
		}
	}

	byokJS := read("byok_wizard.js")
	for _, want := range []string{
		`function clearKeyInput(root)`,
		`input.value = '';`,
		`input.type = 'password';`,
		`activeWizardGen`,
		`inFlightController`,
		`isAbortError(err)`,
		`notifyConnectedOnce`,
		`nonNegLimit(quota.starter_scans_limit, 5)`,
	} {
		if !strings.Contains(byokJS, want) {
			t.Errorf("byok_wizard.js missing R41 invariant %q", want)
		}
	}

	importJS := read("import_queue.js")
	for _, want := range []string{
		`stillPresent`,
		`let isClosed = false;`,
		`let isSubmitting = false;`,
		`let isSyncing = false;`,
		`let fileReadSeq = 0;`,
		`status !== 401 && status !== 403`,
	} {
		if !strings.Contains(importJS, want) {
			t.Errorf("import_queue.js missing R41 invariant %q", want)
		}
	}

	swJS := read("sw.js")
	for _, want := range []string{
		`MAX_DECODE_PASSES`,
		`function hasTraversalOrUnsafeChars(`,
		`function inspectRequestPath(`,
		`res.status === 200 && !res.redirected && res.type === 'basic'`,
		`const dataCache = await caches.open(DATA_CACHE);`,
		`hasAuthHeader`,
	} {
		if !strings.Contains(swJS, want) {
			t.Errorf("sw.js missing R41 invariant %q", want)
		}
	}
}

func TestR41ServiceWorkerBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const swSource = fs.readFileSync('sw.js', 'utf8');

function createHarness({ fetchImpl } = {}) {
  const listeners = new Map();
  const stores = new Map();

  const makeCache = (name) => {
    if (!stores.has(name)) stores.set(name, new Map());
    const map = stores.get(name);
    return {
      async put(req, res) { map.set(typeof req === 'string' ? req : req.url, res); },
      async match(req, opts) {
        const key = typeof req === 'string' ? req : req.url;
        if (map.has(key)) return map.get(key);
        if (opts && opts.ignoreSearch) {
          const base = key.split('?')[0];
          for (const [k, v] of map.entries()) {
            if (k.split('?')[0] === base) return v;
          }
        }
        return undefined;
      },
      async addAll() {},
      async delete(req) { return map.delete(typeof req === 'string' ? req : req.url); },
    };
  };

  const cachesMock = {
    async open(name) { return makeCache(name); },
    async keys() { return Array.from(stores.keys()); },
    async delete(name) { return stores.delete(name); },
    async match(req) {
      for (const map of stores.values()) {
        const key = typeof req === 'string' ? req : req.url;
        if (map.has(key)) return map.get(key);
      }
      return undefined;
    },
  };

  const selfMock = {
    location: { origin: 'https://shelfbox.test' },
    addEventListener(type, fn) { listeners.set(type, fn); },
    skipWaiting: async () => {},
    clients: { claim: async () => {} },
  };

  const ctx = {
    self: selfMock,
    caches: cachesMock,
    URL,
    Response,
    Request,
    AbortController,
    setTimeout,
    clearTimeout,
    fetch: fetchImpl || (async () => ({
      ok: true,
      status: 200,
      type: 'basic',
      redirected: false,
      clone() { return this; },
    })),
  };

  vm.runInNewContext(swSource, ctx, { filename: 'sw.js' });

  async function dispatchFetch(rawUrl, { method = 'GET', headers = {}, mode = 'cors' } = {}) {
    let responded = null;
    const req = {
      url: rawUrl,
      method,
      mode,
      headers: {
        get(k) {
          const lk = String(k).toLowerCase();
          for (const [hk, hv] of Object.entries(headers)) {
            if (hk.toLowerCase() === lk) return hv;
          }
          return null;
        },
      },
    };
    const ev = {
      request: req,
      respondWith(p) { responded = p; },
    };
    listeners.get('fetch')(ev);
    if (!responded) return { intercepted: false };
    return { intercepted: true, response: await responded };
  }

  return { stores, listeners, dispatchFetch, cachesMock };
}

// 1. Multi-encoded traversal, slash/backslash, matrix/query/fragment confusion, and encoded /api/ bypasses.
{
  const h = createHarness();
  const blockedUrls = [
    'https://shelfbox.test/api/items/%2e%2e%2fsettings',
    'https://shelfbox.test/api/items/%252e%252e%252fsettings',
    'https://shelfbox.test/api/items/foo%2fbar',
    'https://shelfbox.test/api/items/foo%5cbar',
    'https://shelfbox.test/api/items/..',
    'https://shelfbox.test/api/items/123;jsessionid=1',
    'https://shelfbox.test/api/items/123%3fa=1',
    'https://shelfbox.test/api/items/123%23frag',
    'https://shelfbox.test/api/items/%',
    'https://shelfbox.test/api/items/%2525252525252e',
    'https://shelfbox.test/%61pi/auth/me',
    'https://shelfbox.test/%2561pi/settings',
    'https://shelfbox.test/api%2fsettings',
    'https://shelfbox.test/API/settings',
    'https://shelfbox.test/api/auth/me',
  ];
  for (const u of blockedUrls) {
    const out = await h.dispatchFetch(u);
    assert.equal(out.intercepted, false, 'must NOT intercept or cache ' + u);
  }
  assert.equal(h.stores.size, 0, 'no cache should be populated for blocked URLs');
}

// 2. Authorization header prevents caching in DATA_CACHE and SHELL_CACHE.
{
  const h = createHarness();
  const apiOut = await h.dispatchFetch('https://shelfbox.test/api/items', { headers: { Authorization: 'Bearer dummy-key-r41' } });
  assert.equal(apiOut.intercepted, false);

  await h.dispatchFetch('https://shelfbox.test/app.js', { headers: { Authorization: 'Bearer dummy-key-r41' } });
  const shellStore = h.stores.get('shelfbox-shell-v10');
  assert.equal(shellStore ? shellStore.size : 0, 0, 'must not cache authorized static response');
}

// 3. Redirected 200 API response must NOT poison DATA_CACHE.
{
  const h = createHarness({
    fetchImpl: async () => ({
      ok: true,
      status: 200,
      type: 'basic',
      redirected: true,
      clone() { return this; },
    }),
  });
  await h.dispatchFetch('https://shelfbox.test/api/items');
  await new Promise((r) => setTimeout(r, 10));
  const dataStore = h.stores.get('shelfbox-data-v3');
  assert.equal(dataStore ? dataStore.size : 0, 0, 'redirected API response must not be cached');
}

// 4. Valid read-only API caches in DATA_CACHE, and offline fallback does NOT read from SHELL_CACHE.
{
  let offline = false;
  const h = createHarness({
    fetchImpl: async (req) => {
      if (offline) throw new Error('network down');
      return {
        ok: true,
        status: 200,
        type: 'basic',
        redirected: false,
        url: req.url,
        clone() { return this; },
      };
    },
  });
  await h.dispatchFetch('https://shelfbox.test/api/items/book-1');
  await new Promise((r) => setTimeout(r, 10));
  const dataStore = h.stores.get('shelfbox-data-v3');
  assert.equal(dataStore.size, 1);

  // Poison SHELL_CACHE with a matching uncached API URL and verify offline DATA_CACHE fallback ignores it.
  const shellCache = await h.cachesMock.open('shelfbox-shell-v10');
  await shellCache.put('https://shelfbox.test/api/items/book-2', new Response('poisoned'));
  offline = true;
  const miss = await h.dispatchFetch('https://shelfbox.test/api/items/book-2');
  assert.equal(miss.intercepted, true);
  assert.equal(miss.response.status, 503);
}

// 5. Encoded traversal static paths (single-encoded with %2f and double-encoded) are not cached in SHELL_CACHE.
{
  const h = createHarness();
  await h.dispatchFetch('https://shelfbox.test/static/%2e%2e%2fsecret');
  await h.dispatchFetch('https://shelfbox.test/static/%252e%252e/secret');
  await h.dispatchFetch('https://shelfbox.test/static/foo%5cbar');
  await new Promise((r) => setTimeout(r, 10));
  const shellStore = h.stores.get('shelfbox-shell-v10');
  assert.equal(shellStore ? shellStore.size : 0, 0, 'traversal paths must not be cached in SHELL_CACHE');
}
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("SW behavior test failed: %v\n%s", err, out.String())
	}
}

func TestR41ImportQueueAndByokBehavior(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { createOfflineQueue } from './import_queue.js';

function makeMemoryStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
}

// 1. Deleted-entry resurrection race: removing a batch while flush POST is in-flight must NOT resurrect it on error.
{
  const storage = makeMemoryStorage();
  const q = createOfflineQueue({ indexedDB: null, storage });
  const { entry } = await q.enqueue({ csv: '9780306406157' }, 1, 'user-r41');

  const out = await q.flush({
    expectedOwnerUid: 'user-r41',
    isOnline: () => true,
    apiFn: async () => {
      await q.remove(entry.id);
      const err = new Error('bad batch');
      err.status = 400;
      throw err;
    },
  });
  assert.equal(out.remaining, 0);
  assert.equal((await q.list()).length, 0, 'deleted entry must not be resurrected after 400 error');
}

// 2. Storage quota error while updating attempts/lastError must NOT crash flush loop.
{
  const backing = new Map();
  let failWrite = false;
  const flakyStorage = {
    getItem: (k) => (backing.has(k) ? backing.get(k) : null),
    setItem: (k, v) => {
      if (failWrite && k === 'shelfbox-import-queue-v1') throw new Error('QuotaExceededError');
      backing.set(k, String(v));
    },
    removeItem: (k) => backing.delete(k),
  };
  const q = createOfflineQueue({ indexedDB: null, storage: flakyStorage });
  await q.enqueue({ csv: '9780306406157' }, 1, 'user-r41');
  await q.enqueue({ csv: '9780201633610' }, 1, 'user-r41');

  let seq = 0;
  failWrite = true;
  const out = await q.flush({
    expectedOwnerUid: 'user-r41',
    isOnline: () => true,
    apiFn: async () => {
      seq += 1;
      if (seq === 1) {
        const err = new Error('bad batch');
        err.status = 400;
        throw err;
      }
      failWrite = false;
      return { summary: { created: 1, duplicate_skipped: 0, invalid: 0 }, results: [] };
    },
  });
  assert.equal(seq, 2, 'flush must continue to second batch even if metadata write hits quota');
  assert.equal(out.flushed, 1);
}

// 3. Test byok_wizard renderQuotaPill NaN safety & key clearing/abort logic with minimal DOM mock.
{
  const listeners = new Map();
  const makeEl = (tag = 'div') => ({
    tagName: tag.toUpperCase(),
    value: '',
    type: 'password',
    hidden: false,
    disabled: false,
    open: false,
    textContent: '',
    className: '',
    classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
    dataset: {},
    isConnected: true,
    attrs: new Map(),
    setAttribute(k, v) { this.attrs.set(k, String(v)); },
    removeAttribute(k) { this.attrs.delete(k); },
    getAttribute(k) { return this.attrs.get(k) || ''; },
    addEventListener(type, fn) {
      if (!this._ev) this._ev = new Map();
      const arr = this._ev.get(type) || [];
      arr.push(fn);
      this._ev.set(type, arr);
    },
    removeEventListener(type, fn) {
      if (!this._ev) return;
      const arr = this._ev.get(type) || [];
      this._ev.set(type, arr.filter((f) => f !== fn));
    },
    dispatch(type, ev = {}) {
      for (const fn of (this._ev?.get(type) || []).slice()) fn({ target: this, preventDefault() {}, ...ev });
    },
    focus() {},
    replaceChildren() { this.children = []; this.innerHTML = ''; },
    showModal() { this.open = true; },
    close() { this.open = false; this.dispatch('close'); },
    querySelector() { return null; },
    querySelectorAll() { return []; },
  });

  const keyInput = makeEl('input');
  const toggleBtn = makeEl('button');
  const backBtn = makeEl('button');
  const closeX = makeEl('button');
  const statusBox = makeEl('div');
  const submitBtn = makeEl('button');
  const form = makeEl('form');
  const modal = makeEl('dialog');
  const body = makeEl('div');
  let savedCalls = 0;

  body.querySelector = (sel) => ({
    '#byok-key-input': keyInput,
    '#byok-toggle-vis': toggleBtn,
    '#byok-back-btn': backBtn,
    '#byok-close-x': closeX,
    '#byok-probe-status': statusBox,
    '#byok-test-save-btn': submitBtn,
    '#byok-key-form': form,
  }[sel] || null);

  globalThis.window = {
    location: { pathname: '/', href: 'https://shelfbox.test/', hash: '#/settings', origin: 'https://shelfbox.test' },
    matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
    addEventListener(t, fn) { listeners.set(t, fn); },
    removeEventListener() {},
    dispatchEvent() {},
  };
  globalThis.document = {
    documentElement: makeEl('html'),
    body: makeEl('body'),
    activeElement: null,
    addEventListener() {},
    removeEventListener() {},
    getElementById: (id) => ({ 'byok-modal': modal, 'byok-modal-body': body }[id] || null),
    querySelector: () => null,
    querySelectorAll: () => [],
    createElement: (tag) => makeEl(tag),
  };
  Object.defineProperty(globalThis, 'navigator', {
    configurable: true,
    value: { onLine: true, language: 'en-US', languages: ['en-US'] },
  });
  globalThis.localStorage = makeMemoryStorage();
  globalThis.sessionStorage = makeMemoryStorage();
  globalThis.HTMLElement = class HTMLElement {};
  globalThis.fetch = async (url, opts) => {
    const u = String(url);
    if (u.endsWith('/api/settings/test-key')) {
      return new Promise((resolve, reject) => {
        const sig = opts?.signal;
        if (sig) {
          if (sig.aborted) {
            const ae = new Error('aborted'); ae.name = 'AbortError';
            return reject(ae);
          }
          sig.addEventListener('abort', () => {
            const ae = new Error('aborted'); ae.name = 'AbortError';
            reject(ae);
          });
        }
        setTimeout(() => resolve(new Response(JSON.stringify({ valid: true, tier: 'free' }), { status: 200, headers: { 'Content-Type': 'application/json' } })), 30);
      });
    }
    if (u.endsWith('/api/settings') && opts?.method === 'PUT') {
      savedCalls += 1;
      return new Response(JSON.stringify({ ok: true }), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }
    return new Response(JSON.stringify({}), { status: 200, headers: { 'Content-Type': 'application/json' } });
  };

  const { renderQuotaPill, openByokWizard } = await import('./byok_wizard.js');

  assert.equal(renderQuotaPill(null), '');
  assert.equal(renderQuotaPill('bad'), '');
  const pill = renderQuotaPill({ server_key_available: true, starter_scans_limit: 'bad', starter_scans_used: 'oops' });
  assert.equal(pill.includes('NaN'), false, 'renderQuotaPill must not emit NaN');

  // Closing modal clears key input, resets type to password, and aborts in-flight probe before PUT.
  openByokWizard({ reason: 'USER_KEY_INVALID' });
  keyInput.value = 'dummy-key-r41';
  keyInput.type = 'text';
  modal.close();
  assert.equal(keyInput.value, '', 'closing modal must clear key input');
  assert.equal(keyInput.type, 'password', 'closing modal must reset input type to password');

  // In-flight submit aborted on close must NOT call PUT /api/settings.
  openByokWizard({ reason: 'USER_KEY_INVALID' });
  keyInput.value = 'AI' + 'za' + 'DummyKeyR41'.padEnd(28, '0');
  form.dispatch('submit');
  modal.close();
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(savedCalls, 0, 'aborted BYOK wizard must not PUT /api/settings after close');
  assert.equal(keyInput.value, '');
}

// 4. Test auth.js malformed /api/auth/me (INVALID_RESPONSE) does not enter offline authenticated mode,
//    and api() 401 calls clearLocalAuthState() instead of leaving authenticated=true.
{
  const prevStorage = globalThis.localStorage;
  const mem = new Map([
    ['shelfbox-last-uid', 'user-prev'],
    ['shelfbox-last-auth-at', String(Date.now())],
  ]);
  globalThis.localStorage = {
    getItem: (k) => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => mem.set(k, String(v)),
    removeItem: (k) => mem.delete(k),
  };
  let signedOutEvents = 0;
  globalThis.window.addEventListener = (t, fn) => {
    if (t === 'shelfbox:signedout') signedOutEvents += 1;
    void fn;
  };
  globalThis.window.dispatchEvent = (ev) => {
    if (ev?.type === 'shelfbox:signedout') signedOutEvents += 1;
  };

  // Return a 200 text/html (non-JSON -> Response instance) from /api/auth/me while online.
  globalThis.fetch = async (url) => {
    const u = String(url);
    if (u.endsWith('/api/auth/me')) {
      return new Response('<html>captive portal</html>', { status: 200, headers: { 'Content-Type': 'text/html' } });
    }
    if (u.endsWith('/api/auth/config')) {
      return new Response(JSON.stringify({ auth_mode: 'firebase' }), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }
    if (u.endsWith('/api/stats')) {
      return new Response(JSON.stringify({ error: 'unauthorized' }), { status: 401, headers: { 'Content-Type': 'application/json' } });
    }
    return new Response(JSON.stringify({}), { status: 200, headers: { 'Content-Type': 'application/json' } });
  };

  const { initAuth, getAuthState, isDemoMode, clearLocalAuthState } = await import('./auth.js');
  const { api } = await import('./app.js');

  const st = await initAuth();
  assert.equal(st.authenticated, false, 'malformed /api/auth/me must not fall back to cached offline identity');
  assert.equal(isDemoMode(), true, 'unauthenticated firebase mode must enter demo mode');
  assert.equal(mem.has('shelfbox-last-uid'), false, 'stale identity metadata must be purged');

  // Now simulate a signed-in session receiving 3 concurrent 401 responses on /api/stats.
  globalThis.fetch = async (url) => {
    const u = String(url);
    if (u.endsWith('/api/auth/me')) {
      return new Response(JSON.stringify({ auth_mode: 'firebase', authenticated: true, user: { uid: 'u-r41' } }), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }
    if (u.endsWith('/api/auth/config')) {
      return new Response(JSON.stringify({ auth_mode: 'firebase' }), { status: 200, headers: { 'Content-Type': 'application/json' } });
    }
    if (u.endsWith('/api/stats')) {
      return new Response(JSON.stringify({ error: 'unauthorized' }), { status: 401, headers: { 'Content-Type': 'application/json' } });
    }
    return new Response(JSON.stringify({}), { status: 200, headers: { 'Content-Type': 'application/json' } });
  };
  const authed = await initAuth();
  assert.equal(authed.authenticated, true);
  assert.equal(isDemoMode(), false);

  const settled = await Promise.allSettled([api('/api/stats'), api('/api/stats'), api('/api/stats')]);
  assert.ok(settled.every((r) => r.status === 'rejected' && r.reason?.status === 401));
  assert.equal(getAuthState().authenticated, false, 'first 401 must immediately clear local auth state');
  assert.equal(signedOutEvents, 1, 'concurrent 401s must dispatch shelfbox:signedout only once');

  clearLocalAuthState();
  assert.equal(getAuthState().authenticated, false);
  globalThis.localStorage = prevStorage;
}
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("import_queue/byok behavior test failed: %v\n%s", err, out.String())
	}
}
