#!/usr/bin/env node
/**
 * ShelfBox Read-Only Live Smoke Auditor (zero dependencies).
 *
 * Usage:
 *   node scripts/audit_live_site.mjs --base-url https://shelfbox.example.com [--liveness-path /livez] [--json|--markdown] [--timeout-ms 8000]
 */

import { pathToFileURL } from 'node:url';

const DEFAULT_TIMEOUT_MS = 8000;
const MIN_TIMEOUT_MS = 500;
const MAX_TIMEOUT_MS = 30000;
const DEFAULT_LIVENESS_PATH = '/livez';

function normalizePath(rawPath, flagName) {
  const trimmed = String(rawPath ?? '').trim();
  if (!trimmed || /\s/.test(trimmed) || trimmed.includes('..') || trimmed.includes('://')) {
    throw new Error(`Invalid ${flagName}: ${rawPath}`);
  }
  return trimmed.startsWith('/') ? trimmed : `/${trimmed}`;
}

export function parseArgs(argv) {
  let baseUrl = '';
  let livenessPath = DEFAULT_LIVENESS_PATH;
  let format = 'text';
  let timeoutMs = DEFAULT_TIMEOUT_MS;
  let help = false;

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '--help' || arg === '-h') {
      help = true;
    } else if (arg === '--base-url') {
      baseUrl = argv[i + 1] ?? '';
      i += 1;
    } else if (arg.startsWith('--base-url=')) {
      baseUrl = arg.slice('--base-url='.length);
    } else if (arg === '--liveness-path') {
      livenessPath = normalizePath(argv[i + 1] ?? '', '--liveness-path');
      i += 1;
    } else if (arg.startsWith('--liveness-path=')) {
      livenessPath = normalizePath(arg.slice('--liveness-path='.length), '--liveness-path');
    } else if (arg === '--json') {
      format = 'json';
    } else if (arg === '--markdown' || arg === '--md') {
      format = 'markdown';
    } else if (arg === '--timeout-ms') {
      timeoutMs = Number(argv[i + 1]);
      i += 1;
    } else if (arg.startsWith('--timeout-ms=')) {
      timeoutMs = Number(arg.slice('--timeout-ms='.length));
    } else {
      throw new Error(`Unknown argument: ${arg}`);
    }
  }

  if (help) {
    return { help: true, baseUrl: '', livenessPath, format, timeoutMs };
  }

  if (!baseUrl) {
    throw new Error('Missing required --base-url <https://...> argument');
  }

  let parsed;
  try {
    parsed = new URL(baseUrl);
  } catch {
    throw new Error(`Invalid --base-url: ${baseUrl}`);
  }
  if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
    throw new Error(`--base-url must use http:// or https:// (got ${parsed.protocol})`);
  }

  if (!Number.isFinite(timeoutMs) || timeoutMs < MIN_TIMEOUT_MS || timeoutMs > MAX_TIMEOUT_MS) {
    throw new Error(
      `--timeout-ms must be between ${MIN_TIMEOUT_MS} and ${MAX_TIMEOUT_MS} (got ${timeoutMs})`
    );
  }

  const normalizedBaseUrl = `${parsed.origin}${parsed.pathname.replace(/\/+$/, '')}`;
  return { help: false, baseUrl: normalizedBaseUrl, livenessPath, format, timeoutMs };
}

function getHeader(headers, name) {
  if (!headers) return '';
  if (typeof headers.get === 'function') {
    return (headers.get(name) || '').trim();
  }
  const lower = name.toLowerCase();
  for (const [k, v] of Object.entries(headers)) {
    if (k.toLowerCase() === lower) {
      return String(v ?? '').trim();
    }
  }
  return '';
}

async function boundedGet(url, timeoutMs, fetchImpl, accept = 'application/json') {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(new Error(`Timed out after ${timeoutMs}ms`)), timeoutMs);
  const startedAt = Date.now();
  try {
    const res = await fetchImpl(url, {
      method: 'GET',
      redirect: 'manual',
      headers: {
        Accept: accept,
        'User-Agent': 'shelfbox-live-smoke-auditor/1.0',
      },
      signal: controller.signal,
    });
    const text = await res.text();
    return {
      ok: true,
      status: res.status,
      headers: res.headers,
      text,
      latencyMs: Date.now() - startedAt,
    };
  } catch (err) {
    return {
      ok: false,
      error: err instanceof Error ? err.message : String(err),
      latencyMs: Date.now() - startedAt,
    };
  } finally {
    clearTimeout(timer);
  }
}

