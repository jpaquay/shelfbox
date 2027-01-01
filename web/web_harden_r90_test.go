package web

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceWorkerShellCacheWaitUntilAndNoStorePrivateGuardR90(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const swSource = fs.readFileSync('sw.js', 'utf8');
const swListeners = new Map();
const shellStore = new Map();

const fakeCaches = {
  async keys() { return ['shelfbox-shell-v10']; },
  async delete() { return true; },
  async open(name) {
    assert.equal(name, 'shelfbox-shell-v10');
    return {
      async put(req, res) {
        await new Promise((r) => setTimeout(r, 15));
        shellStore.set(req.url, res);
      },
      async match(req) { return shellStore.get(req.url); },
    };
  },
};

const responses = new Map([
  ['https://shelfbox.test/public-shell.js', () => new Response('export const ok = 1;', {
    status: 200,
    headers: { 'Content-Type': 'text/javascript', 'Cache-Control': 'public, max-age=300' },
  })],
  ['https://shelfbox.test/nostore-page', () => new Response('secret-a', {
    status: 200,
    headers: { 'Content-Type': 'text/html', 'Cache-Control': 'no-store' },
  })],
  ['https://shelfbox.test/private-page', () => new Response('secret-b', {
    status: 200,
    headers: { 'Content-Type': 'text/html', 'Cache-Control': 'private, max-age=60' },
  })],
]);

function makeBasicResponse(rawRes) {
  Object.defineProperty(rawRes, 'type', { value: 'basic' });
  Object.defineProperty(rawRes, 'redirected', { value: false });
  return rawRes;
}

const swCtx = {
  self: {
    location: { origin: 'https://shelfbox.test' },
    addEventListener(type, fn) { swListeners.set(type, fn); },
    skipWaiting: async () => {},
    clients: { claim: async () => {} },
  },
  caches: fakeCaches,
  URL,
  Response,
  Request,
  AbortController,
  setTimeout,
  clearTimeout,
  fetch: async (req) => {
    const factory = responses.get(req.url);
    return makeBasicResponse(factory());
  },
};
vm.runInNewContext(swSource, swCtx, { filename: 'sw.js' });

const dispatchFetch = async (url) => {
  let responded = null;
  const waited = [];
  const req = new Request(url, { method: 'GET' });
  swListeners.get('fetch')({
    request: req,
    respondWith(p) { responded = p; },
    waitUntil(p) { waited.push(p); },
  });
  const res = await responded;
  await Promise.all(waited);
  return { res, waitCount: waited.length };
};

const pub = await dispatchFetch('https://shelfbox.test/public-shell.js');
assert.equal(pub.res.status, 200);
assert.equal(pub.waitCount, 1, 'SHELL_CACHE put must be tracked via event.waitUntil');
assert.equal(shellStore.has('https://shelfbox.test/public-shell.js'), true, 'public shell asset should be cached');

const ns = await dispatchFetch('https://shelfbox.test/nostore-page');
assert.equal(ns.res.status, 200);
assert.equal(shellStore.has('https://shelfbox.test/nostore-page'), false, 'Cache-Control: no-store must not enter SHELL_CACHE');

const priv = await dispatchFetch('https://shelfbox.test/private-page');
assert.equal(priv.res.status, 200);
assert.equal(shellStore.has('https://shelfbox.test/private-page'), false, 'Cache-Control: private must not enter SHELL_CACHE');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node sw SHELL_CACHE guard test failed: %v\n%s", err, out.String())
	}
}

func TestPostScanWithProgressThrowsAbortErrorAfterSessionIdR90(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	tmp := stageViewSandbox(t, "scan.js")
	stubs := map[string]string{
		"app.js": `
export const api = async () => ({});
export const applyDynamicVisuals = () => {};
export const esc = (s) => String(s ?? '').replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('>','&gt;').replaceAll('"','&quot;').replaceAll("'",'&#39;');
export const url = (p) => p;
export const safeColor = (c) => c || '#f59e0b';
export const safeHttpUrl = (u) => (String(u||'').startsWith('http') ? u : '');
export const safeImageUrl = (u) => u || '';
export const state = { locations: [], labels: [], scanConfig: {} };
export const toast = () => {};
export const trapDialogTab = () => {};
export const navigate = () => {};
export const getScanConfig = async () => ({});
export const resizeImageForUpload = async () => ({ blob: null, width: 1000, height: 600 });
export const handleAIError = () => {};
export const isAbortError = (e) => Boolean(e && e.name === 'AbortError');
export const confirmDialog = async () => true;
export const withSubmitLock = async (_t, fn) => fn();
`,
		"auth.js":        `export const clearLocalAuthState = () => {}; export const getAuthState = () => ({ auth_mode: 'none', authenticated: true }); export const isDemoMode = () => false;`,
		"byok_wizard.js": `export const openByokWizard = () => {}; export const renderQuotaPill = () => '';`,
		"i18n.js":        `export const t = (k) => k; export const tHtml = (k) => k; export const tItemType = (k) => k; export const tConfidence = (k) => k; export const tScanStatus = (k) => k;`,
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write stub %s: %v", name, err)
		}
	}

	script := `
import assert from 'node:assert/strict';
import { postScanWithProgress } from './views/scan.js';

globalThis.window = { dispatchEvent() {} };
globalThis.CustomEvent = class CustomEvent { constructor(name) { this.name = name; } };
Object.defineProperty(globalThis, 'navigator', { value: { onLine: true }, configurable: true });

const ac = new AbortController();
let readCount = 0;
let cancelled = false;
let released = false;

globalThis.fetch = async () => ({
  ok: true,
  status: 200,
  headers: new Headers({ 'Content-Type': 'text/event-stream; charset=utf-8' }),
  body: {
    getReader() {
      return {
        async read() {
          readCount += 1;
          if (readCount === 1) {
            return {
              done: false,
              value: new TextEncoder().encode('event: progress\ndata: {"session_id":"sess-r90","stage":"reading"}\n\n'),
            };
          }
          ac.abort();
          return { done: false, value: new Uint8Array() };
        },
        async cancel() { cancelled = true; },
        releaseLock() { released = true; },
      };
    },
  },
});

await assert.rejects(
  () => postScanWithProgress({}, () => {}, ac.signal),
  (err) => err && err.name === 'AbortError',
  'postScanWithProgress must reject with AbortError when aborted after receiving session_id',
);
assert.equal(cancelled, true, 'reader must be cancelled on abort');
assert.equal(released, true, 'reader lock must be released on abort');
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	cmd.Dir = tmp
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node postScanWithProgress abort test failed: %v\n%s", err, out.String())
	}

	if strings.Contains(script, "AIza"+"Sy") || strings.Contains(script, "gh"+"p_") || strings.Contains(script, "s"+"k-") {
		t.Fatalf("unexpected secret prefix in test script")
	}
}
