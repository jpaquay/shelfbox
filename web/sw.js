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

function isReadOnlyLibraryApi(pathname) {
  const apiIdx = pathname.indexOf('/api/');
  if (apiIdx < 0) return false;
  const apiPath = pathname.slice(apiIdx);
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
    const p = clearAllDataCaches().then(() => {
      if (event.ports && event.ports[0]) {
        event.ports[0].postMessage({ ok: true });
      }
    });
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

  const reqUrl = new URL(request.url);
  if (reqUrl.origin !== self.location.origin) return;

  const pathname = reqUrl.pathname;

  // Never cache auth, settings, scans, voice, exports, or backups.
  if (pathname.includes('/api/')) {
    if (!isReadOnlyLibraryApi(pathname)) return;

    const reqGen = dataCacheGeneration;
    event.respondWith(
      fetch(request)
        .then((res) => {
          if (res.status === 401 || res.status === 403) {
            clearAllDataCaches().catch(() => {});
            return res;
          }
          if (res.ok && reqGen === dataCacheGeneration) {
            const copy = res.clone();
            caches.open(DATA_CACHE)
              .then((cache) => {
                if (reqGen === dataCacheGeneration) {
                  return cache.put(request, copy);
                }
              })
              .catch(() => {});
          }
          return res;
        })
        .catch(async () => {
          if (reqGen === dataCacheGeneration) {
            const cached = await caches.match(request);
            if (cached) return cached;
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
  event.respondWith(
    fetchWithTimeout(request, SHELL_FETCH_TIMEOUT_MS)
      .then((res) => {
        if (res.ok && res.type === 'basic') {
          const copy = res.clone();
          caches.open(SHELL_CACHE).then((cache) => cache.put(request, copy)).catch(() => {});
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
