/* ShelfBox Read-Only Offline Service Worker */
const SHELL_CACHE = 'shelfbox-shell-v10';
const DATA_CACHE_PREFIX = 'shelfbox-data-';
const DATA_CACHE = `${DATA_CACHE_PREFIX}v3`;
const SHELL_FETCH_TIMEOUT_MS = 2800;

let dataCacheGeneration = 0;

const SHELL_ASSETS = [
  './',
  './index.html',
  './styles.css',
  './favicon.svg',
  './manifest.webmanifest',
  './init.js',
  './nd-analytics.js',
  './app.js',
  './auth.js',
  './demo_data.js',
  './byok_wizard.js',
  './i18n.js',
  './voice.js',
  './voice-worklet.js',
  './locales/en.js',
  './locales/fr.js',
  './views/collection.js',
  './views/item_detail.js',
  './views/locations.js',
  './views/scan.js',
  './views/series.js',
  './views/settings.js',
];

const READONLY_API_PATTERNS = [
  /^\/api\/items(?:\/[^/]+(?:\/cover)?)?$/,
  /^\/api\/series(?:\/[^/]+)?$/,
  /^\/api\/locations$/,
  /^\/api\/labels$/,
  /^\/api\/stats$/,
];

const MAX_DECODE_PASSES = 5;