function parseHstsMaxAge(headerVal) {
  const match = headerVal.match(/max-age\s*=\s*(\d+)/i);
  return match ? Number(match[1]) : -1;
}

function parseCSP(headerVal) {
  const directives = new Map();
  for (const part of String(headerVal || '').split(';')) {
    const tokens = part.trim().split(/\s+/).filter(Boolean);
    if (tokens.length === 0) continue;
    directives.set(tokens[0].toLowerCase(), tokens.slice(1).map((t) => t.toLowerCase()));
  }
  return directives;
}

function isStrictNoCache(cacheControlHeader) {
  const directives = String(cacheControlHeader || '')
    .split(',')
    .map((d) => d.trim().toLowerCase())
    .filter(Boolean);
  if (directives.length === 0) return false;
  const hasRevalidate = directives.includes('no-cache') || directives.includes('no-store');
  if (!hasRevalidate || directives.includes('immutable')) return false;
  for (const d of directives) {
    const maxAgeMatch = d.match(/^max-age=(\d+)$/);
    if (maxAgeMatch && Number(maxAgeMatch[1]) > 0) {
      return false;
    }
  }
  return true;
}

function isJsonStatusResponse(res, expectedStatusValue) {
  if (!res || !res.ok || res.status !== 200) return false;
  const ct = getHeader(res.headers, 'content-type').toLowerCase();
  if (!ct.includes('application/json')) return false;
  try {
    const body = JSON.parse(res.text);
    return body !== null && body.status === expectedStatusValue;
  } catch {
    return false;
  }
}

function evaluateJsonProbe(id, res, expectedStatusValue) {
  if (!res.ok) {
    return {
      id,
      passed: false,
      detail: `Request failed: ${res.error}`,
      latencyMs: res.latencyMs,
    };
  }
  const ct = getHeader(res.headers, 'content-type').toLowerCase();
  const ok = isJsonStatusResponse(res, expectedStatusValue);
  return {
    id,
    passed: ok,
    status: res.status,
    detail: ok
      ? `HTTP 200 JSON {"status":"${expectedStatusValue}"}`
      : `Expected HTTP 200 JSON {"status":"${expectedStatusValue}"}, got HTTP ${res.status} (${ct || 'no content-type'})`,
    latencyMs: res.latencyMs,
  };
}

function evaluateNoCacheAsset(id, res, expectedMimeFragment, label) {
  if (!res.ok) {
    return {
      id,
      passed: false,
      detail: `Request failed: ${res.error}`,
      latencyMs: res.latencyMs,
    };
  }
  const ct = getHeader(res.headers, 'content-type').toLowerCase();
  const cc = getHeader(res.headers, 'cache-control');
  const ok = res.status === 200 && ct.includes(expectedMimeFragment) && isStrictNoCache(cc);
  return {
    id,
    passed: ok,
    status: res.status,
    detail: ok
      ? `${label}: HTTP 200 (${ct}) with Cache-Control: ${cc}`
      : `${label}: expected HTTP 200 (${expectedMimeFragment}) with Cache-Control: no-cache, got HTTP ${res.status} (${ct || 'no content-type'}, Cache-Control: "${cc || 'absent'}")`,
    latencyMs: res.latencyMs,
  };
}

function selectHeaderSource(candidates) {
  for (const cand of candidates) {
    if (cand.res && cand.res.ok && cand.res.status === 200 && cand.validType) {
      return { headers: cand.res.headers, label: cand.label };
    }
  }
  for (const cand of candidates) {
    if (cand.res && cand.res.ok && cand.res.status !== 404) {
      return { headers: cand.res.headers, label: cand.label };
    }
  }
  return { headers: null, label: 'none (all endpoints returned 404 or failed)' };
}

