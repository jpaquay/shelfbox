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
    'referrer-policy': 'strict-origin-when-cross-origin',
    'permissions-policy': 'camera=(self), microphone=(self), geolocation=()',
    'cross-origin-opener-policy': 'same-origin-allow-popups',
    'cross-origin-resource-policy': 'same-origin',
    'content-security-policy':
      "default-src 'self'; script-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'",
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

function makeHealthyRoutes(overrides = {}) {
  return {
    '/livez': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: makeHeaders() }),
    '/readyz': () => new Response(JSON.stringify({ status: 'ready' }), { status: 200, headers: makeHeaders() }),
    '/': () =>
      new Response('<!doctype html><html></html>', {
        status: 200,
        headers: makeHeaders({
          'content-type': 'text/html; charset=utf-8',
          'cache-control': 'no-cache',
        }),
      }),
    '/sw.js': () =>
      new Response('self.addEventListener("fetch", () => {});', {
        status: 200,
        headers: makeHeaders({
          'content-type': 'application/javascript; charset=utf-8',
          'cache-control': 'no-cache',
        }),
      }),
    '/api/items': () =>
      new Response(JSON.stringify({ error: 'authentication required' }), {
        status: 401,
        headers: makeHeaders({ 'cache-control': 'no-store' }),
      }),
    ...overrides,
  };
}

test('parseArgs validates flags and normalizes base URL', () => {
  const parsed = parseArgs(['--base-url', 'https://shelfbox.example.com/', '--json', '--timeout-ms', '5000']);
  assert.equal(parsed.baseUrl, 'https://shelfbox.example.com');
  assert.equal(parsed.livenessPath, '/livez');
  assert.equal(parsed.format, 'json');
  assert.equal(parsed.timeoutMs, 5000);

  const md = parseArgs([
    '--base-url=https://shelfbox.example.com/sub/',
    '--liveness-path=healthz',
    '--markdown',
  ]);
  assert.equal(md.baseUrl, 'https://shelfbox.example.com/sub');
  assert.equal(md.livenessPath, '/healthz');
  assert.equal(md.format, 'markdown');

  assert.throws(() => parseArgs([]), /Missing required --base-url/);
  assert.throws(() => parseArgs(['--base-url', 'ftp://example.com']), /must use http:\/\/ or https:\/\//);
  assert.throws(() => parseArgs(['--base-url', 'https://example.com', '--liveness-path', '../etc']), /Invalid --liveness-path/);
  assert.throws(() => parseArgs(['--base-url', 'https://example.com', '--timeout-ms', '50']), /between 500 and 30000/);
  assert.throws(() => parseArgs(['--unknown']), /Unknown argument/);
});

test('runAudit passes when all endpoints, security headers, and cache controls conform', async () => {
  const fetchImpl = makeMockFetch(makeHealthyRoutes());

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 2000,
    fetchImpl,
  });

  assert.equal(report.ok, true);
  assert.equal(report.summary.failed, 0);
  assert.equal(report.summary.passed, 13);

  const jsonOut = JSON.parse(formatJSON(report));
  assert.equal(jsonOut.ok, true);

  const mdOut = formatMarkdown(report);
  assert.match(mdOut, /## ShelfBox Live Smoke Audit \(PASS\)/);
  assert.match(mdOut, /`livez`/);
  assert.match(mdOut, /`sw-js-cache`/);
  assert.match(mdOut, /`api-items-unauth-401`/);

  const txtOut = formatText(report);
  assert.match(txtOut, /ShelfBox Live Smoke Audit: PASS/);
});

test('runAudit evaluates security headers from /readyz when /livez fails with GFE 404', async () => {
  const gfe404Headers = new Headers({
    'content-type': 'text/html; charset=utf-8',
    'referrer-policy': 'no-referrer',
  });
  const fetchImpl = makeMockFetch(
    makeHealthyRoutes({
      '/livez': () => new Response('<html>404</html>', { status: 404, headers: gfe404Headers }),
    })
  );

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 2000,
    fetchImpl,
  });

  assert.equal(report.ok, false);
  const byId = Object.fromEntries(report.checks.map((c) => [c.id, c]));
  assert.equal(byId.livez.passed, false);
  assert.equal(byId.readyz.passed, true);
  assert.equal(byId['header-hsts'].passed, true);
  assert.equal(byId['header-csp'].passed, true);
  assert.equal(byId['header-corp'].passed, true);
});

test('runAudit fails closed when /api/items returns 200 instead of 401', async () => {
  const fetchImpl = makeMockFetch(
    makeHealthyRoutes({
      '/api/items': () =>
        new Response(JSON.stringify({ items: [], total: 0 }), {
          status: 200,
          headers: makeHeaders({ 'cache-control': 'no-store' }),
        }),
    })
  );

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

test('runAudit detects weak framing, missing CSP directives, missing CORP/COOP/Permissions-Policy, and stale cache headers', async () => {
  const weakHeaders = new Headers({
    'content-type': 'application/json',
    'x-frame-options': 'SAMEORIGIN',
    'content-security-policy': "default-src 'self'; frame-ancestors 'none'",
  });
  const fetchImpl = makeMockFetch({
    '/livez': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: weakHeaders }),
    '/readyz': () => new Response(JSON.stringify({ error: 'database unavailable' }), { status: 503, headers: weakHeaders }),
    '/': () =>
      new Response('<!doctype html><html></html>', {
        status: 200,
        headers: new Headers({ 'content-type': 'text/html', 'cache-control': 'public, max-age=300' }),
      }),
    '/sw.js': () =>
      new Response('self.addEventListener("fetch", () => {});', {
        status: 200,
        headers: new Headers({ 'content-type': 'application/javascript', 'cache-control': 'public, max-age=300' }),
      }),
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
  assert.ok(failedIds.has('header-permissions-policy'));
  assert.ok(failedIds.has('header-coop'));
  assert.ok(failedIds.has('header-corp'));
  assert.ok(failedIds.has('spa-root-cache'));
  assert.ok(failedIds.has('sw-js-cache'));
  assert.ok(failedIds.has('api-items-unauth-401'));
});

test('runAudit rejects unsafe-inline in style-src-elem', async () => {
  const unsafeStyleHeaders = makeHeaders({
    'content-security-policy':
      "default-src 'self'; script-src 'self'; style-src-elem 'self' 'unsafe-inline'; style-src-attr 'unsafe-inline'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'",
  });
  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    timeoutMs: 2000,
    fetchImpl: makeMockFetch(
      makeHealthyRoutes({
        '/livez': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: unsafeStyleHeaders }),
      })
    ),
  });
  assert.equal(report.ok, false);
  const cspCheck = report.checks.find((c) => c.id === 'header-csp');
  assert.equal(cspCheck.passed, false);
  assert.match(cspCheck.detail, /style-src-elem without 'unsafe-inline'/);
});

test('runAudit supports custom --liveness-path /healthz', async () => {
  const fetchImpl = makeMockFetch(
    makeHealthyRoutes({
      '/healthz': () => new Response(JSON.stringify({ status: 'ok' }), { status: 200, headers: makeHeaders() }),
    })
  );

  const report = await runAudit({
    baseUrl: 'https://shelfbox.example.com',
    livenessPath: '/healthz',
    timeoutMs: 2000,
    fetchImpl,
  });

  assert.equal(report.ok, true);
  assert.ok(report.checks.some((c) => c.id === 'healthz' && c.passed));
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
  const liveCheck = report.checks.find((c) => c.id === 'livez');
  assert.equal(liveCheck.passed, false);
  assert.match(liveCheck.detail, /Timed out after 50ms/);
});
