import { clearLocalAuthState, initAuth, getAuthState, isDemoMode, renderAuthGate, renderUserChrome, signInWithGoogle } from './auth.js';
import { initLocale, t, tHtml } from './i18n.js';

const rawPath = window.location.pathname || '/';
export const BASE_PATH = rawPath.endsWith('/')
  ? rawPath
  : (rawPath.endsWith('/index.html') ? rawPath.slice(0, -'index.html'.length) : rawPath + '/');

const SAFE_HASH_ROUTE_RE = /^#\/(collection|scan|series|locations|settings)(\/[a-zA-Z0-9_-]+)?$/;

let voiceModulePromise = null;
let demoModulePromise = null;
let itemDetailModulePromise = null;
let byokModulePromise = null;
let importModulePromise = null;

function loadVoiceModule() {
  if (!voiceModulePromise) {
    voiceModulePromise = import('./voice.js').catch((err) => {
      voiceModulePromise = null;
      throw err;
    });
  }
  return voiceModulePromise;
}

function loadDemoModule() {
  if (!demoModulePromise) {
    demoModulePromise = import('./demo_data.js').catch((err) => {
      demoModulePromise = null;
      throw err;
    });
  }
  return demoModulePromise;
}

function loadItemDetailModule() {
  if (!itemDetailModulePromise) {
    itemDetailModulePromise = import('./views/item_detail.js').catch((err) => {
      itemDetailModulePromise = null;
      throw err;
    });
  }
  return itemDetailModulePromise;
}

function loadByokModule() {
  if (!byokModulePromise) {
    byokModulePromise = import('./byok_wizard.js').catch((err) => {
      byokModulePromise = null;
      throw err;
    });
  }
  return byokModulePromise;
}

function loadImportModule() {
  if (!importModulePromise) {
    importModulePromise = import('./import_queue.js').catch((err) => {
      importModulePromise = null;
      throw err;
    });
  }
  return importModulePromise;
}

export function url(path) {
  if (!path) return '';
  const raw = String(path).trim();
  if (/[\x00-\x1f\x7f]/.test(raw)) return '';
  if (/^https?:\/\//i.test(raw)) return safeHttpUrl(raw);
  // Strip ASCII control/whitespace chars before scheme check to block obfuscated schemes (e.g. java\tscript:).
  if (/^[a-z][a-z0-9+.-]*:/i.test(raw.replace(/[\x00-\x20\x7f]/g, ''))) return '';
  return BASE_PATH + raw.replace(/^[/\\]+/, '');
}

export function safeImageUrl(rawUrl) {
  if (!rawUrl) return '';
  const raw = String(rawUrl).trim();
  if (isDemoMode() && /^data:image\/svg\+xml;(?:charset=utf-8|utf8),/i.test(raw)) {
    return raw;
  }
  return /^https?:\/\//i.test(raw) ? safeHttpUrl(raw) : url(raw);
}

export function coverImgUrl(item) {
  if (!item || !item.cover_url) return '';
  const base = safeImageUrl(item.cover_url);
  if (!base) return '';
  if (base.startsWith('data:')) return base;
  // Preserve server-supplied cache-busting version query param (?v=...) if already present.
  if (/[?&]v=/.test(base)) return base;
  const v = item.updated_at ? String(item.updated_at) : '';
  if (!v) return base;
  const hashIdx = base.indexOf('#');
  const main = hashIdx >= 0 ? base.slice(0, hashIdx) : base;
  const frag = hashIdx >= 0 ? base.slice(hashIdx) : '';
  return `${main}${main.includes('?') ? '&' : '?'}v=${encodeURIComponent(v)}${frag}`;
}

export function safeColor(raw, fallback = '#f59e0b') {
  if (typeof raw !== 'string') return fallback;
  const trimmed = raw.trim();
  return /^#[0-9a-fA-F]{3,8}$/.test(trimmed) ? trimmed : fallback;
}

export function applyDynamicVisuals(root = document) {
  if (!root || typeof root.querySelectorAll !== 'function') return;
  root.querySelectorAll('[data-progress-pct]').forEach((el) => {
    const pct = Math.max(0, Math.min(100, Number(el.dataset.progressPct) || 0));
    el.style.width = `${pct}%`;
  });
  root.querySelectorAll('[data-bg-color]').forEach((el) => {
    el.style.backgroundColor = safeColor(el.dataset.bgColor);
  });
  root.querySelectorAll('[data-aspect-w][data-aspect-h]').forEach((el) => {
    const w = Number(el.dataset.aspectW);
    const h = Number(el.dataset.aspectH);
    if (w > 0 && h > 0) {
      el.style.aspectRatio = `${w} / ${h}`;
    }
  });
}

export function prefersReducedMotion() {
  return Boolean(window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches);
}

export function safeHttpUrl(raw) {
  if (!raw || typeof raw !== 'string') return '';
  const trimmed = raw.trim();
  if (!trimmed || /[\x00-\x1f\x7f]/.test(trimmed)) return '';
  try {
    const parsed = new URL(trimmed, window.location.href);
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
      return parsed.toString();
    }
  } catch {
    // invalid URL
  }
  return '';
}