export async function runAudit({
  baseUrl,
  livenessPath = DEFAULT_LIVENESS_PATH,
  timeoutMs = DEFAULT_TIMEOUT_MS,
  fetchImpl = globalThis.fetch,
}) {
  const parsedBase = new URL(baseUrl);
  const normalizedBase = `${parsedBase.origin}${parsedBase.pathname.replace(/\/+$/, '')}`;
  const cleanLivenessPath = normalizePath(livenessPath, '--liveness-path');
  const livenessId = cleanLivenessPath.replace(/^\/+/, '') || 'livez';
  const isHttps = parsedBase.protocol === 'https:';
  const checks = [];

  // 1. Liveness & readiness probes (run concurrently with SPA/SW/API probes)
  const [liveRes, readyRes, rootRes, swRes, itemsRes] = await Promise.all([
    boundedGet(`${normalizedBase}${cleanLivenessPath}`, timeoutMs, fetchImpl, 'application/json'),
    boundedGet(`${normalizedBase}/readyz`, timeoutMs, fetchImpl, 'application/json'),
    boundedGet(`${normalizedBase}/`, timeoutMs, fetchImpl, 'text/html,application/xhtml+xml'),
    boundedGet(`${normalizedBase}/sw.js`, timeoutMs, fetchImpl, 'application/javascript,*/*'),
    boundedGet(`${normalizedBase}/api/items`, timeoutMs, fetchImpl, 'application/json'),
  ]);

  checks.push(evaluateJsonProbe(livenessId, liveRes, 'ok'));
  checks.push(evaluateJsonProbe('readyz', readyRes, 'ready'));

  // 2. Security headers (evaluated from an app-served endpoint, never a GFE 404)
  const { headers: hdrs, label: hdrSourceLabel } = selectHeaderSource([
    { label: cleanLivenessPath, res: liveRes, validType: isJsonStatusResponse(liveRes, 'ok') },
    { label: '/readyz', res: readyRes, validType: isJsonStatusResponse(readyRes, 'ready') },
    {
      label: '/',
      res: rootRes,
      validType: rootRes.ok && getHeader(rootRes.headers, 'content-type').toLowerCase().includes('text/html'),
    },
    {
      label: '/sw.js',
      res: swRes,
      validType: swRes.ok && getHeader(swRes.headers, 'content-type').toLowerCase().includes('javascript'),
    },
    { label: '/api/items', res: itemsRes, validType: itemsRes.ok && itemsRes.status === 401 },
  ]);

  // 2a. HSTS
  const hsts = getHeader(hdrs, 'strict-transport-security');
  const hstsMaxAge = parseHstsMaxAge(hsts);
  if (!hdrs) {
    checks.push({ id: 'header-hsts', passed: false, detail: `No app response headers available (${hdrSourceLabel})` });
  } else if (!isHttps) {
    checks.push({
      id: 'header-hsts',
      passed: true,
      detail: hsts ? `Present on HTTP (${hsts})` : 'Skipped on non-HTTPS base URL',
    });
  } else {
    const ok = hstsMaxAge >= 31536000;
    checks.push({
      id: 'header-hsts',
      passed: ok,
      detail: ok
        ? `Strict-Transport-Security (${hdrSourceLabel}): ${hsts}`
        : `Missing or weak Strict-Transport-Security on ${hdrSourceLabel} (got "${hsts || 'absent'}")`,
    });
  }

  // 2b. X-Content-Type-Options: nosniff
  const xcto = getHeader(hdrs, 'x-content-type-options');
  const xctoOk = xcto.toLowerCase() === 'nosniff';
  checks.push({
    id: 'header-nosniff',
    passed: xctoOk,
    detail: xctoOk
      ? `X-Content-Type-Options (${hdrSourceLabel}): ${xcto}`
      : `Expected X-Content-Type-Options: nosniff on ${hdrSourceLabel}, got "${xcto || 'absent'}"`,
  });

  // 2c. Content-Security-Policy (strict directives)
  const csp = getHeader(hdrs, 'content-security-policy');
  const cspMap = parseCSP(csp);
  const hasDirectiveToken = (name, token) => (cspMap.get(name) || []).includes(token);
  const missingCsp = [];
  if (!cspMap.has('default-src')) missingCsp.push('default-src');
  if (!hasDirectiveToken('frame-ancestors', "'none'")) missingCsp.push("frame-ancestors 'none'");
  if (!hasDirectiveToken('object-src', "'none'")) missingCsp.push("object-src 'none'");
  if (!hasDirectiveToken('base-uri', "'self'")) missingCsp.push("base-uri 'self'");
  if (!hasDirectiveToken('form-action', "'self'")) missingCsp.push("form-action 'self'");
  const styleElemTokens = cspMap.get('style-src-elem');
  if (styleElemTokens && styleElemTokens.some((t) => t.toLowerCase() === "'unsafe-inline'")) {
    missingCsp.push("style-src-elem without 'unsafe-inline'");
  }
  const cspOk = Boolean(hdrs) && missingCsp.length === 0;
  checks.push({
    id: 'header-csp',
    passed: cspOk,
    detail: cspOk
      ? `Content-Security-Policy (${hdrSourceLabel}) enforces default-src, frame-ancestors 'none', object-src 'none', base-uri 'self', form-action 'self'`
      : `CSP on ${hdrSourceLabel} missing [${missingCsp.join(', ')}] (got "${csp ? csp.slice(0, 80) : 'absent'}")`,
  });

  // 2d. Strict Frame protection (requires BOTH X-Frame-Options: DENY AND CSP frame-ancestors 'none')
  const xfo = getHeader(hdrs, 'x-frame-options');
  const hasFrameAncestorsNone = hasDirectiveToken('frame-ancestors', "'none'");
  const frameOk = xfo.toUpperCase() === 'DENY' && hasFrameAncestorsNone;
  checks.push({
    id: 'header-frame-protection',
    passed: frameOk,
    detail: frameOk
      ? `Strict frame protection enforced on ${hdrSourceLabel} (X-Frame-Options: DENY + CSP frame-ancestors 'none')`
      : `Expected X-Frame-Options: DENY and CSP frame-ancestors 'none' on ${hdrSourceLabel}, got X-Frame-Options="${xfo || 'absent'}", frame-ancestors='none'=${hasFrameAncestorsNone}`,
  });

  // 2e. Referrer-Policy
  const referrerPolicy = getHeader(hdrs, 'referrer-policy');
  const allowedReferrerPolicies = new Set([
    'no-referrer',
    'same-origin',
    'strict-origin',
    'strict-origin-when-cross-origin',
  ]);
  const rpOk = allowedReferrerPolicies.has(referrerPolicy.toLowerCase());
  checks.push({
    id: 'header-referrer-policy',
    passed: rpOk,
    detail: rpOk
      ? `Referrer-Policy (${hdrSourceLabel}): ${referrerPolicy}`
      : `Missing or weak Referrer-Policy on ${hdrSourceLabel} (got "${referrerPolicy || 'absent'}")`,
  });

  // 2f. Permissions-Policy
  const permissionsPolicy = getHeader(hdrs, 'permissions-policy');
  const ppLower = permissionsPolicy.toLowerCase();
  const ppOk =
    Boolean(permissionsPolicy) &&
    ppLower.includes('geolocation=()') &&
    !/=\s*\*|\(\s*\*\s*\)/.test(ppLower);
  checks.push({
    id: 'header-permissions-policy',
    passed: ppOk,
    detail: ppOk
      ? `Permissions-Policy (${hdrSourceLabel}): ${permissionsPolicy}`
      : `Missing or permissive Permissions-Policy on ${hdrSourceLabel} (got "${permissionsPolicy || 'absent'}")`,
  });

  // 2g. Cross-Origin-Opener-Policy
  const coop = getHeader(hdrs, 'cross-origin-opener-policy');
  const coopLower = coop.toLowerCase();
  const coopOk = coopLower === 'same-origin-allow-popups' || coopLower === 'same-origin';
  checks.push({
    id: 'header-coop',
    passed: coopOk,
    detail: coopOk
      ? `Cross-Origin-Opener-Policy (${hdrSourceLabel}): ${coop}`
      : `Missing or weak Cross-Origin-Opener-Policy on ${hdrSourceLabel} (got "${coop || 'absent'}")`,
  });

  // 2h. Cross-Origin-Resource-Policy
  const corp = getHeader(hdrs, 'cross-origin-resource-policy');
  const corpOk = corp.toLowerCase() === 'same-origin';
  checks.push({
    id: 'header-corp',
    passed: corpOk,
    detail: corpOk
      ? `Cross-Origin-Resource-Policy (${hdrSourceLabel}): ${corp}`
      : `Expected Cross-Origin-Resource-Policy: same-origin on ${hdrSourceLabel}, got "${corp || 'absent'}"`,
  });

  // 3. SPA shell & Service Worker cache-control checks
  checks.push(evaluateNoCacheAsset('spa-root-cache', rootRes, 'text/html', 'GET /'));
  checks.push(evaluateNoCacheAsset('sw-js-cache', swRes, 'javascript', 'GET /sw.js'));

  // 4. Unauthenticated GET /api/items -> 401 fail-closed + Cache-Control: no-store
  if (!itemsRes.ok) {
    checks.push({
      id: 'api-items-unauth-401',
      passed: false,
      detail: `Request failed: ${itemsRes.error}`,
      latencyMs: itemsRes.latencyMs,
    });
  } else {
    const cacheControl = getHeader(itemsRes.headers, 'cache-control').toLowerCase();
    const statusOk = itemsRes.status === 401;
    const cacheOk = cacheControl.includes('no-store');
    const ok = statusOk && cacheOk;
    checks.push({
      id: 'api-items-unauth-401',
      passed: ok,
      status: itemsRes.status,
      detail: ok
        ? 'HTTP 401 fail-closed with Cache-Control: no-store'
        : `Expected HTTP 401 with Cache-Control: no-store, got HTTP ${itemsRes.status} (Cache-Control: "${cacheControl || 'absent'}")`,
      latencyMs: itemsRes.latencyMs,
    });
  }

  const passed = checks.filter((c) => c.passed).length;
  const failed = checks.length - passed;

  return {
    ok: failed === 0,
    baseUrl: normalizedBase,
    livenessPath: cleanLivenessPath,
    checkedAt: new Date().toISOString(),
    timeoutMs,
    summary: {
      total: checks.length,
      passed,
      failed,
    },
    checks,
  };
}

