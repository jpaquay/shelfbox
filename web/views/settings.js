import { api, esc, url, state, toast, getThemePreference, setTheme, isAbortError, confirmDialog, withSubmitLock, openImportDialog } from '../app.js';
import { isDemoMode } from '../auth.js';
import { openByokWizard, renderQuotaPill } from '../byok_wizard.js';
import { getLocale, setLocale, t, tHtml } from '../i18n.js';

function getModelOptions() {
  return [
    { id: 'gemini-4-helium', label: t('settings.modelHelium') },
    { id: 'gemini-4-neon', label: t('settings.modelNeon') },
    { id: 'gemini-4-hydrogen', label: t('settings.modelHydrogen') },
    { id: 'gemini-4-carbon', label: t('settings.modelCarbon') },
    { id: 'gemini-3.8-flash', label: t('settings.modelFlash38') },
    { id: 'gemini-3.5-flash-lite', label: t('settings.modelFlashLite35') },
  ];
}

function renderModelSelect(name, current) {
  const active = (typeof current === 'string' && current.trim()) ? current.trim() : 'gemini-4-helium';
  const options = getModelOptions();
  const hasActive = options.some((m) => m.id === active);
  const opts = hasActive
    ? options
    : [{ id: active, label: t('settings.modelCustom', { id: active }) }, ...options];
  return `
    <select name="${esc(name)}">
      ${opts.map((m) => `<option value="${esc(m.id)}" ${m.id === active ? 'selected' : ''}>${esc(m.label)}</option>`).join('')}
    </select>
  `;
}

function nonNegLimit(raw, fallback) {
  if (raw === null || raw === undefined || raw === '') return fallback;
  const n = Number(raw);
  return Number.isFinite(n) && n >= 0 ? Math.trunc(n) : fallback;
}