export function trapDialogTab(e, dialog) {
  if (!e || e.key !== 'Tab' || !dialog || !dialog.open) return;
  const focusables = Array.from(dialog.querySelectorAll('a[href], button, input, select, textarea, [tabindex]:not([tabindex="-1"])'))
    .filter((el) => el instanceof HTMLElement && !el.disabled && !el.hidden && el.getClientRects().length > 0);
  if (focusables.length === 0) return;
  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  if (e.shiftKey && (document.activeElement === first || !dialog.contains(document.activeElement))) {
    e.preventDefault();
    last.focus();
  } else if (!e.shiftKey && (document.activeElement === last || !dialog.contains(document.activeElement))) {
    e.preventDefault();
    first.focus();
  }
}

export const state = {
  stats: null,
  quota: null,
  scanConfig: null,
  locations: [],
  labels: [],
  lastItems: [],
  activeRoute: 'collection',
  collectionFilter: {
    q: '',
    location_id: '',
    label_id: '',
    item_type: '',
    reading_status: '',
    cover_status: '',
    loaned: '',
    series_id: '',
    sort: 'updated_desc',
    viewMode: 'grid',
    limit: 120,
    offset: 0,
  },
  activeScanId: '',
};

let activeRouteController = null;
let themeListenersBound = false;

export function isAbortError(err) {
  return Boolean(err && err.name === 'AbortError');
}

export async function withSubmitLock(target, fn) {
  const btn = target && target.tagName === 'FORM'
    ? target.querySelector('button[type="submit"], input[type="submit"]')
    : target;
  if (btn) {
    if (btn.disabled) return;
    btn.disabled = true;
    btn.setAttribute('aria-busy', 'true');
  }
  try {
    return await fn();
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.removeAttribute('aria-busy');
    }
  }
}

export function confirmDialog({ title, message, confirmLabel, cancelLabel, danger = true } = {}) {
  const modal = document.getElementById('confirm-modal');
  const body = document.getElementById('confirm-modal-body');
  if (!modal || !body) {
    return Promise.resolve(window.confirm(message || title || ''));
  }
  const openerEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  return new Promise((resolve) => {
    let settled = false;
    const onBackdropClick = (e) => {
      if (e.target === modal) finish(false);
    };
    const onCancel = (e) => {
      e.preventDefault();
      finish(false);
    };
    const onKeyDown = (e) => trapDialogTab(e, modal);
    const onClose = () => finish(false);
    const finish = (val) => {
      if (settled) return;
      settled = true;
      modal.removeEventListener('click', onBackdropClick);
      modal.removeEventListener('cancel', onCancel);
      modal.removeEventListener('keydown', onKeyDown);
      modal.removeEventListener('close', onClose);
      try {
        if (modal.open) modal.close();
      } catch {
        // ignore
      }
      if (openerEl && openerEl.isConnected) openerEl.focus();
      resolve(val);
    };

    body.innerHTML = `
      <div class="modal-header">
        <h2 id="confirm-modal-title">${esc(title || t('confirm.defaultTitle'))}</h2>
        <button type="button" class="btn-icon-ghost" id="btn-confirm-close" aria-label="${esc(t('byok.closeAria'))}">✕</button>
      </div>
      <div class="modal-content">
        <p class="confirm-msg">${esc(message || '')}</p>
        <div class="row-actions confirm-actions">
          <button type="button" class="btn" id="btn-confirm-cancel">${esc(cancelLabel || t('confirm.cancel'))}</button>
          <button type="button" class="btn ${danger ? 'btn-danger' : 'btn-primary'}" id="btn-confirm-ok">${esc(confirmLabel || t('confirm.confirm'))}</button>
        </div>
      </div>
    `;

    modal.addEventListener('click', onBackdropClick);
    modal.addEventListener('cancel', onCancel);
    modal.addEventListener('keydown', onKeyDown);
    modal.addEventListener('close', onClose);
    body.querySelector('#btn-confirm-close')?.addEventListener('click', () => finish(false), { once: true });
    body.querySelector('#btn-confirm-cancel')?.addEventListener('click', () => finish(false), { once: true });
    body.querySelector('#btn-confirm-ok')?.addEventListener('click', () => finish(true), { once: true });

    if (!modal.open) {
      modal.showModal();
    }
    body.querySelector('#btn-confirm-cancel')?.focus();
  });
}