export function formatJSON(report) {
  return JSON.stringify(report, null, 2);
}

export function formatMarkdown(report) {
  const lines = [
    `## ShelfBox Live Smoke Audit (${report.ok ? 'PASS' : 'FAIL'})`,
    '',
    `- **Base URL:** \`${report.baseUrl}\``,
    `- **Checked At:** \`${report.checkedAt}\``,
    `- **Result:** ${report.summary.passed}/${report.summary.total} passed (${report.summary.failed} failed)`,
    '',
    '| Check | Result | Detail |',
    '| :--- | :---: | :--- |',
  ];
  for (const c of report.checks) {
    const badge = c.passed ? 'PASS' : 'FAIL';
    const detail = String(c.detail || '').replace(/\|/g, '\\|');
    lines.push(`| \`${c.id}\` | **${badge}** | ${detail} |`);
  }
  return lines.join('\n');
}

export function formatText(report) {
  const lines = [
    `ShelfBox Live Smoke Audit: ${report.ok ? 'PASS' : 'FAIL'} (${report.summary.passed}/${report.summary.total})`,
    `Target: ${report.baseUrl}`,
  ];
  for (const c of report.checks) {
    lines.push(`  [${c.passed ? 'PASS' : 'FAIL'}] ${c.id}: ${c.detail}`);
  }
  return lines.join('\n');
}

async function main() {
  let opts;
  try {
    opts = parseArgs(process.argv.slice(2));
  } catch (err) {
    console.error(`Error: ${err instanceof Error ? err.message : String(err)}`);
    console.error(
      'Usage: node scripts/audit_live_site.mjs --base-url https://... [--liveness-path /livez] [--json|--markdown] [--timeout-ms 8000]'
    );
    process.exit(2);
  }

  if (opts.help) {
    console.log(
      'Usage: node scripts/audit_live_site.mjs --base-url https://... [--liveness-path /livez] [--json|--markdown] [--timeout-ms 8000]'
    );
    process.exit(0);
  }

  const report = await runAudit({
    baseUrl: opts.baseUrl,
    livenessPath: opts.livenessPath,
    timeoutMs: opts.timeoutMs,
  });

  if (opts.format === 'json') {
    console.log(formatJSON(report));
  } else if (opts.format === 'markdown') {
    console.log(formatMarkdown(report));
  } else {
    console.log(formatText(report));
  }

  process.exit(report.ok ? 0 : 1);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main();
}