export async function renderSettings(container, signal) {
  let settings;
  try {
    settings = await api('/api/settings', signal ? { signal } : {});
  } catch (err) {
    if (isAbortError(err) || signal?.aborted) return;
    throw err;
  }
  if (!settings || typeof settings !== 'object' || (typeof Response !== 'undefined' && settings instanceof Response)) {
    settings = {};
  }
  if (signal?.aborted) return;
  const st = (state.stats && typeof state.stats === 'object') ? state.stats : {};
  const quota = (settings.quota && typeof settings.quota === 'object' && !Array.isArray(settings.quota)) ? settings.quota : {};
  state.quota = quota;
  const currentLocale = getLocale();
  const currentTheme = getThemePreference();
  const demo = isDemoMode();
  let backendLabel = settings.storage_backend || 'sqlite';
  if (settings.storage_backend === 'sample-demo') {
    backendLabel = t('demo.readOnlyBadge');
  } else if (settings.storage_backend === 'firestore') {
    backendLabel = settings.blob_backend === 'gcs'
      ? t('settings.backendFirestoreGcs')
      : t('settings.backendFirestoreLocal');
  } else if (settings.storage_backend === 'sqlite') {
    backendLabel = settings.blob_backend === 'gcs'
      ? t('settings.backendSqliteGcs')
      : t('settings.backendSqliteLocal');
  }

  const keyUnreadable = quota.user_key_status === 'unreadable';
  const keyNeedsFix = quota.user_key_status === 'invalid' || keyUnreadable;
  const vaultCard = quota.has_user_key ? `
    <div class="byok-card">
      <div class="byok-card-head">
        <div>
          <strong>${esc(t('settings.vaultTitle'))}</strong>
          <div class="muted settings-sub-meta">
            ${tHtml('settings.vaultFingerprintHtml', { fp: quota.user_key_fingerprint || 'AIza…' })}
          </div>
        </div>
        ${renderQuotaPill(quota)}
      </div>
      ${keyNeedsFix ? `
        <div class="byok-banner danger settings-invalid-banner">
          <span>${esc(keyUnreadable ? t('byok.reasonKeyUnreadableBody') : t('settings.vaultInvalidBanner'))}</span>
        </div>
      ` : ''}
      <div class="row-actions settings-card-actions">
        <button type="button" class="btn btn-sm btn-secondary" id="btn-test-saved-key">${esc(t('settings.testSavedKey'))}</button>
        <button type="button" class="btn btn-sm btn-primary" id="btn-open-byok-wizard">${esc(t('settings.replaceKey'))}</button>
        <button type="button" class="btn btn-sm btn-danger" id="btn-delete-user-key">${esc(t('settings.removeKey'))}</button>
      </div>
      <div id="byok-saved-probe-msg" class="byok-status-msg info" role="status" aria-live="polite" hidden></div>
    </div>
  ` : `
    <div class="byok-card">
      <div class="byok-card-head">
        <div>
          <strong>${esc(t('settings.byokPromptTitle'))}</strong>
          <div class="muted settings-sub-meta">
            ${esc(quota.server_key_available
              ? (quota.unlimited
                ? t('settings.byokUnlimitedInfo')
                : t('settings.byokStarterInfo', {
                    scans: Math.max(0, nonNegLimit(quota.starter_scans_limit, 5) - (Number(quota.starter_scans_used) || 0)),
                    scanLimit: nonNegLimit(quota.starter_scans_limit, 5),
                    quick: Math.max(0, nonNegLimit(quota.starter_quick_scans_limit, 25) - (Number(quota.starter_quick_scans_used) || 0)),
                    quickLimit: nonNegLimit(quota.starter_quick_scans_limit, 25),
                    voice: Math.max(0, nonNegLimit(quota.starter_voice_limit, 5) - (Number(quota.starter_voice_used) || 0)),
                    voiceLimit: nonNegLimit(quota.starter_voice_limit, 5),
                  }))
              : t('settings.byokNoKeyInfo'))}
          </div>
        </div>
        ${renderQuotaPill(quota)}
      </div>
      <div class="row-actions settings-card-actions">
        <button type="button" class="btn btn-primary" id="btn-open-byok-wizard">${esc(t('settings.connectFreeKeyBtn'))}</button>
      </div>
    </div>
  `;

  container.innerHTML = `
    <h1 class="sr-only">${esc(t('nav.settings'))}</h1>
    <div class="two-col-grid">
      <section class="panel">
        <div class="panel-title-row">
          <h2 class="panel-heading-top">${esc(t('settings.aiSectionTitle'))}</h2>
          ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : ''}
        </div>
        ${demo ? `<p class="muted settings-demo-note">${esc(t('demo.readOnlyError'))}</p>` : vaultCard}

        <form id="settings-form" class="form-grid">
          <fieldset ${demo ? 'disabled' : ''} class="fieldset-contents">
          <label class="field full">${esc(t('settings.fieldPasteKey'))}
            <input type="password" name="gemini_api_key" placeholder="${esc(t('settings.pasteKeyPlaceholder'))}" autocomplete="off" spellcheck="false" autocapitalize="off">
          </label>
          <label class="field full">${esc(t('settings.fieldVisionModel'))}
            ${renderModelSelect('vision_model', settings.vision_model || 'gemini-4-helium')}
          </label>
          <label class="field full">${esc(t('settings.fieldSummaryModel'))}
            ${renderModelSelect('summary_model', settings.summary_model || 'gemini-3.5-flash-lite')}
          </label>
          <label class="field full">${esc(t('settings.fieldPrefLang'))}
            <select name="preferred_language">
              <option value="" ${!settings.preferred_language ? 'selected' : ''}>${esc(t('settings.langAuto'))}</option>
              <option value="fr" ${settings.preferred_language === 'fr' ? 'selected' : ''}>${esc(t('settings.langFr'))}</option>
              <option value="en" ${settings.preferred_language === 'en' ? 'selected' : ''}>${esc(t('settings.langEn'))}</option>
              <option value="nl" ${settings.preferred_language === 'nl' ? 'selected' : ''}>${esc(t('settings.langNl'))}</option>
            </select>
          </label>
          <div class="full">
            ${demo ? '' : `<button type="submit" class="btn btn-primary">${esc(t('settings.saveBtn'))}</button>`}
          </div>
          </fieldset>
        </form>
      </section>

      <div class="settings-right-col">
        <section class="panel">
          <h2 class="panel-heading-top">${esc(t('settings.prefsTitle'))}</h2>
          <p class="muted settings-prefs-desc">${esc(t('settings.prefsDesc'))}</p>
          <div class="settings-prefs-fields">
            <label class="field">${esc(t('locale.label'))}
              <select id="ui-locale-select">
                <option value="en" ${currentLocale === 'en' ? 'selected' : ''}>${esc(t('locale.optionEn'))}</option>
                <option value="fr" ${currentLocale === 'fr' ? 'selected' : ''}>${esc(t('locale.optionFr'))}</option>
              </select>
            </label>
            <label class="field">${esc(t('theme.label'))}
              <select id="ui-theme-select">
                <option value="system" ${currentTheme === 'system' ? 'selected' : ''}>${esc(t('theme.system'))}</option>
                <option value="light" ${currentTheme === 'light' ? 'selected' : ''}>${esc(t('theme.light'))}</option>
                <option value="dark" ${currentTheme === 'dark' ? 'selected' : ''}>${esc(t('theme.dark'))}</option>
              </select>
            </label>
          </div>
        </section>

        <section class="panel">
          <h2 class="panel-heading-top">${esc(t('settings.enrichSectionTitle'))}</h2>
          <p class="muted">
            ${tHtml('settings.missingStatsHtml', { covers: Number(st.missing_covers) || 0, summaries: Number(st.missing_summaries) || 0 })}
          </p>
          <div class="settings-enrich-actions">
            <button type="button" class="btn btn-blue" id="btn-enrich-all" ${demo ? 'disabled' : ''}>${esc(t('settings.fetchMissingBtn'))}</button>
          </div>

          <h3 class="settings-export-title">${esc(t('settings.exportsTitle'))}${settings.storage_backend === 'firestore' || demo ? '' : esc(t('settings.exportsBackupSuffix'))}</h3>
          <p class="muted settings-backend-note">
            ${tHtml('settings.storageBackendHtml', { backend: backendLabel })}
          </p>
          <div class="row-actions">
            ${demo ? `
              <button type="button" class="btn" disabled title="${esc(t('demo.readOnlyError'))}">${esc(t('import.openBtn'))}</button>
              <button type="button" class="btn" disabled title="${esc(t('demo.readOnlyError'))}">${esc(t('settings.exportJson'))}</button>
              <button type="button" class="btn" disabled title="${esc(t('demo.readOnlyError'))}">${esc(t('settings.exportCsv'))}</button>
            ` : `
              <button type="button" class="btn btn-secondary import-touch-btn" id="btn-open-import">${esc(t('import.openBtn'))} <span class="badge" data-import-queue-badge hidden>0</span></button>
              <a href="${esc(url('/api/export/json'))}" class="btn" download>${esc(t('settings.exportJson'))}</a>
              <a href="${esc(url('/api/export/csv'))}" class="btn" download>${esc(t('settings.exportCsv'))}</a>
              ${settings.storage_backend === 'firestore' ? '' : `<a href="${esc(url('/api/backup/db'))}" class="btn btn-primary" download>${esc(t('settings.downloadDb'))}</a>`}
            `}
          </div>
        </section>
      </div>
    </div>
  `;

  document.getElementById('ui-locale-select')?.addEventListener('change', (e) => {
    setLocale(e.target.value);
  });

  document.getElementById('ui-theme-select')?.addEventListener('change', (e) => {
    setTheme(e.target.value);
  });

  document.getElementById('btn-open-byok-wizard')?.addEventListener('click', () => {
    openByokWizard({
      reason: keyUnreadable ? 'USER_KEY_UNREADABLE' : (quota.user_key_status === 'invalid' ? 'USER_KEY_INVALID' : ''),
      onConnected: () => { if (!signal?.aborted) renderSettings(container, signal); },
    });
  });

  document.getElementById('btn-open-import')?.addEventListener('click', () => {
    openImportDialog();
  });

  document.getElementById('btn-test-saved-key')?.addEventListener('click', (e) => withSubmitLock(e.currentTarget, async () => {
    const msgBox = document.getElementById('byok-saved-probe-msg');
    if (msgBox) {
      msgBox.hidden = false;
      msgBox.className = 'byok-status-msg info';
      msgBox.setAttribute('role', 'status');
      msgBox.setAttribute('aria-live', 'polite');
      msgBox.textContent = t('settings.probingSavedKey');
    }
    try {
      const res = await api('/api/settings/test-key', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ use_saved: true }),
      });
      if (signal?.aborted) return;
      const valid = Boolean(res && typeof res === 'object' && res.valid);
      if (msgBox) {
        msgBox.className = `byok-status-msg ${valid ? 'info' : 'error'}`;
        msgBox.setAttribute('role', valid ? 'status' : 'alert');
        msgBox.setAttribute('aria-live', valid ? 'polite' : 'assertive');
        msgBox.textContent = (res && typeof res === 'object' && typeof res.message === 'string' && res.message) || (valid ? t('settings.savedKeyValid') : t('settings.savedKeyInvalid'));
      }
      if (!valid) renderSettings(container, signal);
    } catch (err) {
      if (signal?.aborted) return;
      if (msgBox) {
        msgBox.className = 'byok-status-msg error';
        msgBox.setAttribute('role', 'alert');
        msgBox.setAttribute('aria-live', 'assertive');
        msgBox.textContent = err.message;
      }
    }
  }));

  document.getElementById('btn-delete-user-key')?.addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    const ok = await confirmDialog({
      title: t('settings.confirmRemoveKeyTitle'),
      message: t('settings.confirmRemoveKeyBody'),
      confirmLabel: t('settings.removeKey'),
    });
    if (!ok || signal?.aborted) return;
    await withSubmitLock(btn, async () => {
      try {
        await api('/api/settings/api-key', { method: 'DELETE' });
        if (signal?.aborted) return;
        toast(t('settings.removedKeyToast'));
        renderSettings(container, signal);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  document.getElementById('settings-form')?.addEventListener('submit', (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    withSubmitLock(form, async () => {
      const fd = new FormData(form);
      const payload = {
        vision_model: fd.get('vision_model'),
        summary_model: fd.get('summary_model'),
        preferred_language: fd.get('preferred_language'),
      };
      const key = String(fd.get('gemini_api_key') || '').trim();
      if (key) {
        payload.gemini_api_key = key;
        payload.verify_key = true;
      }

      try {
        await api('/api/settings', {
          method: 'PUT',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
        });
        if (form.gemini_api_key) form.gemini_api_key.value = '';
        if (signal?.aborted) return;
        toast(t('settings.savedToast'));
        renderSettings(container, signal);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  document.getElementById('btn-enrich-all')?.addEventListener('click', (e) => withSubmitLock(e.currentTarget, async () => {
    try {
      const res = await api('/api/enrich/missing', { method: 'POST' });
      if (signal?.aborted) return;
      toast(t('settings.queuedEnrichToast', { count: Number(res?.queued) || 0 }));
    } catch (err) {
      toast(err.message, true);
    }
  }));
}