export async function api(path, opts = {}) {
  if (isDemoMode() && !String(path).startsWith('/api/auth/')) {
    const { handleDemoApi } = await loadDemoModule();
    return handleDemoApi(path, opts);
  }
  const method = String(opts.method || 'GET').toUpperCase();
  if (typeof navigator !== 'undefined' && navigator.onLine === false && method !== 'GET') {
    const offlineErr = new Error(t('app.offlineWriteError'));
    offlineErr.status = 503;
    offlineErr.code = 'OFFLINE';
    throw offlineErr;
  }
  const res = await fetch(url(path), opts);
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let code = '';
    try {
      const data = await res.json();
      if (data && typeof data.error === 'string' && data.error) msg = data.error;
      if (data && data.code) code = String(data.code);
    } catch {
      // ignore non-json error
    }
    if (res.status === 401 && !String(path).startsWith('/api/auth/')) {
      const auth = getAuthState();
      if (auth.auth_mode === 'firebase' && auth.authenticated) {
        clearLocalAuthState();
        window.dispatchEvent(new CustomEvent('shelfbox:signedout'));
      }
    }
    const err = new Error(msg);
    err.status = res.status;
    err.code = code;
    throw err;
  }
  if (res.status === 204) {
    return null;
  }
  const ct = res.headers.get('Content-Type') || '';
  if (ct.includes('application/json')) {
    try {
      return await res.json();
    } catch {
      const err = new Error(t('app.requestFailed'));
      err.status = res.status;
      err.code = 'INVALID_JSON';
      throw err;
    }
  }
  return res;
}

const BYOK_RECOVERY_CODES = new Set([
  'STARTER_QUOTA_EXCEEDED',
  'USER_KEY_INVALID',
  'USER_KEY_UNREADABLE',
  'GEMINI_KEY_REQUIRED',
  'EMAIL_NOT_VERIFIED',
  'SERVER_DAILY_CAP_REACHED',
]);

export async function handleAIError(err, onConnected) {
  const code = String(err?.code || '').trim().toUpperCase();
  if (BYOK_RECOVERY_CODES.has(code)) {
    toast(err.message || t('app.connectKeyToast'), true);
    const { openByokWizard } = await loadByokModule();
    openByokWizard({ reason: code, onConnected });
    return true;
  }
  toast(err?.message || t('app.requestFailed'), true);
  return false;
}

export function toast(msg, isError = false) {
  const region = document.getElementById('toast-region');
  if (!region) return;
  const el = document.createElement('div');
  el.className = 'toast' + (isError ? ' error' : '');
  el.setAttribute('role', isError ? 'alert' : 'status');
  el.setAttribute('aria-live', isError ? 'assertive' : 'polite');
  el.setAttribute('aria-atomic', 'true');
  el.textContent = msg;
  region.appendChild(el);
  setTimeout(() => el.remove(), 3800);
}

export function esc(str) {
  if (str === null || str === undefined) return '';
  return String(str)
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll("'", '&#39;');
}

export async function refreshRefs(opts = {}) {
  const reqOpts = opts.signal ? { signal: opts.signal } : {};
  const [stats, locResp, lblResp] = await Promise.all([
    api('/api/stats', reqOpts),
    api('/api/locations', reqOpts),
    api('/api/labels', reqOpts),
  ]);
  if (opts.signal?.aborted) return;
  state.stats = (stats && typeof stats === 'object' && !(stats instanceof Response)) ? stats : {};
  state.locations = Array.isArray(locResp?.locations) ? locResp.locations : [];
  state.labels = Array.isArray(lblResp?.labels) ? lblResp.labels : [];
  updateNavBadges();
}

function updateNavBadges() {
  const pending = Number(state.stats?.pending_scans || 0) > 0;
  document.querySelectorAll('[data-route="scan"]').forEach((el) => {
    el.classList.toggle('has-pending', pending);
  });
}

export function navigate(hash) {
  if (window.location.hash !== hash) {
    window.location.hash = hash;
  } else {
    route();
  }
}

export async function getScanConfig(opts = {}) {
  if (state.scanConfig) return state.scanConfig;
  const reqOpts = opts.signal ? { signal: opts.signal } : {};
  const settings = await api('/api/settings', reqOpts);
  if (settings?.quota) state.quota = settings.quota;
  if (settings?.scan_config) state.scanConfig = settings.scan_config;
  return state.scanConfig;
}

