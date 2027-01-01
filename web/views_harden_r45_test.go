package web

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestViewsHardeningInvariantsR45(t *testing.T) {
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(b)
	}

	scan := read("views/scan.js")
	for _, want := range []string{
		`function safeConfidence(raw)`,
		`function clampCoord(v)`,
		`await reader.cancel();`,
		`reader.releaseLock();`,
		`if (typeof model !== 'string' || !model) return 'Neon';`,
		`role="region" aria-label="${esc(t('scan.dropzoneAria'))}"`,
		`role="img" aria-label="${esc(t('scan.spineTitle', { num: currentIdx + 1 }))}"`,
		`if (e.ctrlKey || e.metaKey || e.altKey) return;`,
		`navigate('#/scan/' + encodeURIComponent(btn.dataset.resumeScan))`,
		`navigate('#/scan/' + encodeURIComponent(first.id))`,
		`if (imgEl) {`,
		`if (!ctx) return;`,
		`const safeMatches = (Array.isArray(matches) ? matches : []).filter((m) => m && typeof m === 'object');`,
		`if (!Number.isInteger(idx) || idx < 0 || idx >= safeMatches.length) return;`,
		`if (signal?.aborted || activeCandidateId !== cand.id) return;`,
		`renderReviewWorkspace(container, sess, signal);`,
	} {
		if !strings.Contains(scan, want) {
			t.Errorf("views/scan.js missing R45 hardening invariant %q", want)
		}
	}

	series := read("views/series.js")
	for _, want := range []string{
		`let detachParentAbort = null;`,
		`function safeReadingStatus(raw)`,
		`const missingLen = (s) => (Array.isArray(s?.missing_volumes) ? s.missing_volumes.length : 0);`,
		`const detailPanel = container.querySelector('.series-detail-panel');`,
		`if (detailPanel) wireGridEvents(detailPanel);`,
		`const expRaw = String(fd.get('expected_total') || '').trim();`,
		`aria-label="${esc(label)}"`,
		`if (!sid || !Number.isInteger(vol) || vol <= 0) return;`,
		`if (isDemoMode()) return;`,
		`filter((it) => it && typeof it === 'object')`,
	} {
		if !strings.Contains(series, want) {
			t.Errorf("views/series.js missing R45 hardening invariant %q", want)
		}
	}

	settings := read("views/settings.js")
	for _, want := range []string{
		`const active = (typeof current === 'string' && current.trim()) ? current.trim() : 'gemini-4-helium';`,
		`spellcheck="false" autocapitalize="off"`,
		`const key = String(fd.get('gemini_api_key') || '').trim();`,
		`if (form.gemini_api_key) form.gemini_api_key.value = '';`,
		`toast(t('settings.queuedEnrichToast', { count: Number(res?.queued) || 0 }));`,
		`typeof res.message === 'string' && res.message`,
		`onConnected: () => { if (!signal?.aborted) renderSettings(container, signal); }`,
	} {
		if !strings.Contains(settings, want) {
			t.Errorf("views/settings.js missing R45 hardening invariant %q", want)
		}
	}
}

func stageViewSandbox(t *testing.T, viewName string) string {
	t.Helper()
	tmp := t.TempDir()
	viewsDir := filepath.Join(tmp, "views")
	if err := os.MkdirAll(viewsDir, 0o755); err != nil {
		t.Fatalf("mkdir views: %v", err)
	}
	src, err := os.ReadFile(filepath.Join("views", viewName))
	if err != nil {
		t.Fatalf("read views/%s: %v", viewName, err)
	}
	if err := os.WriteFile(filepath.Join(viewsDir, viewName), src, 0o644); err != nil {
		t.Fatalf("write sandbox views/%s: %v", viewName, err)
	}
	return tmp
}

func runNodeScript(t *testing.T, dir string, script string) {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}
	scriptPath := filepath.Join(dir, "run.mjs")
	if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
		t.Fatalf("write run.mjs: %v", err)
	}
	cmd := exec.Command(nodeBin, scriptPath)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("node runtime test failed: %v\n%s", err, out.String())
	}
}

