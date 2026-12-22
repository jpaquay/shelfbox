#!/usr/bin/env node
/**
 * ShelfBox Read-Only Live Smoke Auditor (zero dependencies).
 *
 * Usage:
 *   node scripts/audit_live_site.mjs --base-url https://shelfbox.example.com [--json|--markdown] [--timeout-ms 8000]
 */

import { pathToFileURL } from 'node:url';

const DEFAULT_TIMEOUT_MS = 8000;
const MIN_TIMEOUT_MS = 500;
const MAX_TIMEOUT_MS = 30000;

export function parseArgs(argv) {
  let baseUrl = '';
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
    return { help: true, baseUrl: '', format, timeoutMs };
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
  return { help: false, baseUrl: normalizedBaseUrl, format, timeoutMs };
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

async function boundedGet(url, timeoutMs, fetchImpl) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(new Error(`Timed out after ${timeoutMs}ms`)), timeoutMs);
  const startedAt = Date.now();
  try {
    const res = await fetchImpl(url, {
      method: 'GET',
      redirect: 'manual',
      headers: {
        Accept: 'application/json',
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

export async function runAudit({
  baseUrl,
  timeoutMs = DEFAULT_TIMEOUT_MS,
  fetchImpl = globalThis.fetch,
}) {
  const parsedBase = new URL(baseUrl);
  const normalizedBase = `${parsedBase.origin}${parsedBase.pathname.replace(/\/+$/, '')}`;
  const isHttps = parsedBase.protocol === 'https:';
  const checks = [];

  // 1. GET /healthz
  const healthRes = await boundedGet(`${normalizedBase}/healthz`, timeoutMs, fetchImpl);
  if (!healthRes.ok) {
    checks.push({
      id: 'healthz',
      passed: false,
      detail: `Request failed: ${healthRes.error}`,
      latencyMs: healthRes.latencyMs,
    });
  } else {
    let body = null;
    try {
      body = JSON.parse(healthRes.text);
    } catch {
      body = null;
    }
    const ct = getHeader(healthRes.headers, 'content-type').toLowerCase();
    const ok =
      healthRes.status === 200 &&
      ct.includes('application/json') &&
      body !== null &&
      body.status === 'ok';
    checks.push({
      id: 'healthz',
      passed: ok,
      status: healthRes.status,
      detail: ok
        ? 'HTTP 200 JSON {"status":"ok"}'
        : `Expected HTTP 200 JSON {"status":"ok"}, got HTTP ${healthRes.status} (${ct || 'no content-type'})`,
      latencyMs: healthRes.latencyMs,
    });
  }

  // 2. GET /readyz
  const readyRes = await boundedGet(`${normalizedBase}/readyz`, timeoutMs, fetchImpl);
  if (!readyRes.ok) {
    checks.push({
      id: 'readyz',
      passed: false,
      detail: `Request failed: ${readyRes.error}`,
      latencyMs: readyRes.latencyMs,
    });
  } else {
    let body = null;
    try {
      body = JSON.parse(readyRes.text);
    } catch {
      body = null;
    }
    const ct = getHeader(readyRes.headers, 'content-type').toLowerCase();
    const ok =
      readyRes.status === 200 &&
      ct.includes('application/json') &&
      body !== null &&
      body.status === 'ready';
    checks.push({
      id: 'readyz',
      passed: ok,
      status: readyRes.status,
      detail: ok
        ? 'HTTP 200 JSON {"status":"ready"}'
        : `Expected HTTP 200 JSON {"status":"ready"}, got HTTP ${readyRes.status} (${ct || 'no content-type'})`,
      latencyMs: readyRes.latencyMs,
    });
  }

  // 3. Security headers (evaluated from /healthz response)
  const hdrs = healthRes.ok ? healthRes.headers : null;

  // 3a. HSTS
  const hsts = getHeader(hdrs, 'strict-transport-security');
  const hstsMaxAge = parseHstsMaxAge(hsts);
  if (!hdrs) {
    checks.push({ id: 'header-hsts', passed: false, detail: 'No response headers available from /healthz' });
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
        ? `Strict-Transport-Security: ${hsts}`
        : `Missing or weak Strict-Transport-Security (got "${hsts || 'absent'}")`,
    });
  }

  // 3b. X-Content-Type-Options: nosniff
  const xcto = getHeader(hdrs, 'x-content-type-options');
  const xctoOk = xcto.toLowerCase() === 'nosniff';
  checks.push({
    id: 'header-nosniff',
    passed: xctoOk,
    detail: xctoOk
      ? `X-Content-Type-Options: ${xcto}`
      : `Expected X-Content-Type-Options: nosniff, got "${xcto || 'absent'}"`,
  });

  // 3c. Content-Security-Policy
  const csp = getHeader(hdrs, 'content-security-policy');
  const hasDefaultSrc = /\bdefault-src\b/i.test(csp);
  const hasFrameAncestors = /\bframe-ancestors\s+'none'/i.test(csp) || /\bframe-ancestors\s+'self'/i.test(csp);
  const cspOk = Boolean(csp) && hasDefaultSrc && hasFrameAncestors;
  checks.push({
    id: 'header-csp',
    passed: cspOk,
    detail: cspOk
      ? 'Content-Security-Policy present with default-src and frame-ancestors'
      : `Missing or incomplete Content-Security-Policy (got "${csp ? csp.slice(0, 80) : 'absent'}")`,
  });

  // 3d. Frame protection (X-Frame-Options: DENY or CSP frame-ancestors)
  const xfo = getHeader(hdrs, 'x-frame-options');
  const frameOk = xfo.toUpperCase() === 'DENY' || hasFrameAncestors;
  checks.push({
    id: 'header-frame-protection',
    passed: frameOk,
    detail: frameOk
      ? `Frame protection enforced (X-Frame-Options: ${xfo || 'absent'}, frame-ancestors: ${hasFrameAncestors ? 'yes' : 'no'})`
      : `Expected X-Frame-Options: DENY or CSP frame-ancestors, got X-Frame-Options="${xfo || 'absent'}"`,
  });

  // 3e. Referrer-Policy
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
      ? `Referrer-Policy: ${referrerPolicy}`
      : `Missing or weak Referrer-Policy (got "${referrerPolicy || 'absent'}")`,
  });

  // 4. Unauthenticated GET /api/items -> 401 fail-closed
  const itemsRes = await boundedGet(`${normalizedBase}/api/items`, timeoutMs, fetchImpl);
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
      'Usage: node scripts/audit_live_site.mjs --base-url https://... [--json|--markdown] [--timeout-ms 8000]'
    );
    process.exit(2);
  }

  if (opts.help) {
    console.log(
      'Usage: node scripts/audit_live_site.mjs --base-url https://... [--json|--markdown] [--timeout-ms 8000]'
    );
    process.exit(0);
  }

  const report = await runAudit({
    baseUrl: opts.baseUrl,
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