export async function resizeImageForUpload(file, maxDim = 0) {
  return new Promise((resolve, reject) => {
    const img = new Image();
    const objectUrl = URL.createObjectURL(file);
    img.onload = () => {
      URL.revokeObjectURL(objectUrl);
      let { naturalWidth: w, naturalHeight: h } = img;
      if (maxDim > 0 && (w > maxDim || h > maxDim)) {
        if (w >= h) {
          h = Math.round((h * maxDim) / w);
          w = maxDim;
        } else {
          w = Math.round((w * maxDim) / h);
          h = maxDim;
        }
      }
      if (w <= 0 || h <= 0) {
        return reject(new Error(t('app.encodeImageError')));
      }
      const canvas = document.createElement('canvas');
      canvas.width = w;
      canvas.height = h;
      const ctx = canvas.getContext('2d');
      if (!ctx) {
        return reject(new Error(t('app.encodeImageError')));
      }
      try {
        ctx.drawImage(img, 0, 0, w, h);
        canvas.toBlob(
          (blob) => {
            if (!blob) return reject(new Error(t('app.encodeImageError')));
            resolve({ blob, width: w, height: h });
          },
          'image/jpeg',
          0.9,
        );
      } catch {
        reject(new Error(t('app.encodeImageError')));
      }
    };
    img.onerror = () => {
      URL.revokeObjectURL(objectUrl);
      reject(new Error(t('app.decodeImageError')));
    };
    img.src = objectUrl;
  });
}

export async function openItemDetail(itemId) {
  const { openItemModal } = await loadItemDetailModule();
  await openItemModal(itemId, () => route());
}

export async function openQuickAdd(defaults = {}) {
  const { openAddItemModal } = await loadItemDetailModule();
  openAddItemModal(defaults, () => route());
}

export async function openImportDialog() {
  if (isDemoMode()) {
    toast(t('demo.readOnlyError'), true);
    return;
  }
  const auth = getAuthState();
  const ownerUid = auth.user?.uid || auth.user?.email || '';
  const mod = await loadImportModule();
  await mod.openImportModal({
    apiFn: api,
    t,
    toast,
    ownerUid,
    onImported: () => route(),
    onQueueChange: (count) => syncOfflineQueueBadge(count),
  });
}

let cachedQueuedImportCount = 0;
let authBootComplete = false;
const IMPORT_QUEUE_PENDING_FLAG = 'shelfbox-import-queue-has-pending';
const IMPORT_QUEUE_LS_KEY = 'shelfbox-import-queue-v1';
const IMPORT_QUEUE_IDB_NAME = 'shelfbox-offline-queue';

function hasPendingQueuedImportFlag() {
  try {
    return localStorage.getItem(IMPORT_QUEUE_PENDING_FLAG) === '1'
      || Boolean(localStorage.getItem(IMPORT_QUEUE_LS_KEY));
  } catch {
    return false;
  }
}

export async function clearOfflineImportQueue() {
  cachedQueuedImportCount = 0;
  try {
    localStorage.removeItem(IMPORT_QUEUE_LS_KEY);
    localStorage.removeItem(IMPORT_QUEUE_PENDING_FLAG);
  } catch {
    // ignore
  }
  if (importModulePromise) {
    try {
      const mod = await importModulePromise;
      await mod.clearQueuedBatches();
    } catch {
      // ignore
    }
  } else if (typeof indexedDB !== 'undefined' && typeof indexedDB.deleteDatabase === 'function') {
    await new Promise((resolve) => {
      try {
        const req = indexedDB.deleteDatabase(IMPORT_QUEUE_IDB_NAME);
        req.onsuccess = () => resolve();
        req.onerror = () => resolve();
        req.onblocked = () => resolve();
      } catch {
        resolve();
      }
    });
  }
  syncOfflineQueueBadge(0);
}

function syncOfflineQueueBadge(count) {
  if (typeof count === 'number') {
    cachedQueuedImportCount = count;
  }
  const banner = document.getElementById('offline-banner');
  const offline = typeof navigator !== 'undefined' && navigator.onLine === false;
  if (banner && offline) {
    banner.hidden = false;
    banner.textContent = cachedQueuedImportCount > 0
      ? t('app.offlineBannerQueued', { count: cachedQueuedImportCount })
      : t('app.offlineBanner');
  }
  document.querySelectorAll('[data-import-queue-badge]').forEach((el) => {
    el.hidden = cachedQueuedImportCount <= 0;
    el.textContent = String(cachedQueuedImportCount);
  });
}