func TestScanStreamReaderCleanupR45(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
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

function makeSseResponse(chunks, counters) {
  let idx = 0;
  const enc = new TextEncoder();
  return {
    ok: true,
    status: 200,
    headers: { get: (k) => (k.toLowerCase() === 'content-type' ? 'text/event-stream' : '') },
    body: {
      getReader() {
        return {
          async read() {
            if (idx >= chunks.length) return { value: undefined, done: true };
            return { value: enc.encode(chunks[idx++]), done: false };
          },
          async cancel() { counters.cancelled += 1; },
          releaseLock() { counters.released += 1; },
        };
      },
    },
  };
}

// 1. SSE error frame cancels and releases reader cleanly.
{
  const counters = { cancelled: 0, released: 0 };
  globalThis.fetch = async () => makeSseResponse([
    'event: progress\ndata: {"session_id":"s1","stage":"reading"}\n\n',
    'event: error\ndata: {"error":"boom","status":502,"code":"AI_FAIL"}\n\n',
    'event: progress\ndata: {"session_id":"s1","stage":"saving"}\n\n',
  ], counters);

  await assert.rejects(
    () => postScanWithProgress({}, () => {}),
    (err) => err.message === 'boom' && err.fromStream === true,
  );
  assert.equal(counters.cancelled, 1, 'reader must be cancelled on SSE error');
  assert.equal(counters.released, 1, 'reader lock must be released on SSE error');
}

// 2. Aborted signal breaks read loop and cancels/releases reader cleanly.
{
  const counters = { cancelled: 0, released: 0 };
  const ac = new AbortController();
  ac.abort();
  globalThis.fetch = async () => makeSseResponse([
    'event: progress\ndata: {"session_id":"s2","stage":"preparing"}\n\n',
  ], counters);

  await assert.rejects(() => postScanWithProgress({}, () => {}, ac.signal));
  assert.equal(counters.cancelled, 1, 'reader must be cancelled when aborted');
  assert.equal(counters.released, 1, 'reader lock must be released when aborted');
}

// 3. Completed stream returns session and releases reader without cancelling.
{
  const counters = { cancelled: 0, released: 0 };
  globalThis.fetch = async () => makeSseResponse([
    'event: complete\ndata: {"id":"s3","total_candidates":2}\n\n',
  ], counters);

  const out = await postScanWithProgress({}, () => {});
  assert.equal(out.session.id, 's3');
  assert.equal(counters.cancelled, 0, 'completed stream must not cancel reader');
  assert.equal(counters.released, 1, 'completed stream must release reader lock');
}
`
	runNodeScript(t, tmp, script)
}

func TestSeriesAndSettingsRuntimeHardeningR45(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}

	// --- series.js ---
	seriesDir := stageViewSandbox(t, "series.js")
	seriesStubs := map[string]string{
		"app.js": `
export const calls = [];
let mockHandler = async () => ({});
export function setMockApi(fn) { mockHandler = fn; }
export const api = async (path, opts) => { calls.push({ path, opts }); return mockHandler(path, opts); };
export const applyDynamicVisuals = () => {};
export const coverImgUrl = (it) => (it && it.cover_url ? String(it.cover_url) : '');
export const esc = (s) => String(s ?? '').replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('>','&gt;').replaceAll('"','&quot;').replaceAll("'",'&#39;');
export const toast = () => {};
export const openItemDetail = () => {};
export const isAbortError = (e) => Boolean(e && e.name === 'AbortError');
export const withSubmitLock = async (_t, fn) => fn();
`,
		"auth.js": `export const isDemoMode = () => false;`,
		"i18n.js": `
export const getLocale = () => 'en';
export const t = (k) => k;
export const tHtml = (k) => k;
export const tItemType = (k) => String(k || '');
export const tItemTypeShort = (k) => String(k || '');
export const tReadingStatus = (k) => String(k || '');
`,
	}
	for name, body := range seriesStubs {
		if err := os.WriteFile(filepath.Join(seriesDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write series stub %s: %v", name, err)
		}
	}

	seriesScript := `
import assert from 'node:assert/strict';
import { renderSeries } from './views/series.js';
import { setMockApi, calls } from './app.js';

function makeEl(tag, attrs = {}) {
  return {
    tagName: tag.toUpperCase(),
    dataset: attrs.dataset || {},
    disabled: false,
    hidden: false,
    value: '',
    listeners: new Map(),
    addEventListener(type, fn) {
      const list = this.listeners.get(type) || [];
      list.push(fn);
      this.listeners.set(type, list);
    },
    async trigger(type, e = { stopPropagation() {}, preventDefault() {} }) {
      for (const fn of (this.listeners.get(type) || [])) await fn(e);
    },
    classList: { toggle() {}, add() {}, remove() {} },
    setAttribute() {},
    getAttribute() { return ''; },
    querySelectorAll() { return []; },
    querySelector() { return null; },
    focus() {},
    setSelectionRange() {},
  };
}

const wishlistBtn = makeEl('button', { dataset: { seriesId: 'ser-1', wishlistVol: '2' } });
const resultsEl = makeEl('div');
resultsEl.querySelectorAll = (sel) => (sel === '[data-wishlist-vol]' ? [wishlistBtn] : []);
const detailPanel = makeEl('div');
const container = {
  innerHTML: '',
  querySelectorAll(sel) { return sel === '[data-wishlist-vol]' ? [wishlistBtn] : []; },
  querySelector(sel) { return sel === '.series-detail-panel' ? detailPanel : null; },
};

globalThis.document = {
  activeElement: null,
  getElementById(id) {
    if (id === 'series-results') return resultsEl;
    return null;
  },
};
globalThis.window = { location: { hash: '' } };

const parentAC = new AbortController();
let addCount = 0;
let remCount = 0;
const origAdd = parentAC.signal.addEventListener.bind(parentAC.signal);
const origRem = parentAC.signal.removeEventListener.bind(parentAC.signal);
parentAC.signal.addEventListener = (...a) => { addCount += 1; return origAdd(...a); };
parentAC.signal.removeEventListener = (...a) => { remCount += 1; return origRem(...a); };

setMockApi(async (p) => {
  if (p === '/api/series') {
    return {
      series: [
        { id: 'ser-1', name: 'Test Series', owned_count: 1, missing_volumes: 'bad-non-array', owned_volumes: null, max_volume: 3, expected_total: -5 },
        null,
      ],
    };
  }
  if (p === '/api/series/ser-1') {
    return {
      id: 'ser-1',
      name: 'Test Series',
      owned_count: 1,
      missing_volumes: [2],
      owned_volumes: [1],
      max_volume: 2,
      items: [null, { id: 'i1', title: 'Vol 1', reading_status: 'bad" onclick="x' }],
    };
  }
  return {};
});

await renderSeries(container, 'ser-1', { signal: parentAC.signal });
// XSS status class must be normalized to unread, never echoing raw attribute payload.
assert.equal(container.innerHTML.includes('badge-bad'), false);
assert.equal(container.innerHTML.includes('badge-unread'), true);
// Missing volume pill button must include aria-label.
assert.equal(container.innerHTML.includes('aria-label="series.volMissingTitle"'), true);
// Grid wishlist button must only have ONE click listener (detail panel must not re-bind #series-results).
assert.equal((wishlistBtn.listeners.get('click') || []).length, 1);

// Re-render detaches prior parentSignal abort listener so listeners do not accumulate.
await renderSeries(container, 'ser-1', { signal: parentAC.signal });
assert.equal(addCount, 2);
assert.equal(remCount, 1);

// Malformed non-object detail response is safely ignored.
setMockApi(async (p) => {
  if (p === '/api/series') return { series: [{ id: 'ser-1', name: 'A', owned_count: 1 }] };
  return 'not-an-object';
});
await renderSeries(container, 'ser-1', { signal: parentAC.signal });
assert.equal(container.innerHTML.includes('series-detail-panel'), false);
assert.ok(calls.length > 0);
`
	runNodeScript(t, seriesDir, seriesScript)

	// --- settings.js ---
	settingsDir := stageViewSandbox(t, "settings.js")
	settingsStubs := map[string]string{
		"app.js": `
export const calls = [];
export const toasts = [];
let mockHandler = async () => ({});
export function setMockApi(fn) { mockHandler = fn; }
export const api = async (path, opts) => { calls.push({ path, opts }); return mockHandler(path, opts); };
export const esc = (s) => String(s ?? '').replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('>','&gt;').replaceAll('"','&quot;').replaceAll("'",'&#39;');
export const url = (p) => p;
export const state = { stats: null };
export const toast = (m, err) => { toasts.push({ m, err }); };
export const getThemePreference = () => 'system';
export const setTheme = () => {};
export const isAbortError = (e) => Boolean(e && e.name === 'AbortError');
export const confirmDialog = async () => true;
export const withSubmitLock = async (_t, fn) => fn();
export const openImportDialog = () => {};
`,
		"auth.js":        `export const isDemoMode = () => false;`,
		"byok_wizard.js": `export const openByokWizard = () => {}; export const renderQuotaPill = () => '';`,
		"i18n.js": `
export const getLocale = () => 'en';
export const setLocale = () => {};
export const t = (k, v) => (v && 'count' in v ? k + ':' + v.count : k);
export const tHtml = (k) => k;
`,
	}
	for name, body := range settingsStubs {
		if err := os.WriteFile(filepath.Join(settingsDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("write settings stub %s: %v", name, err)
		}
	}

	settingsScript := `
import assert from 'node:assert/strict';
import { renderSettings } from './views/settings.js';
import { setMockApi, calls, toasts } from './app.js';

function makeEl() {
  const listeners = new Map();
  return {
    textContent: '',
    className: '',
    hidden: false,
    attrs: new Map(),
    setAttribute(k, v) { this.attrs.set(k, v); },
    addEventListener(type, fn) { listeners.set(type, fn); },
    async fire(type, e = { preventDefault() {}, currentTarget: this }) {
      const fn = listeners.get(type);
      if (fn) await fn(e);
    },
  };
}

const form = makeEl();
form.gemini_api_key = { value: '  dummy-key-r45  ' };
const enrichBtn = makeEl();
const testKeyBtn = makeEl();
const msgBox = makeEl();
const els = {
  'settings-form': form,
  'btn-enrich-all': enrichBtn,
  'btn-test-saved-key': testKeyBtn,
  'byok-saved-probe-msg': msgBox,
};
globalThis.document = { getElementById: (id) => els[id] || null };
globalThis.FormData = class {
  constructor() {}
  get(k) {
    if (k === 'gemini_api_key') return form.gemini_api_key.value;
    if (k === 'vision_model') return 'gemini-4-helium';
    if (k === 'summary_model') return 'gemini-3.5-flash-lite';
    if (k === 'preferred_language') return 'en';
    return null;
  }
};

const container = { innerHTML: '' };
setMockApi(async (p, opts) => {
  if (p === '/api/settings' && (!opts || !opts.method)) {
    // Non-string model values and invalid quota shape must not crash renderSettings.
    return { vision_model: 12345, summary_model: { nested: true }, quota: [] };
  }
  if (p === '/api/enrich/missing') return null;
  if (p === '/api/settings/test-key') return { valid: true, message: { not: 'a-string' } };
  if (p === '/api/settings' && opts?.method === 'PUT') return {};
  return {};
});

await renderSettings(container);
assert.equal(container.innerHTML.includes('spellcheck="false"'), true);
assert.equal(container.innerHTML.includes('autocapitalize="off"'), true);

await enrichBtn.fire('click');
assert.equal(toasts[toasts.length - 1].m, 'settings.queuedEnrichToast:0');

await testKeyBtn.fire('click');
assert.equal(msgBox.textContent, 'settings.savedKeyValid');
assert.equal(msgBox.attrs.get('role'), 'status');

await form.fire('submit', { preventDefault() {}, currentTarget: form });
await new Promise((r) => setTimeout(r, 0));
assert.equal(form.gemini_api_key.value, '', 'saved API key input must be cleared on success');
const putCall = calls.find((c) => c.path === '/api/settings' && c.opts?.method === 'PUT');
assert.ok(putCall);
assert.equal(JSON.parse(putCall.opts.body).gemini_api_key, 'dummy-key-r45');
`
	runNodeScript(t, settingsDir, settingsScript)
}
