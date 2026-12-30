export const STORAGE_LOCALE = 'shelfbox-locale';
export const SUPPORTED_LOCALES = ['en', 'fr'];

const DICTIONARIES = {};
const LOADING_LOCALES = new Map();

let currentLocale = detectInitialLocale();
let storageListenerBound = false;

function normalizeLocale(raw) {
  if (!raw || typeof raw !== 'string') return '';
  const code = raw.trim().toLowerCase().split(/[-_]/)[0];
  return SUPPORTED_LOCALES.includes(code) ? code : '';
}

export function detectInitialLocale() {
  try {
    const saved = normalizeLocale(localStorage.getItem(STORAGE_LOCALE));
    if (saved) return saved;
  } catch {
    // ignore storage errors
  }

  try {
    const langs = Array.isArray(navigator.languages) && navigator.languages.length
      ? navigator.languages
      : [navigator.language];
    for (const lang of langs) {
      const code = normalizeLocale(lang);
      if (code) return code;
    }
  } catch {
    // ignore navigator errors
  }
  return 'en';
}

async function ensureLocaleLoaded(loc) {
  const code = normalizeLocale(loc) || 'en';
  if (DICTIONARIES[code]) return DICTIONARIES[code];
  if (LOADING_LOCALES.has(code)) return LOADING_LOCALES.get(code);

  const p = (code === 'fr' ? import('./locales/fr.js') : import('./locales/en.js'))
    .then((mod) => {
      DICTIONARIES[code] = mod.default || {};
      return DICTIONARIES[code];
    })
    .finally(() => {
      LOADING_LOCALES.delete(code);
    });
  LOADING_LOCALES.set(code, p);
  return p;
}

export function getLocale() {
  return currentLocale;
}

export function t(key, vars = {}, { escapeHtmlVars = false } = {}) {
  if (typeof key !== 'string' || !key) return '';
  const dict = DICTIONARIES[currentLocale] || DICTIONARIES.en || {};
  const fallbackDict = DICTIONARIES.en || {};
  let str = Object.prototype.hasOwnProperty.call(dict, key)
    ? dict[key]
    : (Object.prototype.hasOwnProperty.call(fallbackDict, key) ? fallbackDict[key] : key);

  if (vars && typeof vars === 'object') {
    for (const [k, v] of Object.entries(vars)) {
      let val = v === null || v === undefined ? '' : String(v);
      if (escapeHtmlVars) {
        val = val
          .replaceAll('&', '&amp;')
          .replaceAll('<', '&lt;')
          .replaceAll('>', '&gt;')
          .replaceAll('"', '&quot;')
          .replaceAll("'", '&#39;');
      }
      str = str.replaceAll(`{${k}}`, val);
    }
  }
  return str;
}

export function tHtml(key, vars = {}) {
  return t(key, vars, { escapeHtmlVars: true });
}

export function applyStaticTranslations(root = document) {
  if (!root || typeof root.querySelectorAll !== 'function') return;

  root.querySelectorAll('[data-i18n]').forEach((el) => {
    el.textContent = t(el.dataset.i18n);
  });

  root.querySelectorAll('[data-i18n-html]').forEach((el) => {
    const key = el.dataset.i18nHtml;
    if (key && key.endsWith('Html')) {
      el.innerHTML = t(key);
    }
  });

  root.querySelectorAll('[data-i18n-placeholder]').forEach((el) => {
    el.setAttribute('placeholder', t(el.dataset.i18nPlaceholder));
  });

  root.querySelectorAll('[data-i18n-title]').forEach((el) => {
    el.setAttribute('title', t(el.dataset.i18nTitle));
  });

  root.querySelectorAll('[data-i18n-aria-label]').forEach((el) => {
    el.setAttribute('aria-label', t(el.dataset.i18nAriaLabel));
  });

  root.querySelectorAll('[data-i18n-voice-prompt]').forEach((el) => {
    el.dataset.voicePrompt = t(el.dataset.i18nVoicePrompt);
  });

  const codeEl = document.getElementById('topbar-locale-code');
  if (codeEl) codeEl.textContent = t('locale.code');

  const topBtn = document.getElementById('btn-locale-toggle');
  if (topBtn) {
    topBtn.setAttribute('title', t('locale.switchTitle'));
    topBtn.setAttribute('aria-label', t('locale.switchAria'));
  }

  const popoverLbl = document.getElementById('popover-locale-label');
  if (popoverLbl) popoverLbl.textContent = t('locale.name');
}

export async function setLocale(localeOrToggle, { persist = true, notify = true } = {}) {
  const next = localeOrToggle === 'toggle'
    ? (currentLocale === 'fr' ? 'en' : 'fr')
    : (normalizeLocale(localeOrToggle) || 'en');

  await ensureLocaleLoaded(next);

  const changed = next !== currentLocale;
  currentLocale = next;

  if (persist) {
    try {
      localStorage.setItem(STORAGE_LOCALE, next);
    } catch {
      // ignore storage errors
    }
  }

  if (typeof document !== 'undefined') {
    document.documentElement.lang = next;
    document.title = t('app.pageTitle');
    applyStaticTranslations(document);
  }

  if (notify && changed && typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent('shelfbox:localechange', { detail: { locale: next } }));
  }
  return next;
}

export async function initLocale() {
  currentLocale = detectInitialLocale();
  await ensureLocaleLoaded(currentLocale);
  if (typeof document !== 'undefined') {
    document.documentElement.lang = currentLocale;
    document.title = t('app.pageTitle');
    applyStaticTranslations(document);
  }

  const toggleBtn = document.getElementById('btn-locale-toggle');
  if (toggleBtn && !toggleBtn.dataset.localeBound) {
    toggleBtn.dataset.localeBound = '1';
    toggleBtn.addEventListener('click', () => setLocale('toggle'));
  }

  if (!storageListenerBound && typeof window !== 'undefined') {
    storageListenerBound = true;
    window.addEventListener('storage', (e) => {
      if (e.key === STORAGE_LOCALE) {
        const next = detectInitialLocale();
        if (next !== currentLocale) {
          setLocale(next, { persist: false, notify: true });
        }
      }
    });
  }
}

export function tItemType(type) {
  const key = `enum.itemType.${type}`;
  const res = t(key);
  return res === key ? String(type || '') : res;
}

export function tItemTypeShort(type) {
  const key = `enum.itemTypeShort.${type}`;
  const res = t(key);
  return res === key ? String(type || '').toUpperCase() : res;
}

export function tReadingStatus(status) {
  const key = `enum.readingStatus.${status}`;
  const res = t(key);
  return res === key ? String(status || '') : res;
}

export function tConfidence(conf) {
  const key = `enum.confidence.${conf}`;
  const res = t(key);
  return res === key ? String(conf || '') : res;
}

export function tScanStatus(status) {
  const key = `enum.scanStatus.${status}`;
  const res = t(key);
  return res === key ? String(status || '') : res;
}