async function flushQueuedImportsIfOnline() {
  if (!authBootComplete || isDemoMode()) return;
  if (typeof navigator !== 'undefined' && navigator.onLine === false) return;
  if (!importModulePromise && !hasPendingQueuedImportFlag()) return;
  try {
    const auth = getAuthState();
    const expectedOwnerUid = auth.user?.uid || auth.user?.email || '';
    const mod = await loadImportModule();
    const pending = await mod.listQueuedBatches(expectedOwnerUid || undefined);
    syncOfflineQueueBadge(pending.length);
    if (pending.length === 0) return;
    const out = await mod.flushImportQueue({
      apiFn: api,
      expectedOwnerUid,
      onBatchResult: () => {},
    });
    syncOfflineQueueBadge(out.remaining);
    if (out.flushed > 0) {
      toast(t('import.syncCompleteToast', { flushed: out.flushed, remaining: out.remaining }));
      route();
    }
  } catch {
    // keep queued entries intact on transient error
  }
}

async function route() {
  if (activeRouteController) {
    activeRouteController.abort();
  }
  const controller = new AbortController();
  activeRouteController = controller;
  const { signal } = controller;

  const main = document.getElementById('app-main');
  if (!main) return;
  const hash = (window.location.hash || '#/collection').replace(/^#\/?/, '');
  const parts = hash.split('/');
  const page = parts[0] || 'collection';

  const auth = getAuthState();
  const demoActive = isDemoMode();
  syncDemoBanner(demoActive);
  if (auth.auth_mode === 'firebase' && !auth.authenticated && page === 'signin') {
    document.body.classList.add('is-auth-gate');
    renderAuthGate(main, async () => {
      await ensureVoiceInitialized();
      window.location.hash = '#/collection';
      await route();
    });
    return;
  }
  document.body.classList.remove('is-auth-gate');

  state.activeRoute = page;

  if (page === 'scan' && parts[1]) {
    state.activeScanId = parts[1];
  }

  document.querySelectorAll('[data-route]').forEach((el) => {
    const isCurrent = el.dataset.route === page;
    el.classList.toggle('active', isCurrent);
    if (isCurrent) {
      el.setAttribute('aria-current', 'page');
    } else {
      el.removeAttribute('aria-current');
    }
  });

  try {
    await refreshRefs({ signal });
    if (signal.aborted) return;
    if (page === 'scan') {
      const { renderScan } = await import('./views/scan.js');
      if (signal.aborted) return;
      await renderScan(main, parts[1] || state.activeScanId, signal);
    } else if (page === 'series') {
      const { renderSeries } = await import('./views/series.js');
      if (signal.aborted) return;
      await renderSeries(main, parts[1] || '', { signal });
    } else if (page === 'locations') {
      const { renderLocations } = await import('./views/locations.js');
      if (signal.aborted) return;
      await renderLocations(main, signal);
    } else if (page === 'settings') {
      const { renderSettings } = await import('./views/settings.js');
      if (signal.aborted) return;
      await renderSettings(main, signal);
      syncOfflineQueueBadge();
    } else {
      const { renderCollection } = await import('./views/collection.js');
      if (signal.aborted) return;
      await renderCollection(main, { signal });
    }
  } catch (err) {
    if (isAbortError(err) || signal.aborted) return;
    main.innerHTML = `
      <div class="panel error-recovery-panel" role="alert">
        <h1 class="error-title">${esc(t('app.errorTitle'))}</h1>
        <p>${esc(err.message)}</p>
        <div class="row-actions">
          <button type="button" class="btn btn-primary btn-sm" id="btn-route-retry">${esc(t('app.retryBtn'))}</button>
          ${page !== 'collection' ? `<a href="#/collection" class="btn btn-sm">${esc(t('app.backToCollection'))}</a>` : ''}
        </div>
      </div>
    `;
    document.getElementById('btn-route-retry')?.addEventListener('click', () => route());
  }
}

function getSystemPrefersDark() {
  return Boolean(window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches);
}

export function getThemePreference() {
  try {
    const saved = localStorage.getItem('shelfbox-theme');
    if (saved === 'light' || saved === 'dark') return saved;
  } catch {
    // ignore
  }
  return 'system';
}

export function getThemeBadgeText() {
  const pref = getThemePreference();
  const hasExplicit = pref === 'light' || pref === 'dark';
  const resolvedDark = hasExplicit ? pref === 'dark' : getSystemPrefersDark();
  return hasExplicit
    ? (resolvedDark ? t('theme.dark') : t('theme.light'))
    : (resolvedDark ? t('theme.systemDark') : t('theme.systemLight'));
}

function applyThemeFromStorage() {
  const pref = getThemePreference();
  const hasExplicit = pref === 'light' || pref === 'dark';
  const resolvedDark = hasExplicit ? pref === 'dark' : getSystemPrefersDark();

  document.documentElement.setAttribute('data-theme', resolvedDark ? 'dark' : 'light');
  const metaCS = document.querySelector('meta[name="color-scheme"]');
  if (metaCS) metaCS.content = hasExplicit ? pref : 'light dark';

  const metaTC = document.querySelector('meta[name="theme-color"]');
  if (metaTC) metaTC.setAttribute('content', resolvedDark ? '#0f1115' : '#f7f6f2');

  const topBtn = document.getElementById('btn-theme-toggle');
  if (topBtn) {
    const nextAction = resolvedDark ? t('theme.switchToLight') : t('theme.switchToDark');
    topBtn.setAttribute('aria-label', nextAction);
    topBtn.setAttribute('title', nextAction);
  }

  const lbl = document.getElementById('popover-theme-label');
  if (lbl) lbl.textContent = getThemeBadgeText();

  const sel = document.getElementById('ui-theme-select');
  if (sel) sel.value = pref;
}

export function setTheme(mode = 'toggle') {
  const sysDark = getSystemPrefersDark();
  const currentlyDark = document.documentElement.getAttribute('data-theme') === 'dark';
  let target = mode;
  if (mode === 'toggle') {
    target = currentlyDark ? 'light' : 'dark';
  }
  try {
    if (target === 'system') {
      localStorage.removeItem('shelfbox-theme');
    } else if (target === 'light' || target === 'dark') {
      const targetIsDark = target === 'dark';
      if (mode === 'toggle' && targetIsDark === sysDark) {
        localStorage.removeItem('shelfbox-theme');
      } else {
        localStorage.setItem('shelfbox-theme', target);
      }
    }
  } catch {
    // ignore storage errors
  }
  applyThemeFromStorage();
}

function initTheme() {
  applyThemeFromStorage();

  const themeBtn = document.getElementById('btn-theme-toggle');
  if (themeBtn && !themeBtn.dataset.themeBound) {
    themeBtn.dataset.themeBound = '1';
    themeBtn.addEventListener('click', () => setTheme('toggle'));
  }

  if (!themeListenersBound) {
    themeListenersBound = true;
    window.addEventListener('storage', (e) => {
      if (e.key === 'shelfbox-theme') applyThemeFromStorage();
    });

    if (window.matchMedia) {
      window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => {
        applyThemeFromStorage();
      });
    }
  }
}

