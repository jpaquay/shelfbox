import test from 'node:test';
import assert from 'node:assert/strict';
import {
  parseArgs,
  runAudit,
  formatJSON,
  formatMarkdown,
  formatText,
} from './audit_live_site.mjs';

function makeHeaders(overrides = {}) {
  return new Headers({
    'content-type': 'application/json; charset=utf-8',
    'strict-transport-security': 'max-age=31536000; includeSubDomains',
    'x-content-type-options': 'nosniff',
    'x-frame-options': 'DENY',
    'referrer-policy': 'same-origin',
    'content-security-policy': "default-src 'self'; object-src 'none'; frame-ancestors 'none'",
    ...overrides,
  });
}

function makeMockFetch(routes) {
  return async (url, init = {}) => {
    const pathname = new URL(url).pathname;
    const handler = routes[pathname];
    if (!handler) {
      return new Response(JSON.stringify({ error: 'not found' }), {
        status: 404,
        headers: makeHeaders(),
      });
    }
    return handler(url, init);
  };
}

test('parseArgs validates flags and normalizes base URL', () => {
  const parsed = parseArgs(['--base-url', 'https://shelfbox.example.com/', '--json', '--timeout-ms', '5000']);
  assert.equal(parsed.baseUrl, 'https://shelfbox.example.com');
  assert.equal(parsed.format, 'json');
  assert.equal(parsed.timeoutMs, 5000);

  const md = parseArgs(['--base-url=https://shelfbox.example.com/sub/', '--markdown']);
  assert.equal(md.baseUrl, 'https://shelfbox.example.com/sub');
  assert.equal(md.format, 'markdown');

  assert.throws(() => parseArgs([]), /Missing required --base-url/);
  assert.throws(() => parseArgs(['--base-url', 'ftp://example.com']), /must use http:\/\/ or https:\/\//);
  assert.throws(() => parseArgs(['--base-url', 'https://example.com', '--timeout-ms', '50']), /between 500 and 30000/);
  assert.throws(() => parseArgs(['--unknown']), /Unknown argument/);
});

test('runAudit passes when all endpoints and security headers conform', async () => {
  const fetchImpl = makeMockFetch({
    '/healthz': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: makeHeaders() }),
    '/readyz': () => new Response(JSON.stringify({ status: 'ready' }), { status: 200, headers: makeHeaders() }),
    '/api/items': () =>
      new Response(JSON.stringify({ error: 'authentication required' }), {
        status: 401,
        headers: makeHeaders({ 'cache-control': 'no-store' }),
      }),
  });

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 2000,
    fetchImpl,
  });

  assert.equal(report.ok, true);
  assert.equal(report.summary.failed, 0);
  assert.equal(report.summary.passed, 8);

  const jsonOut = JSON.parse(formatJSON(report));
  assert.equal(jsonOut.ok, true);

  const mdOut = formatMarkdown(report);
  assert.match(mdOut, /## ShelfBox Live Smoke Audit \(PASS\)/);
  assert.match(mdOut, /`api-items-unauth-401`/);

  const txtOut = formatText(report);
  assert.match(txtOut, /ShelfBox Live Smoke Audit: PASS/);
});

test('runAudit fails closed when /api/items returns 200 instead of 401', async () => {
  const fetchImpl = makeMockFetch({
    '/healthz': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: makeHeaders() }),
    '/readyz': () => new Response(JSON.stringify({ status: 'ready' }), { status: 200, headers: makeHeaders() }),
    '/api/items': () =>
      new Response(JSON.stringify({ items: [], total: 0 }), {
        status: 200,
        headers: makeHeaders({ 'cache-control': 'no-store' }),
      }),
  });

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 2000,
    fetchImpl,
  });

  assert.equal(report.ok, false);
  const check = report.checks.find((c) => c.id === 'api-items-unauth-401');
  assert.equal(check.passed, false);
  assert.equal(check.status, 200);
});

test('runAudit detects missing security headers and unhealthy /readyz', async () => {
  const weakHeaders = new Headers({
    'content-type': 'application/json',
  });
  const fetchImpl = makeMockFetch({
    '/healthz': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: weakHeaders }),
    '/readyz': () => new Response(JSON.stringify({ error: 'database unavailable' }), { status: 503, headers: weakHeaders }),
    '/api/items': () => new Response(JSON.stringify({ error: 'unauthorized' }), { status: 401, headers: weakHeaders }),
  });

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 2000,
    fetchImpl,
  });

  assert.equal(report.ok, false);
  const failedIds = new Set(report.checks.filter((c) => !c.passed).map((c) => c.id));
  assert.ok(failedIds.has('readyz'));
  assert.ok(failedIds.has('header-hsts'));
  assert.ok(failedIds.has('header-nosniff'));
  assert.ok(failedIds.has('header-csp'));
  assert.ok(failedIds.has('header-frame-protection'));
  assert.ok(failedIds.has('header-referrer-policy'));
  assert.ok(failedIds.has('api-items-unauth-401'));
});

test('runAudit enforces bounded request timeouts', async () => {
  const slowFetch = (_url, init) =>
    new Promise((_resolve, reject) => {
      init.signal.addEventListener('abort', () => {
        reject(init.signal.reason || new Error('aborted'));
      });
    });

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 50,
    fetchImpl: slowFetch,
  });

  assert.equal(report.ok, false);
  const healthCheck = report.checks.find((c) => c.id === 'healthz');
  assert.equal(healthCheck.passed, false);
  assert.match(healthCheck.detail, /Timed out after 50ms/);
});
