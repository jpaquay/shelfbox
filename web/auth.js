import { api, clearOfflineImportQueue, clearOfflineUserCache, esc, resetUserState, safeHttpUrl, toast, setTheme, getThemeBadgeText } from './app.js';
import { setLocale, t } from './i18n.js';

const STORAGE_LAST_UID = 'shelfbox-last-uid';
const STORAGE_LAST_AUTH_AT = 'shelfbox-last-auth-at';
const STORAGE_LAST_EMAIL = 'shelfbox-last-email';
const STORAGE_AUTH_REDIRECT = 'shelfbox-auth-redirect';
const OFFLINE_CACHE_MAX_AGE_MS = 7 * 24 * 60 * 60 * 1000;

let authState = {
  auth_mode: 'none',
  authenticated: true,
  offline: false,
  user: null,
};

let firebaseConfig = null;
let firebaseModulesPromise = null;

async function loadFirebaseAuthSDK() {
  if (!firebaseModulesPromise) {
    firebaseModulesPromise = Promise.all([
      import('https://www.gstatic.com/firebasejs/13.5.1/firebase-app.js'),
      import('https://www.gstatic.com/firebasejs/13.5.1/firebase-auth.js'),
    ]).catch((err) => {
      firebaseModulesPromise = null;
      throw err;
    });
  }
  return firebaseModulesPromise;
}

function recordSignedInMetadata(user) {
  try {
    const uid = user?.uid || user?.email || '';
    if (uid) {
      localStorage.setItem(STORAGE_LAST_UID, uid);
      localStorage.setItem(STORAGE_LAST_AUTH_AT, String(Date.now()));
    }
    if (user?.email) {
      localStorage.setItem(STORAGE_LAST_EMAIL, user.email);
    } else {
      localStorage.removeItem(STORAGE_LAST_EMAIL);
    }
  } catch {
    // ignore storage errors
  }
}

function clearSignedInMetadata() {
  try {
    localStorage.removeItem(STORAGE_LAST_UID);
    localStorage.removeItem(STORAGE_LAST_AUTH_AT);
    localStorage.removeItem(STORAGE_LAST_EMAIL);
  } catch {
    // ignore storage errors
  }
  try {
    sessionStorage.removeItem(STORAGE_AUTH_REDIRECT);
  } catch {
    // ignore storage errors
  }
}

export function clearLocalAuthState() {
  authState.authenticated = authState.auth_mode !== 'firebase';
  authState.offline = false;
  authState.user = null;
  clearSignedInMetadata();
  renderUserChrome();
}

function isPlainObject(val) {
  return Boolean(val) && typeof val === 'object' && !(typeof Response !== 'undefined' && val instanceof Response);
}