function handleVoiceUIAction(action, payload = {}) {
  const data = (payload && typeof payload === 'object') ? payload : {};
  switch (action) {
    case 'navigate': {
      const rawHash = typeof data.hash === 'string' ? data.hash.trim() : '';
      if (SAFE_HASH_ROUTE_RE.test(rawHash)) {
        navigate(rawHash);
      } else if (data.page && /^(collection|scan|series|locations|settings)$/i.test(String(data.page))) {
        navigate('#/' + String(data.page).toLowerCase());
      }
      break;
    }
    case 'filter_collection': {
      const asStr = (v) => (typeof v === 'string' ? v : '');
      state.collectionFilter = {
        ...state.collectionFilter,
        q: asStr(data.q),
        location_id: asStr(data.location_id),
        label_id: asStr(data.label_id),
        item_type: asStr(data.item_type),
        reading_status: asStr(data.reading_status),
        cover_status: asStr(data.cover_status),
        loaned: asStr(data.loaned),
        series_id: asStr(data.series_id),
        sort: asStr(data.sort) || state.collectionFilter.sort,
        offset: 0,
      };
      navigate('#/collection');
      break;
    }
    case 'open_item':
      if (typeof data.item_id === 'string' && data.item_id.trim()) openItemDetail(data.item_id.trim());
      break;
    case 'open_quick_add':
      openQuickAdd(data);
      break;
    case 'set_theme': {
      const theme = data.theme === 'light' || data.theme === 'dark' || data.theme === 'system' ? data.theme : 'toggle';
      setTheme(theme);
      break;
    }
    case 'refresh':
      route();
      break;
  }
}

