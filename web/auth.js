import { api, clearOfflineUserCache, esc, resetUserState, safeHttpUrl, toast, setTheme, getThemeBadgeText } from './app.js';
import { setLocale, t } from './i18n.js';

const STORAGE_LAST_UID = 'shelfbox-last-uid';

let authState = {
  auth_mode: 'none',
  authenticated: true,
  user: null,
};

let firebaseConfig = null;
let firebaseModulesPromise = null;

async function loadFirebaseAuthSDK() {
  if (!firebaseModulesPromise) {
    firebaseModulesPromise = Promise.all([
      import('https://www.gstatic.com/firebasejs/11.10.0/firebase-app.js'),
      import('https://www.gstatic.com/firebasejs/11.10.0/firebase-auth.js'),
    ]);
  }
  return firebaseModulesPromise;
}

export async function initAuth() {
  const [me, cfg] = await Promise.all([
    api('/api/auth/me'),
    api('/api/auth/config').catch(() => ({ auth_mode: 'none' })),
  ]);
  authState = {
    auth_mode: me.auth_mode || cfg.auth_mode || 'none',
    authenticated: Boolean(me.authenticated),
    user: me.user || null,
  };
  firebaseConfig = cfg.firebase || null;

  // Complete Google Sign-In redirect flow if popup fell back to redirect.
  if (authState.auth_mode === 'firebase' && !authState.authenticated && firebaseConfig?.apiKey) {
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
        authState.authenticated = true;
        authState.user = sessionResp.user || null;
      }
    } catch {
      // ignore redirect errors when no redirect occurred
    }
  }

  // Purge cached authenticated /api/* data whenever unauthenticated or signed-in UID changed.
  if (authState.auth_mode === 'firebase') {
    const uid = authState.user?.uid || authState.user?.email || '';
    try {
      const prevUid = localStorage.getItem(STORAGE_LAST_UID) || '';
      if (!authState.authenticated) {
        clearOfflineUserCache();
        resetUserState();
        localStorage.removeItem(STORAGE_LAST_UID);
      } else if (uid && prevUid && prevUid !== uid) {
        clearOfflineUserCache();
        resetUserState();
        localStorage.setItem(STORAGE_LAST_UID, uid);
      } else if (uid) {
        localStorage.setItem(STORAGE_LAST_UID, uid);
      }
    } catch {
      if (!authState.authenticated) clearOfflineUserCache();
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
    authState.authenticated = true;
    authState.user = sessionResp.user || null;
    try {
      const uid = authState.user?.uid || authState.user?.email || '';
      const prevUid = localStorage.getItem(STORAGE_LAST_UID) || '';
      if (prevUid && uid && prevUid !== uid) {
        clearOfflineUserCache();
        resetUserState();
      }
      if (uid) localStorage.setItem(STORAGE_LAST_UID, uid);
    } catch {
      // ignore storage errors
    }
    renderUserChrome();
    return authState;
  } catch (err) {
    if (err && (err.code === 'auth/popup-blocked' || err.code === 'auth/operation-not-supported-in-this-environment')) {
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
  authState.authenticated = authState.auth_mode !== 'firebase';
  authState.user = null;
  try {
    localStorage.removeItem(STORAGE_LAST_UID);
  } catch {
    // ignore storage errors
  }
  resetUserState();
  clearOfflineUserCache();
  renderUserChrome();
}

export function renderAuthGate(container, onSignedIn) {
  container.innerHTML = `
    <section class="panel auth-gate">
      <img src="./favicon.svg" alt="ShelfBox" width="52" height="52" style="border-radius:14px;margin-bottom:0.75rem;">
      <h1 style="margin:0 0 0.4rem;">${esc(t('auth.welcomeTitle'))}</h1>
      <p class="muted" style="margin:0;">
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
      <button type="button" class="btn btn-primary" id="btn-google-signin" style="width:100%;padding:0.7rem 1.2rem;font-size:0.95rem;">
        ${esc(t('auth.signInGoogle'))}
      </button>
      <button type="button" class="btn" id="btn-browse-sample-shelf" style="width:100%;margin-top:0.6rem;padding:0.55rem 1rem;font-size:0.88rem;">
        ${esc(t('demo.browseSampleBtn'))}
      </button>
      <p class="muted" style="margin:0.85rem 0 0;font-size:0.76rem;">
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
        slot.innerHTML = `<button type="button" class="btn btn-primary btn-sm" id="btn-topbar-signin">${esc(t('demo.signInShort'))}</button>`;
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