export async function initAuth() {
  let me = null;
  let cfg = { auth_mode: 'none' };
  try {
    [me, cfg] = await Promise.all([
      api('/api/auth/me'),
      api('/api/auth/config').catch(() => ({ auth_mode: 'none' })),
    ]);
    if (!me || typeof me !== 'object' || (typeof Response !== 'undefined' && me instanceof Response)) {
      const badRespErr = new Error('Malformed /api/auth/me response');
      badRespErr.code = 'INVALID_RESPONSE';
      throw badRespErr;
    }
    if (!cfg || typeof cfg !== 'object' || (typeof Response !== 'undefined' && cfg instanceof Response)) {
      cfg = { auth_mode: 'none' };
    }
  } catch (err) {
    // Offline cold-start or transient network outage: avoid crashing DOMContentLoaded.
    let prevUid = '';
    let prevAt = 0;
    let prevEmail = '';
    try {
      prevUid = localStorage.getItem(STORAGE_LAST_UID) || '';
      prevAt = Number(localStorage.getItem(STORAGE_LAST_AUTH_AT) || 0);
      prevEmail = localStorage.getItem(STORAGE_LAST_EMAIL) || '';
    } catch {
      // ignore storage errors
    }
    const isOffline = err?.code !== 'INVALID_RESPONSE'
      && ((typeof navigator !== 'undefined' && navigator.onLine === false) || (!err?.status));
    const now = Date.now();
    const cacheValid = Boolean(prevUid) && Number.isFinite(prevAt) && prevAt > 0 && prevAt <= now + 60000 && (now - prevAt) < OFFLINE_CACHE_MAX_AGE_MS;
    if (isOffline && cacheValid) {
      authState = {
        auth_mode: 'firebase',
        authenticated: true,
        offline: true,
        user: { uid: prevUid, email: prevEmail },
      };
      renderUserChrome();
      return authState;
    }
    await clearOfflineUserCache();
    await clearOfflineImportQueue();
    clearSignedInMetadata();
    resetUserState();
    authState = {
      auth_mode: 'firebase',
      authenticated: false,
      offline: isOffline,
      user: null,
    };
    renderUserChrome();
    return authState;
  }

  authState = {
    auth_mode: me.auth_mode || cfg.auth_mode || 'none',
    authenticated: Boolean(me.authenticated),
    offline: false,
    user: me.user || null,
  };
  firebaseConfig = cfg.firebase || null;

  // Complete Google Sign-In redirect flow ONLY when a redirect was explicitly initiated.
  let hasPendingRedirect = false;
  try {
    hasPendingRedirect = sessionStorage.getItem(STORAGE_AUTH_REDIRECT) === '1';
    if (hasPendingRedirect) sessionStorage.removeItem(STORAGE_AUTH_REDIRECT);
  } catch {
    hasPendingRedirect = false;
  }

  if (authState.auth_mode === 'firebase' && !authState.authenticated && firebaseConfig?.apiKey && hasPendingRedirect) {
    try {
      const [{ initializeApp, getApps }, { getAuth, getRedirectResult }] = await loadFirebaseAuthSDK();
      const app = getApps().length ? getApps()[0] : initializeApp(firebaseConfig);
      const auth = getAuth(app);
      const res = await getRedirectResult(auth);
      if (res && res.user) {
        const idToken = await res.user.getIdToken();
        const sessionResp = await api('/api/auth/session', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ id_token: idToken }),
        });
        if (!isPlainObject(sessionResp) || sessionResp.authenticated !== true) {
          throw new Error('Malformed /api/auth/session response');
        }
        authState.authenticated = true;
        authState.offline = false;
        authState.user = isPlainObject(sessionResp.user) ? sessionResp.user : null;
      }
    } catch {
      // ignore redirect errors when no redirect occurred
    }
  }

  // Purge cached authenticated /api/* data whenever unauthenticated, UID missing/changed, or storage unreadable.
  if (authState.auth_mode === 'firebase') {
    const uid = authState.user?.uid || authState.user?.email || '';
    let prevUid = '';
    let storageFailed = false;
    try {
      prevUid = localStorage.getItem(STORAGE_LAST_UID) || '';
    } catch {
      storageFailed = true;
    }
    if (!authState.authenticated) {
      await clearOfflineUserCache();
      await clearOfflineImportQueue();
      resetUserState();
      clearSignedInMetadata();
    } else if (storageFailed || !uid || !prevUid || prevUid !== uid) {
      await clearOfflineUserCache();
      await clearOfflineImportQueue();
      resetUserState();
      if (uid) recordSignedInMetadata(authState.user);
    } else {
      recordSignedInMetadata(authState.user);
    }
  }

  renderUserChrome();
  return authState;
}

export function getAuthState() {
  return authState;
}

export function isDemoMode() {
  return authState.auth_mode === 'firebase' && !authState.authenticated;
}