export function resetUserState() {
  if (activeRouteController) {
    activeRouteController.abort();
    activeRouteController = null;
  }
  state.stats = null;
  state.quota = null;
  state.locations = [];
  state.labels = [];
  state.lastItems = [];
  state.activeScanId = '';
  state.collectionFilter.q = '';
  state.collectionFilter.location_id = '';
  state.collectionFilter.label_id = '';
  state.collectionFilter.item_type = '';
  state.collectionFilter.reading_status = '';
  state.collectionFilter.cover_status = '';
  state.collectionFilter.loaned = '';
  state.collectionFilter.series_id = '';
  state.collectionFilter.offset = 0;
  document.querySelectorAll('dialog[open]').forEach((dlg) => {
    try { dlg.close(); } catch {}
  });
}

function sendSwClearMessage(swTarget) {
  if (!swTarget) return Promise.resolve();
  return new Promise((resolve) => {
    let settled = false;
    const done = () => {
      if (settled) return;
      settled = true;
      resolve();
    };
    const timer = setTimeout(done, 400);
    try {
      if (typeof MessageChannel !== 'undefined') {
        const ch = new MessageChannel();
        ch.port1.onmessage = () => {
          clearTimeout(timer);
          done();
        };
        swTarget.postMessage({ type: 'CLEAR_USER_CACHE' }, [ch.port2]);
      } else {
        swTarget.postMessage({ type: 'CLEAR_USER_CACHE' });
        clearTimeout(timer);
        done();
      }
    } catch {
      clearTimeout(timer);
      done();
    }
  });
}

export async function clearOfflineUserCache() {
  const tasks = [];
  try {
    if ('serviceWorker' in navigator) {
      if (navigator.serviceWorker.controller) {
        tasks.push(sendSwClearMessage(navigator.serviceWorker.controller));
      }
      tasks.push(
        new Promise((resolve) => {
          let settled = false;
          const finish = () => {
            if (settled) return;
            settled = true;
            clearTimeout(timer);
            resolve();
          };
          const timer = setTimeout(finish, 400);
          Promise.resolve(navigator.serviceWorker.ready)
            .then((reg) => sendSwClearMessage(reg?.active))
            .catch(() => {})
            .finally(finish);
        }),
      );
    }
    if ('caches' in window) {
      tasks.push(
        window.caches.keys()
          .then((keys) => Promise.all(
            keys
              .filter((k) => k.startsWith('shelfbox-data-'))
              .map((k) => window.caches.delete(k)),
          ))
          .catch(() => {}),
      );
    }
    await Promise.all(tasks);
  } catch {
    // ignore cache clear errors
  }
}

function syncDemoBanner(active) {
  const banner = document.getElementById('demo-banner');
  const textEl = document.getElementById('demo-banner-text');
  const btn = document.getElementById('btn-demo-signin');
  document.body.classList.toggle('is-demo-mode', Boolean(active));
  if (!banner) return;
  banner.hidden = !active;
  if (active) {
    if (textEl) textEl.innerHTML = tHtml('demo.bannerHtml');
    if (btn) btn.textContent = t('demo.signInCta');
  }
}

function initOfflineAndPWA() {
  const banner = document.getElementById('offline-banner');
  const syncOnlineState = () => {
    const offline = navigator.onLine === false;
    document.body.classList.toggle('is-offline', offline);
    if (banner) {
      banner.hidden = !offline;
      banner.textContent = offline
        ? (cachedQueuedImportCount > 0
          ? t('app.offlineBannerQueued', { count: cachedQueuedImportCount })
          : t('app.offlineBanner'))
        : '';
    }
    if (!offline && authBootComplete) {
      flushQueuedImportsIfOnline().catch(() => {});
    }
  };
  syncOnlineState();
  window.addEventListener('online', syncOnlineState);
  window.addEventListener('offline', syncOnlineState);

  if ('serviceWorker' in navigator) {
    navigator.serviceWorker.register(url('sw.js'), { scope: BASE_PATH }).catch(() => {});
  }
}

