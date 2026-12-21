/* ShelfBox Read-Only Offline Service Worker */
const SHELL_CACHE = 'shelfbox-shell-v1';
const DATA_CACHE = 'shelfbox-data-v1';

const SHELL_ASSETS = [
  './',
  './index.html',
  './styles.css',
  './favicon.svg',
  './manifest.webmanifest',
  './init.js',
  './app.js',
  './auth.js',
  './byok_wizard.js',
  './i18n.js',
  './voice.js',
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
      .then((cache) => cache.addAll(SHELL_ASSETS))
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

self.addEventListener('message', (event) => {
  if (event.data && event.data.type === 'CLEAR_USER_CACHE') {
    event.waitUntil(caches.delete(DATA_CACHE));
  }
});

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

    event.respondWith(
      fetch(request)
        .then((res) => {
          if (res.ok) {
            const copy = res.clone();
            caches.open(DATA_CACHE).then((cache) => cache.put(request, copy)).catch(() => {});
          }
          return res;
        })
        .catch(async () => {
          const cached = await caches.match(request);
          if (cached) return cached;
          return new Response(
            JSON.stringify({ error: 'Offline: read-only cached data unavailable for this request.' }),
            { status: 503, headers: { 'Content-Type': 'application/json; charset=utf-8' } },
          );
        }),
    );
    return;
  }

  // Static app shell: network-first with shell cache fallback for offline reads.
  event.respondWith(
    fetch(request)
      .then((res) => {
        if (res.ok && res.type === 'basic') {
          const copy = res.clone();
          caches.open(SHELL_CACHE).then((cache) => cache.put(request, copy)).catch(() => {});
        }
        return res;
      })
      .catch(async () => {
        const cached = await caches.match(request);
        if (cached) return cached;
        if (request.mode === 'navigate') {
          const fallback = await caches.match('./index.html') || await caches.match('./');
          if (fallback) return fallback;
        }
        return new Response('Offline', { status: 503, statusText: 'Service Unavailable' });
      }),
  );
});
