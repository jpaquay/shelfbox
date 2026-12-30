import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, '..');
const webRoot = path.join(repoRoot, 'web');

function walkJs(dir) {
  const out = [];
  for (const ent of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, ent.name);
    if (ent.isDirectory()) out.push(...walkJs(p));
    else if (ent.name.endsWith('.js')) out.push(p);
  }
  return out;
}

function stripCommentsAndStrings(src) {
  return src
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/\/\/[^\n]*/g, '')
    .replace(/`(?:\\.|[^`\\])*`/g, '``')
    .replace(/'(?:\\.|[^'\\])*'/g, "''")
    .replace(/"(?:\\.|[^"\\])*"/g, '""');
}

test('all web ES module relative imports resolve and no shared helper is called unimported', () => {
  const files = walkJs(webRoot);
  const exportsByFile = new Map();

  for (const f of files) {
    const src = fs.readFileSync(f, 'utf8');
    const exps = new Set();
    for (const m of src.matchAll(/export\s+(?:async\s+)?(?:function|const|let|var|class)\s+([A-Za-z_$][A-Za-z0-9_$]*)/g)) {
      exps.add(m[1]);
    }
    exportsByFile.set(path.resolve(f), exps);
  }

  const sharedHelpers = new Set();
  for (const rel of ['app.js', 'auth.js', 'i18n.js', 'byok_wizard.js', 'import_queue.js']) {
    const exps = exportsByFile.get(path.resolve(webRoot, rel));
    if (exps) {
      for (const name of exps) sharedHelpers.add(name);
    }
  }

  for (const f of files) {
    const relFile = path.relative(repoRoot, f);
    const src = fs.readFileSync(f, 'utf8');
    const imported = new Set();

    for (const m of src.matchAll(/import\s*\{([^}]+)\}\s*from\s*['"]([^'"]+)['"]/g)) {
      const target = m[2];
      if (!target.startsWith('.')) continue;
      const resolved = path.resolve(path.dirname(f), target);
      const targetExps = exportsByFile.get(resolved);
      assert.ok(targetExps, `${relFile} imports missing module ${target}`);

      const names = m[1].split(',').map((s) => s.trim()).filter(Boolean);
      for (const entry of names) {
        const parts = entry.split(/\s+as\s+/);
        const orig = parts[0].trim();
        const local = (parts[1] || parts[0]).trim();
        imported.add(local);
        assert.ok(targetExps.has(orig), `${relFile} imports missing export "${orig}" from ${target}`);
      }
    }

    if (relFile.startsWith(path.join('web', 'locales'))) continue;

    const ownExports = exportsByFile.get(path.resolve(f)) || new Set();
    const stripped = stripCommentsAndStrings(src);
    for (const name of sharedHelpers) {
      if (name.length <= 1 && name !== 't') continue;
      if (imported.has(name) || ownExports.has(name)) continue;
      const declRe = new RegExp(`(?:function|const|let|var|class)\\s+${name}\\b|\\b${name}\\s*=\\s*(?:async\\s*)?\\(|(?:const|let|var)\\s*\\{[^}]*\\b${name}\\b[^}]*\\}|[,({]\\s*${name}\\s*[,)=]`);
      if (declRe.test(stripped)) continue;
      const callRe = new RegExp(`(?<![.\\w$])${name}\\s*\\(`);
      assert.ok(
        !callRe.test(stripped),
        `${relFile} calls ${name}() without importing or declaring it`
      );
    }
  }
});

test('postScanWithProgress calls url("/api/scans") and streams SSE progress + complete', async () => {
  const prevWindow = globalThis.window;
  const prevDocument = globalThis.document;
  const prevNavigator = globalThis.navigator;
  const prevFetch = globalThis.fetch;
  const prevLocalStorage = globalThis.localStorage;
  const prevCustomEvent = globalThis.CustomEvent;

  let capturedUrl = '';
  let capturedOpts = null;
  const progressEvents = [];
  const completeSession = { id: 'scan-test-123', status: 'ready', total_candidates: 3 };

  const ssePayload = [
    'event: progress',
    'data: {"session_id":"scan-test-123","stage":"triage","total_tiles":2,"completed_tiles":0}',
    '',
    'event: complete',
    `data: ${JSON.stringify(completeSession)}`,
    '',
  ].join('\n');

  const noopEl = {
    addEventListener() {},
    removeEventListener() {},
    setAttribute() {},
    getAttribute() { return ''; },
    querySelector() { return null; },
    querySelectorAll() { return []; },
    classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
    style: {},
    dataset: {},
    textContent: '',
    innerHTML: '',
    hidden: false,
    disabled: false,
  };

  globalThis.window = {
    location: { pathname: '/', href: 'https://shelfbox.test/', hash: '#/scan', origin: 'https://shelfbox.test' },
    matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
    addEventListener() {},
    removeEventListener() {},
    dispatchEvent() {},
  };
  globalThis.document = {
    documentElement: noopEl,
    body: noopEl,
    readyState: 'loading',
    addEventListener() {},
    removeEventListener() {},
    getElementById() { return null; },
    querySelector() { return null; },
    querySelectorAll() { return []; },
    createElement() { return { ...noopEl }; },
  };
  Object.defineProperty(globalThis, 'navigator', {
    configurable: true,
    value: { onLine: true, language: 'en-US', languages: ['en-US'] },
  });
  globalThis.localStorage = {
    getItem() { return null; },
    setItem() {},
    removeItem() {},
  };
  if (typeof globalThis.CustomEvent === 'undefined') {
    globalThis.CustomEvent = class CustomEvent extends Event {
      constructor(type, init = {}) {
        super(type);
        this.detail = init.detail;
      }
    };
  }
  globalThis.fetch = async (reqUrl, opts) => {
    capturedUrl = String(reqUrl);
    capturedOpts = opts;
    const encoder = new TextEncoder();
    const stream = new ReadableStream({
      start(controller) {
        controller.enqueue(encoder.encode(ssePayload));
        controller.close();
      },
    });
    return new Response(stream, {
      status: 200,
      headers: { 'Content-Type': 'text/event-stream; charset=utf-8' },
    });
  };

  try {
    const scanMod = await import(`../web/views/scan.js?t=${Date.now()}`);
    const fd = new FormData();
    const outcome = await scanMod.postScanWithProgress(fd, (ev) => progressEvents.push(ev));

    assert.equal(capturedUrl, '/api/scans');
    assert.equal(capturedOpts?.method, 'POST');
    assert.equal(capturedOpts?.headers?.Accept, 'text/event-stream');
    assert.equal(progressEvents.length, 1);
    assert.equal(progressEvents[0].stage, 'triage');
    assert.deepEqual(outcome.session, completeSession);
  } finally {
    if (prevWindow === undefined) delete globalThis.window; else globalThis.window = prevWindow;
    if (prevDocument === undefined) delete globalThis.document; else globalThis.document = prevDocument;
    if (prevNavigator === undefined) delete globalThis.navigator; else Object.defineProperty(globalThis, 'navigator', { configurable: true, value: prevNavigator });
    if (prevFetch === undefined) delete globalThis.fetch; else globalThis.fetch = prevFetch;
    if (prevLocalStorage === undefined) delete globalThis.localStorage; else globalThis.localStorage = prevLocalStorage;
    if (prevCustomEvent === undefined) delete globalThis.CustomEvent; else globalThis.CustomEvent = prevCustomEvent;
  }
});