function initGlobalShortcuts() {
  document.addEventListener('keydown', (e) => {
    const hasOpenDialog = Boolean(document.querySelector('dialog[open]'));
    if (hasOpenDialog) return;

    const target = e.target;
    const tag = (target && target.tagName) || '';
    const inField = tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || Boolean(target && target.isContentEditable);

    const isCmdK = (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k';
    const isSlash = e.key === '/' && !inField && !e.ctrlKey && !e.metaKey && !e.altKey;
    if (isCmdK || isSlash) {
      const searchEl = document.getElementById('col-search') || document.getElementById('series-search');
      if (searchEl) {
        e.preventDefault();
        searchEl.focus();
        searchEl.select?.();
      }
      return;
    }

    if (e.key === 'Escape') {
      const dock = document.getElementById('voice-dock');
      if (dock && !dock.hidden) {
        e.preventDefault();
        dock.hidden = true;
        const trigger = document.getElementById('btn-voice-toggle');
        trigger?.setAttribute('aria-expanded', 'false');
        trigger?.focus();
      }
    }
  });
}

function initPrivacyDialog() {
  const openBtn = document.getElementById('privacy-open-btn');
  const dialog = document.getElementById('privacy-dialog');
  const cookiesBtn = document.getElementById('privacy-cookies-btn');
  if (!openBtn || !dialog || typeof dialog.showModal !== 'function') return;

  let lastTrigger = null;
  openBtn.addEventListener('click', () => {
    lastTrigger = document.activeElement;
    dialog.showModal();
  });

  if (!('closedBy' in HTMLDialogElement.prototype)) {
    dialog.addEventListener('click', (e) => {
      if (e.target === dialog) dialog.close();
    });
  }

  dialog.addEventListener('keydown', (e) => trapDialogTab(e, dialog));

  dialog.addEventListener('close', () => {
    if (lastTrigger && typeof lastTrigger.focus === 'function') {
      lastTrigger.focus();
    }
    lastTrigger = null;
  });

  cookiesBtn?.addEventListener('click', () => {
    dialog.close();
    document.querySelector('[data-nd-consent]')?.click();
  });
}

let voiceInitialized = false;
let voiceInitPromise = null;
async function ensureVoiceInitialized() {
  const auth = getAuthState();
  if (auth.auth_mode === 'firebase' && !auth.authenticated) return null;
  if (voiceInitPromise) return voiceInitPromise;
  voiceInitPromise = (async () => {
    const mod = await loadVoiceModule();
    if (!voiceInitialized) {
      voiceInitialized = true;
      mod.initVoice(handleVoiceUIAction);
    }
    await mod.refreshVoiceStatus();
    return mod;
  })().catch((err) => {
    voiceInitPromise = null;
    throw err;
  });
  return voiceInitPromise;
}

document.addEventListener('DOMContentLoaded', async () => {
  if (window.__shelfboxBooted) return;
  window.__shelfboxBooted = true;

  await initLocale();
  initTheme();
  initPrivacyDialog();
  initOfflineAndPWA();
  initGlobalShortcuts();

  window.addEventListener('shelfbox:localechange', () => {
    applyThemeFromStorage();
    updateNavBadges();
    renderUserChrome();
    syncDemoBanner(isDemoMode());
    if (voiceModulePromise) {
      loadVoiceModule().then((m) => m.refreshVoiceLocale()).catch(() => {});
    }
    const banner = document.getElementById('offline-banner');
    if (banner && !banner.hidden) {
      syncOfflineQueueBadge();
    }
    route();
  });

  document.getElementById('btn-demo-signin')?.addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    try {
      await signInWithGoogle();
      if (getAuthState().authenticated) {
        await ensureVoiceInitialized();
        await route();
      }
    } catch (err) {
      toast(err.message || t('auth.signInFailed'), true);
    } finally {
      btn.disabled = false;
    }
  });

  window.addEventListener('shelfbox:signedin', async () => {
    await ensureVoiceInitialized();
    await route();
  });

  document.getElementById('btn-voice-toggle')?.addEventListener('click', async () => {
    if (voiceInitialized) return;
    const mod = await ensureVoiceInitialized();
    if (mod) mod.toggleVoiceDock(true);
  });

  document.querySelectorAll('[data-route="scan"]').forEach((link) => {
    link.addEventListener('click', (e) => {
      if (state.activeRoute === 'scan' && state.activeScanId) {
        e.preventDefault();
        state.activeScanId = '';
        navigate('#/scan');
      }
    });
  });

  document.getElementById('btn-top-add')?.addEventListener('click', () => {
    if (isDemoMode()) {
      toast(t('demo.readOnlyError'), true);
      return;
    }
    openQuickAdd();
  });
  window.addEventListener('hashchange', route);
  let signOutInFlight = false;
  window.addEventListener('shelfbox:signedout', async () => {
    if (signOutInFlight) return;
    signOutInFlight = true;
    try {
      clearLocalAuthState();
      if (voiceModulePromise) {
        loadVoiceModule().then((m) => {
          m.stopVoiceSession();
          m.resetVoiceState?.();
        }).catch(() => {});
      }
      resetUserState();
      await clearOfflineUserCache();
      await clearOfflineImportQueue();
      route();
    } finally {
      signOutInFlight = false;
    }
  });

  await initAuth();
  authBootComplete = true;
  if (!isDemoMode()) {
    ensureVoiceInitialized().catch(() => {});
    flushQueuedImportsIfOnline().catch(() => {});
  }
  route();
});