export async function signInWithGoogle() {
  if (!firebaseConfig || !firebaseConfig.apiKey) {
    throw new Error(t('auth.missingFirebaseConfig'));
  }
  const [
    { initializeApp, getApps },
    { getAuth, GoogleAuthProvider, signInWithPopup, signInWithRedirect },
  ] = await loadFirebaseAuthSDK();

  const app = getApps().length ? getApps()[0] : initializeApp(firebaseConfig);
  const auth = getAuth(app);
  const provider = new GoogleAuthProvider();
  provider.setCustomParameters({ prompt: 'select_account' });

  try {
    const result = await signInWithPopup(auth, provider);
    const idToken = await result.user.getIdToken();
    const sessionResp = await api('/api/auth/session', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ id_token: idToken }),
    });
    if (!isPlainObject(sessionResp) || sessionResp.authenticated !== true) {
      throw new Error(t('auth.signInFailed'));
    }
    authState.authenticated = true;
    authState.offline = false;
    authState.user = isPlainObject(sessionResp.user) ? sessionResp.user : null;
    const uid = authState.user?.uid || authState.user?.email || '';
    let prevUid = '';
    let storageFailed = false;
    try {
      prevUid = localStorage.getItem(STORAGE_LAST_UID) || '';
    } catch {
      storageFailed = true;
    }
    if (storageFailed || !uid || !prevUid || prevUid !== uid) {
      await clearOfflineUserCache();
      await clearOfflineImportQueue();
      resetUserState();
    }
    if (uid) recordSignedInMetadata(authState.user);
    renderUserChrome();
    return authState;
  } catch (err) {
    if (err && (err.code === 'auth/popup-blocked' || err.code === 'auth/operation-not-supported-in-this-environment')) {
      try { sessionStorage.setItem(STORAGE_AUTH_REDIRECT, '1'); } catch {}
      await signInWithRedirect(auth, provider);
      return authState;
    }
    throw err;
  }
}

export async function signOutUser() {
  try {
    await api('/api/auth/logout', { method: 'POST' });
  } catch {
    // ignore
  }
  if (firebaseConfig?.apiKey) {
    try {
      const [{ getApps }, { getAuth, signOut }] = await loadFirebaseAuthSDK();
      if (getApps().length) {
        await signOut(getAuth(getApps()[0]));
      }
    } catch {
      // ignore
    }
  }
  clearLocalAuthState();
  resetUserState();
  await clearOfflineUserCache();
  await clearOfflineImportQueue();
}

export function renderAuthGate(container, onSignedIn) {
  container.innerHTML = `
    <section class="panel auth-gate">
      <img src="./favicon.svg" alt="ShelfBox" width="52" height="52" class="auth-gate-logo">
      <h1 class="auth-gate-title">${esc(t('auth.welcomeTitle'))}</h1>
      <p class="muted auth-gate-sub">
        ${esc(t('auth.welcomeSubtitle'))}
      </p>
      <div class="auth-gate-features">
        <div class="auth-gate-feature">
          <svg width="18" height="18" aria-hidden="true"><use href="#ic-scan"/></svg>
          <span>${esc(t('auth.featureScan'))}</span>
        </div>
        <div class="auth-gate-feature">
          <svg width="18" height="18" aria-hidden="true"><use href="#ic-series"/></svg>
          <span>${esc(t('auth.featureSeries'))}</span>
        </div>
        <div class="auth-gate-feature">
          <svg width="18" height="18" aria-hidden="true"><use href="#ic-mic"/></svg>
          <span>${esc(t('auth.featureVoice'))}</span>
        </div>
      </div>
      <button type="button" class="btn btn-primary auth-gate-primary-btn" id="btn-google-signin">
        ${esc(t('auth.signInGoogle'))}
      </button>
      <button type="button" class="btn auth-gate-sample-btn" id="btn-browse-sample-shelf">
        ${esc(t('demo.browseSampleBtn'))}
      </button>
      <p class="muted auth-gate-note">
        ${esc(t('auth.privacyNote'))}
      </p>
    </section>
  `;

  document.getElementById('btn-browse-sample-shelf')?.addEventListener('click', () => {
    window.location.hash = '#/collection';
  });

  document.getElementById('btn-google-signin')?.addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    btn.textContent = t('auth.signingIn');
    try {
      await signInWithGoogle();
      if (authState.authenticated && onSignedIn) {
        await onSignedIn();
      }
    } catch (err) {
      toast(err.message || t('auth.signInFailed'), true);
      btn.disabled = false;
      btn.textContent = t('auth.signInGoogle');
    }
  });
}

function avatarMarkup(user, size = 30) {
  const initial = ((user?.name || user?.email || 'U').trim()[0] || 'U').toUpperCase();
  const safePic = safeHttpUrl(user?.picture);
  if (safePic) {
    return `<img src="${esc(safePic)}" alt="" width="${size}" height="${size}" class="user-avatar" referrerpolicy="no-referrer" data-fallback-initial="${esc(initial)}">`;
  }
  return `<span class="user-avatar" aria-hidden="true">${esc(initial)}</span>`;
}

