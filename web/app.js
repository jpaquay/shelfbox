import { renderCollection } from './views/collection.js';
import { renderScan } from './views/scan.js';
import { renderSeries } from './views/series.js';
import { renderLocations } from './views/locations.js';
import { renderSettings } from './views/settings.js';
import { openItemModal, openAddItemModal } from './views/item_detail.js';
import { openByokWizard } from './byok_wizard.js';
import { initAuth, getAuthState, renderAuthGate, renderUserChrome } from './auth.js';
import { initVoice, stopVoiceSession, refreshVoiceStatus, refreshVoiceLocale } from './voice.js';
import { initLocale, t } from './i18n.js';

export const BASE_PATH = window.location.pathname.endsWith('/')
  ? window.location.pathname
  : window.location.pathname + '/';

export function url(path) {
  if (!path) return '';
  if (/^https?:\/\//i.test(path)) return path;
  return BASE_PATH + String(path).replace(/^\/+/, '');
}

export function coverImgUrl(item) {
  if (!item || !item.cover_url) return '';
  const base = url(item.cover_url);
  const v = item.updated_at ? String(item.updated_at) : '';
  return v ? `${base}${base.includes('?') ? '&' : '?'}v=${encodeURIComponent(v)}` : base;
}

export function safeHttpUrl(raw) {
  if (!raw || typeof raw !== 'string') return '';
  const trimmed = raw.trim();
  if (!trimmed) return '';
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

export const state = {
  stats: null,
  quota: null,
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

  return new Promise((resolve) => {
    let settled = false;
    const finish = (val) => {
      if (settled) return;
      settled = true;
      try {
        if (modal.open) modal.close();
      } catch {
        // ignore
      }
      resolve(val);
    };

    body.innerHTML = `
      <div class="modal-header">
        <h2 id="confirm-modal-title">${esc(title || t('confirm.defaultTitle'))}</h2>
        <button type="button" class="btn-icon-ghost" id="btn-confirm-close" aria-label="${esc(t('byok.closeAria'))}">✕</button>
      </div>
      <div class="modal-content">
        <p style="margin:0 0 1.15rem;line-height:1.5;">${esc(message || '')}</p>
        <div class="row-actions" style="justify-content:flex-end;">
          <button type="button" class="btn" id="btn-confirm-cancel">${esc(cancelLabel || t('confirm.cancel'))}</button>
          <button type="button" class="btn ${danger ? 'btn-danger' : 'btn-primary'}" id="btn-confirm-ok">${esc(confirmLabel || t('confirm.confirm'))}</button>
        </div>
      </div>
    `;

    const onBackdropClick = (e) => {
      if (e.target === modal) finish(false);
    };
    const onCancel = (e) => {
      e.preventDefault();
      finish(false);
    };
    modal.addEventListener('click', onBackdropClick, { once: true });
    modal.addEventListener('cancel', onCancel, { once: true });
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
  const res = await fetch(url(path), opts);
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let code = '';
    try {
      const data = await res.json();
      if (data && data.error) msg = data.error;
      if (data && data.code) code = String(data.code);
    } catch {
      // ignore non-json error
    }
    if (res.status === 401 && !String(path).startsWith('/api/auth/')) {
      window.dispatchEvent(new CustomEvent('shelfbox:signedout'));
    }
    const err = new Error(msg);
    err.status = res.status;
    err.code = code;
    throw err;
  }
  const ct = res.headers.get('Content-Type') || '';
  if (ct.includes('application/json')) {
    return res.json();
  }
  return res;
}

export function handleAIError(err, onConnected) {
  const code = err?.code || '';
  if (code === 'STARTER_QUOTA_EXCEEDED' || code === 'USER_KEY_INVALID' || code === 'GEMINI_KEY_REQUIRED' || code === 'EMAIL_NOT_VERIFIED') {
    toast(err.message || t('app.connectKeyToast'), true);
    openByokWizard({ reason: code, onConnected });
    return true;
  }
  toast(err?.message || t('app.requestFailed'), true);
  return false;
}

export function toast(msg, isError = false) {
  const region = document.getElementById('toast-region');
  const el = document.createElement('div');
  el.className = 'toast' + (isError ? ' error' : '');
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
  state.stats = stats;
  state.locations = locResp.locations || [];
  state.labels = lblResp.labels || [];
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

export async function resizeImageForUpload(file, maxDim = 2048) {
  return new Promise((resolve, reject) => {
    const img = new Image();
    const objectUrl = URL.createObjectURL(file);
    img.onload = () => {
      URL.revokeObjectURL(objectUrl);
      let { naturalWidth: w, naturalHeight: h } = img;
      if (w > maxDim || h > maxDim) {
        if (w >= h) {
          h = Math.round((h * maxDim) / w);
          w = maxDim;
        } else {
          w = Math.round((w * maxDim) / h);
          h = maxDim;
        }
      }
      const canvas = document.createElement('canvas');
      canvas.width = w;
      canvas.height = h;
      const ctx = canvas.getContext('2d');
      ctx.drawImage(img, 0, 0, w, h);
      canvas.toBlob(
        (blob) => {
          if (!blob) return reject(new Error(t('app.encodeImageError')));
          resolve({ blob, width: w, height: h });
        },
        'image/jpeg',
        0.9,
      );
    };
    img.onerror = () => {
      URL.revokeObjectURL(objectUrl);
      reject(new Error(t('app.decodeImageError')));
    };
    img.src = objectUrl;
  });
}

export async function openItemDetail(itemId) {
  await openItemModal(itemId, () => route());
}

export function openQuickAdd(defaults = {}) {
  openAddItemModal(defaults, () => route());
}

async function route() {
  if (activeRouteController) {
    activeRouteController.abort();
  }
  const controller = new AbortController();
  activeRouteController = controller;
  const { signal } = controller;

  const main = document.getElementById('app-main');
  const auth = getAuthState();
  if (auth.auth_mode === 'firebase' && !auth.authenticated) {
    document.body.classList.add('is-auth-gate');
    renderAuthGate(main, async () => {
      await refreshVoiceStatus();
      await route();
    });
    return;
  }
  document.body.classList.remove('is-auth-gate');

  const hash = (window.location.hash || '#/collection').replace(/^#\/?/, '');
  const parts = hash.split('/');
  const page = parts[0] || 'collection';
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
      await renderScan(main, parts[1] || state.activeScanId, signal);
    } else if (page === 'series') {
      await renderSeries(main, parts[1] || '', { signal });
    } else if (page === 'locations') {
      await renderLocations(main, signal);
    } else if (page === 'settings') {
      await renderSettings(main, signal);
    } else {
      await renderCollection(main, { signal });
    }
  } catch (err) {
    if (isAbortError(err) || signal.aborted) return;
    main.innerHTML = `<div class="panel"><h3>${esc(t('app.errorTitle'))}</h3><p>${esc(err.message)}</p></div>`;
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

  document.getElementById('btn-theme-toggle')?.addEventListener('click', () => setTheme('toggle'));

  window.addEventListener('storage', (e) => {
    if (e.key === 'shelfbox-theme') applyThemeFromStorage();
  });

  if (window.matchMedia) {
    window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change', () => {
      applyThemeFromStorage();
    });
  }
}

function handleVoiceUIAction(action, payload = {}) {
  switch (action) {
    case 'navigate':
      if (payload.hash) {
        navigate(payload.hash);
      } else if (payload.page) {
        navigate('#/' + payload.page);
      }
      break;
    case 'filter_collection':
      state.collectionFilter = {
        ...state.collectionFilter,
        q: payload.q || '',
        location_id: payload.location_id || '',
        label_id: payload.label_id || '',
        item_type: payload.item_type || '',
        reading_status: payload.reading_status || '',
        cover_status: payload.cover_status || '',
        loaned: payload.loaned || '',
        series_id: payload.series_id || '',
        sort: payload.sort || state.collectionFilter.sort,
        offset: 0,
      };
      navigate('#/collection');
      break;
    case 'open_item':
      if (payload.item_id) openItemDetail(payload.item_id);
      break;
    case 'open_quick_add':
      openQuickAdd(payload);
      break;
    case 'set_theme':
      setTheme(payload.theme || 'toggle');
      break;
    case 'refresh':
      route();
      break;
  }
}

function clearOfflineUserCache() {
  try {
    if ('serviceWorker' in navigator && navigator.serviceWorker.controller) {
      navigator.serviceWorker.controller.postMessage({ type: 'CLEAR_USER_CACHE' });
    }
    if ('caches' in window) {
      window.caches.delete('shelfbox-data-v1').catch(() => {});
    }
  } catch {
    // ignore cache clear errors
  }
}

function initOfflineAndPWA() {
  const banner = document.getElementById('offline-banner');
  const syncOnlineState = () => {
    const offline = navigator.onLine === false;
    document.body.classList.toggle('is-offline', offline);
    if (banner) {
      banner.hidden = !offline;
    }
  };
  syncOnlineState();
  window.addEventListener('online', syncOnlineState);
  window.addEventListener('offline', syncOnlineState);

  if ('serviceWorker' in navigator) {
    navigator.serviceWorker.register(url('sw.js'), { scope: BASE_PATH }).catch(() => {});
  }
}

document.addEventListener('DOMContentLoaded', async () => {
  initLocale();
  initTheme();
  initOfflineAndPWA();
  initVoice(handleVoiceUIAction);

  window.addEventListener('shelfbox:localechange', () => {
    applyThemeFromStorage();
    updateNavBadges();
    renderUserChrome();
    refreshVoiceLocale();
    route();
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

  document.getElementById('btn-top-add')?.addEventListener('click', () => openQuickAdd());
  window.addEventListener('hashchange', route);
  window.addEventListener('shelfbox:signedout', () => {
    stopVoiceSession();
    clearOfflineUserCache();
    route();
  });

  await initAuth();
  await refreshVoiceStatus();
  route();
});