function hasTraversalOrUnsafeChars(pathStr) {
  if (!pathStr || typeof pathStr !== 'string' || !pathStr.startsWith('/')) return true;
  if (/[\x00-\x1f\x7f\\?#;]/.test(pathStr)) return true;
  if (pathStr.includes('//')) return true;
  const parts = pathStr.split('/');
  for (let i = 0; i < parts.length; i += 1) {
    if (parts[i] === '.' || parts[i] === '..') return true;
  }
  return false;
}

function inspectRequestPath(rawPathname) {
  const raw = typeof rawPathname === 'string' ? rawPathname : '';
  const rawLower = raw.toLowerCase();
  const rawSlashCount = (raw.match(/\//g) || []).length;
  let isApi = rawLower.includes('/api/') || rawLower.endsWith('/api');
  let isWs = rawLower.includes('/ws/') || rawLower.endsWith('/ws');
  let unsafe = hasTraversalOrUnsafeChars(raw);

  let decoded = raw;
  let settled = false;
  for (let i = 0; i < MAX_DECODE_PASSES; i += 1) {
    let next;
    try {
      next = decodeURIComponent(decoded);
    } catch {
      return { decoded, isApi: true, isWs: false, unsafe: true };
    }
    const nextLower = next.toLowerCase();
    if (nextLower.includes('/api/') || nextLower.endsWith('/api')) {
      isApi = true;
    }
    if (nextLower.includes('/ws/') || nextLower.endsWith('/ws')) {
      isWs = true;
    }
    if (next === decoded) {
      settled = true;
      break;
    }
    decoded = next;
  }

  if (!settled) {
    unsafe = true;
  }
  const decodedSlashCount = (decoded.match(/\//g) || []).length;
  if (decodedSlashCount !== rawSlashCount || hasTraversalOrUnsafeChars(decoded)) {
    unsafe = true;
  }
  return { decoded, isApi, isWs, unsafe };
}

function isReadOnlyLibraryApi(pathname) {
  const info = inspectRequestPath(pathname);
  if (info.unsafe || !info.isApi) return false;
  const apiIdx = info.decoded.toLowerCase().indexOf('/api/');
  if (apiIdx < 0) return false;
  const apiPath = info.decoded.slice(apiIdx);
  return READONLY_API_PATTERNS.some((re) => re.test(apiPath));
}

self.addEventListener('install', (event) => {
  event.waitUntil(
    caches.open(SHELL_CACHE)
      .then((cache) => cache.addAll(SHELL_ASSETS.map((asset) => new Request(asset, { cache: 'reload' }))))
      .then(() => self.skipWaiting()),
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys()
      .then((keys) => Promise.all(
        keys
          .filter((k) => k !== SHELL_CACHE && k !== DATA_CACHE)
          .map((k) => caches.delete(k)),
      ))
      .then(() => self.clients.claim()),
  );
});

function clearAllDataCaches() {
  dataCacheGeneration += 1;
  return caches.keys().then((keys) => Promise.all(
    keys
      .filter((k) => k.startsWith(DATA_CACHE_PREFIX))
      .map((k) => caches.delete(k)),
  ));
}

self.addEventListener('message', (event) => {
  if (event.data && event.data.type === 'CLEAR_USER_CACHE') {
    const reply = (payload) => {
      if (event.ports && event.ports[0]) {
        try {
          event.ports[0].postMessage(payload);
        } catch {
          // ignore closed port
        }
      }
    };
    const p = clearAllDataCaches().then(
      () => reply({ ok: true }),
      () => reply({ ok: false }),
    );
    event.waitUntil(p);
  }
});

function fetchWithTimeout(request, timeoutMs) {
  if (typeof AbortController === 'undefined') {
    return fetch(request);
  }
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  return fetch(request, { signal: controller.signal }).finally(() => clearTimeout(timer));
}

self.addEventListener('fetch', (event) => {
  const { request } = event;
  // Read-only offline PWA: never intercept or cache non-GET requests.
  if (request.method !== 'GET') return;

  let reqUrl;
  try {
    reqUrl = new URL(request.url);
  } catch {
    return;
  }
  if (reqUrl.origin !== self.location.origin) return;

  const hasAuthHeader = Boolean(request.headers && request.headers.get('Authorization'));
  const pathInfo = inspectRequestPath(reqUrl.pathname);

  // Never intercept or cache WebSocket endpoints in shell or data caches.
  if (pathInfo.isWs) return;

  // Never cache auth, sensitive endpoints, or multi-encoded /api/ paths in shell or data caches.
  if (pathInfo.isApi) {
    if (pathInfo.unsafe || hasAuthHeader || !isReadOnlyLibraryApi(pathInfo.decoded)) return;

    const reqGen = dataCacheGeneration;
    const waitUntil = (p) => {
      if (typeof event.waitUntil === 'function') {
        event.waitUntil(p.catch(() => {}));
      }
    };
    event.respondWith(
      fetch(request)
        .then((res) => {
          if (res.status === 401 || res.status === 403) {
            waitUntil(clearAllDataCaches());
            return res;
          }
          const contentType = res.headers && typeof res.headers.get === 'function'
            ? String(res.headers.get('Content-Type') || '').toLowerCase()
            : '';
          const contentDisp = res.headers && typeof res.headers.get === 'function'
            ? String(res.headers.get('Content-Disposition') || '').toLowerCase()
            : '';
          const isUnsafeApiType = contentType.includes('text/html')
            || contentType.includes('application/xhtml+xml')
            || contentType.includes('image/svg')
            || contentType.includes('text/xml')
            || contentType.includes('application/xml')
            || contentType.includes('+xml')
            || contentType.includes('text/xsl')
            || contentType.includes('text/css')
            || contentType.includes('text/csv')
            || contentType.includes('multipart/')
            || contentType.includes('javascript')
            || contentType.includes('ecmascript')
            || contentType.includes('vbscript')
            || contentDisp.includes('attachment');
          if (res.ok && res.status === 200 && !res.redirected && res.type === 'basic' && !isUnsafeApiType && reqGen === dataCacheGeneration) {
            const copy = res.clone();
            const writePromise = caches.open(DATA_CACHE)
              .then((cache) => {
                if (reqGen === dataCacheGeneration) {
                  return cache.put(request, copy);
                }
              })
              .catch(() => {});
            waitUntil(writePromise);
          }
          return res;
        })
        .catch(async () => {
          if (reqGen === dataCacheGeneration) {
            const dataCache = await caches.open(DATA_CACHE);
            if (reqGen !== dataCacheGeneration) {
              return new Response(
                JSON.stringify({ error: 'Offline: read-only cached data unavailable for this request.' }),
                { status: 503, headers: { 'Content-Type': 'application/json; charset=utf-8' } },
              );
            }
            const cached = await dataCache.match(request);
            if (cached && reqGen === dataCacheGeneration) return cached;
          }
          return new Response(
            JSON.stringify({ error: 'Offline: read-only cached data unavailable for this request.' }),
            { status: 503, headers: { 'Content-Type': 'application/json; charset=utf-8' } },
          );
        }),
    );
    return;
  }

  // Static app shell: network-first with bounded timeout and shell cache fallback for offline reads.
  const waitUntilShell = (p) => {
    if (typeof event.waitUntil === 'function') {
      event.waitUntil(p.catch(() => {}));
    }
  };
  event.respondWith(
    fetchWithTimeout(request, SHELL_FETCH_TIMEOUT_MS)
      .then((res) => {
        const shellDisp = res.headers && typeof res.headers.get === 'function'
          ? String(res.headers.get('Content-Disposition') || '').toLowerCase()
          : '';
        const shellCC = res.headers && typeof res.headers.get === 'function'
          ? String(res.headers.get('Cache-Control') || '').toLowerCase()
          : '';
        const isUncacheableShell = shellCC.includes('no-store') || shellCC.includes('private');
        if (!pathInfo.unsafe && !hasAuthHeader && !shellDisp.includes('attachment') && !isUncacheableShell && res.ok && res.status === 200 && !res.redirected && res.type === 'basic') {
          const copy = res.clone();
          waitUntilShell(caches.open(SHELL_CACHE).then((cache) => cache.put(request, copy)));
        }
        return res;
      })
      .catch(async () => {
        const shellCache = await caches.open(SHELL_CACHE);
        const cached = (await shellCache.match(request))
          || (await shellCache.match(request, { ignoreSearch: true }));
        if (cached) return cached;
        if (request.mode === 'navigate') {
          const fallback = (await shellCache.match('./index.html'))
            || (await shellCache.match('./'))
            || (await shellCache.match('./index.html', { ignoreSearch: true }));
          if (fallback) return fallback;
        }
        return new Response('Offline', { status: 503, statusText: 'Service Unavailable' });
      }),
  );
});