export function renderUserChrome() {
  const slot = document.getElementById('topbar-user-slot');
  const isSignedIn = authState.auth_mode === 'firebase' && authState.authenticated && Boolean(authState.user);
  document.body.classList.toggle('has-user-menu', isSignedIn);

  if (!isSignedIn) {
    if (slot) {
      if (isDemoMode()) {
        slot.hidden = false;
        slot.innerHTML = `<button type="button" class="btn btn-primary btn-sm topbar-signin-btn" id="btn-topbar-signin"><span class="signin-label-full">${esc(t('demo.signInShort'))}</span><span class="signin-label-compact">${esc(t('demo.signInCompact'))}</span></button>`;
        document.getElementById('btn-topbar-signin')?.addEventListener('click', async (e) => {
          const btn = e.currentTarget;
          btn.disabled = true;
          try {
            await signInWithGoogle();
            if (authState.authenticated) {
              window.dispatchEvent(new CustomEvent('shelfbox:signedin'));
            }
          } catch (err) {
            toast(err.message || t('auth.signInFailed'), true);
            btn.disabled = false;
          }
        });
      } else {
        slot.hidden = true;
        slot.innerHTML = '';
      }
    }
    return;
  }

  const u = authState.user;
  if (slot) {
    slot.hidden = false;
    slot.innerHTML = `
      <button type="button" class="user-avatar-btn" id="btn-account-menu"
        popovertarget="account-popover" popovertargetaction="toggle"
        aria-controls="account-popover"
        aria-label="${esc(t('auth.accountMenuAria'))}"
        title="${esc(u.email || t('auth.accountMenuAria'))}">
        ${avatarMarkup(u, 30)}
      </button>
      <div id="account-popover" class="account-popover" popover="auto">
        <div class="account-popover-head">
          ${avatarMarkup(u, 28)}
          <div class="account-popover-meta">
            <span class="account-popover-email">${esc(u.email || u.name || t('auth.accountFallback'))}</span>
          </div>
        </div>
        <div class="account-popover-mobile-prefs">
          <button type="button" class="account-popover-item btn-theme-switch" id="popover-btn-theme">
            <span class="account-popover-item-main">
              <svg class="theme-icon theme-icon-sun" width="16" height="16" aria-hidden="true"><use href="#ic-sun"/></svg>
              <svg class="theme-icon theme-icon-moon" width="16" height="16" aria-hidden="true"><use href="#ic-moon"/></svg>
              <span>${esc(t('theme.label'))}</span>
            </span>
            <span class="badge" id="popover-theme-label">${esc(getThemeBadgeText())}</span>
          </button>
          <button type="button" class="account-popover-item" id="popover-btn-locale">
            <span class="account-popover-item-main">
              <svg width="16" height="16" aria-hidden="true"><use href="#ic-globe"/></svg>
              <span>${esc(t('locale.shortLabel'))}</span>
            </span>
            <span class="badge" id="popover-locale-label">${esc(t('locale.name'))}</span>
          </button>
        </div>
        <div class="account-popover-divider"></div>
        <button type="button" class="account-popover-item account-popover-logout" id="btn-popover-logout">
          <span class="account-popover-item-main">
            <svg width="16" height="16" aria-hidden="true"><use href="#ic-logout"/></svg>
            <span>${esc(t('auth.signOut'))}</span>
          </span>
        </button>
      </div>
    `;

    slot.querySelectorAll('img.user-avatar').forEach((img) => {
      img.addEventListener('error', () => {
        const fallback = document.createElement('span');
        fallback.className = 'user-avatar';
        fallback.setAttribute('aria-hidden', 'true');
        fallback.textContent = img.dataset.fallbackInitial || 'U';
        img.replaceWith(fallback);
      });
    });

    document.getElementById('popover-btn-theme')?.addEventListener('click', () => setTheme('toggle'));
    document.getElementById('popover-btn-locale')?.addEventListener('click', () => setLocale('toggle'));
    document.getElementById('btn-popover-logout')?.addEventListener('click', async () => {
      document.getElementById('account-popover')?.hidePopover?.();
      await signOutUser();
      window.dispatchEvent(new CustomEvent('shelfbox:signedout'));
    });
  }
}
