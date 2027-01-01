import { api, esc, isAbortError, state, toast, trapDialogTab } from './app.js';
import { t, tHtml } from './i18n.js';

function getReasonCopy(reason) {
  switch (reason) {
    case 'STARTER_QUOTA_EXCEEDED':
      return {
        tone: 'warn',
        title: t('byok.reasonStarterTitle'),
        body: t('byok.reasonStarterBody'),
      };
    case 'USER_KEY_INVALID':
      return {
        tone: 'danger',
        title: t('byok.reasonInvalidTitle'),
        body: t('byok.reasonInvalidBody'),
      };
    case 'USER_KEY_UNREADABLE':
      return {
        tone: 'danger',
        title: t('byok.reasonKeyUnreadableTitle'),
        body: t('byok.reasonKeyUnreadableBody'),
      };
    case 'SERVER_DAILY_CAP_REACHED':
      return {
        tone: 'warn',
        title: t('byok.reasonDailyCapTitle'),
        body: t('byok.reasonDailyCapBody'),
      };
    case 'GEMINI_KEY_REQUIRED':
      return {
        tone: 'warn',
        title: t('byok.reasonRequiredTitle'),
        body: t('byok.reasonRequiredBody'),
      };
    case 'EMAIL_NOT_VERIFIED':
      return {
        tone: 'warn',
        title: t('byok.reasonEmailTitle'),
        body: t('byok.reasonEmailBody'),
      };
    default:
      return null;
  }
}

function nonNegLimit(raw, fallback) {
  if (raw === null || raw === undefined || raw === '') return fallback;
  const n = Number(raw);
  return Number.isFinite(n) && n >= 0 ? Math.trunc(n) : fallback;
}

export function renderQuotaPill(quota) {
  if (!quota || typeof quota !== 'object') return '';
  if (quota.has_user_key) {
    if (quota.user_key_status === 'invalid' || quota.user_key_status === 'unreadable') {
      return `<span class="quota-pill danger">${esc(t('byok.pillInvalid', { fp: quota.user_key_fingerprint || 'BYOK' }))}</span>`;
    }
    const tierLabel = quota.user_key_tier === 'paid' ? t('byok.tierPaid') : t('byok.tierFree');
    return `<span class="quota-pill ok">${esc(t('byok.pillByok', { tier: tierLabel, fp: quota.user_key_fingerprint || t('byok.pillConnected') }))}</span>`;
  }
  if (quota.server_key_available && quota.unlimited) {
    return `<span class="quota-pill ok">${esc(t('byok.pillUnlimited'))}</span>`;
  }
  if (quota.server_key_available) {
    const scanLimit = nonNegLimit(quota.starter_scans_limit, 5);
    const voiceLimit = nonNegLimit(quota.starter_voice_limit, 5);
    const scanUsed = Number(quota.starter_scans_used) || 0;
    const voiceUsed = Number(quota.starter_voice_used) || 0;
    const scansLeft = Math.max(0, scanLimit - scanUsed);
    const voiceLeft = Math.max(0, voiceLimit - voiceUsed);
    const cls = scansLeft === 0 || voiceLeft === 0 ? 'danger' : (scansLeft <= 2 ? 'warn' : 'ok');
    return `<span class="quota-pill ${cls}">${esc(t('byok.pillStarter', { scans: scansLeft, scanLimit, voice: voiceLeft, voiceLimit }))}</span>`;
  }
  return `<span class="quota-pill warn">${esc(t('byok.pillRequired'))}</span>`;
}

let activeWizardGen = 0;
let activeByokCleanup = null;

function clearKeyInput(root) {
  const input = root?.querySelector?.('#byok-key-input');
  if (input) {
    input.value = '';
    input.type = 'password';
  }
}

export function openByokWizard(opts = {}) {
  const modal = document.getElementById('byok-modal');
  const body = document.getElementById('byok-modal-body');
  if (!modal || !body) return;

  if (typeof activeByokCleanup === 'function') {
    activeByokCleanup();
    activeByokCleanup = null;
  }

  const wizardGen = ++activeWizardGen;
  const reason = opts.reason || '';
  const onConnected = typeof opts.onConnected === 'function' ? opts.onConnected : null;
  const openerEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  let step = (reason === 'USER_KEY_INVALID' || reason === 'USER_KEY_UNREADABLE') ? 2 : 1;
  let connectedResult = null;
  let saving = false;
  let closed = false;
  let notified = false;
  let inFlightController = null;

  const isActive = () => !closed && wizardGen === activeWizardGen;

  const abortInFlight = () => {
    if (inFlightController) {
      try { inFlightController.abort(); } catch {}
      inFlightController = null;
    }
  };

  const notifyConnectedOnce = () => {
    if (notified || !connectedResult || !onConnected) return;
    notified = true;
    onConnected(connectedResult);
  };

  const runCleanup = () => {
    if (closed) return;
    closed = true;
    abortInFlight();
    clearKeyInput(body);
    body.replaceChildren();
    modal.removeEventListener('close', onClose);
    if (activeByokCleanup === runCleanup) activeByokCleanup = null;
  };

  const closeModal = () => {
    abortInFlight();
    clearKeyInput(body);
    try {
      if (modal.open) modal.close();
    } catch {}
  };

  const onClose = () => {
    const shouldNotify = Boolean(connectedResult);
    runCleanup();
    if (openerEl && openerEl.isConnected) openerEl.focus();
    if (shouldNotify) notifyConnectedOnce();
  };

  activeByokCleanup = runCleanup;
  modal.addEventListener('close', onClose);

  if (!modal.dataset.backdropBound) {
    modal.dataset.backdropBound = '1';
    modal.addEventListener('click', (e) => {
      if (e.target === modal) closeModal();
    });
    modal.addEventListener('keydown', (e) => trapDialogTab(e, modal));
  }

  const renderStepPills = () => `
    <div class="byok-steps" aria-label="${esc(t('byok.stepsAria'))}">
      <span class="byok-step-pill ${step === 1 ? 'active' : (step > 1 ? 'done' : '')}" ${step === 1 ? 'aria-current="step"' : ''}>${esc(t('byok.step1'))}</span>
      <span class="byok-step-pill ${step === 2 ? 'active' : (step > 2 ? 'done' : '')}" ${step === 2 ? 'aria-current="step"' : ''}>${esc(t('byok.step2'))}</span>
      <span class="byok-step-pill ${step === 3 ? 'active' : ''}" ${step === 3 ? 'aria-current="step"' : ''}>${esc(t('byok.step3'))}</span>
    </div>
  `;

  const renderReasonBanner = () => {
    const info = getReasonCopy(reason);
    if (!info) return '';
    return `
      <div class="byok-banner ${esc(info.tone)}">
        <div>
          <strong>${esc(info.title)}</strong>
          <div class="byok-reason-body">${esc(info.body)}</div>
        </div>
      </div>
    `;
  };

  const render = () => {
    if (step === 1) {
      body.innerHTML = `
        <div class="byok-wizard">
          <div class="modal-header byok-modal-head">
            <h2 id="byok-modal-title" class="byok-title">${esc(t('byok.s1Title'))}</h2>
            <button type="button" class="btn-icon-ghost" id="byok-close-x" aria-label="${esc(t('byok.closeAria'))}">✕</button>
          </div>
          <div class="modal-content">
          ${renderStepsAndReason()}
          <ol class="byok-steps-list">
            <li>${t('byok.s1Li1Html')}</li>
            <li>${t('byok.s1Li2Html')}</li>
            <li>${t('byok.s1Li3Html')}</li>
          </ol>
          <div class="byok-callout">
            ${t('byok.s1CalloutHtml')}
          </div>
          <div class="row-actions byok-actions-between">
            <button type="button" class="btn" id="byok-cancel-btn">${esc(t('byok.cancel'))}</button>
            <div class="row-actions">
              <a href="https://aistudio.google.com/apikey" target="_blank" rel="noopener noreferrer" class="btn btn-secondary">${esc(t('byok.openAiStudio'))}</a>
              <button type="button" class="btn btn-primary" id="byok-next-btn">${esc(t('byok.haveKey'))}</button>
            </div>
          </div>
          </div>
        </div>
      `;
      body.querySelector('#byok-close-x')?.addEventListener('click', closeModal);
      body.querySelector('#byok-cancel-btn')?.addEventListener('click', closeModal);
      body.querySelector('#byok-next-btn')?.addEventListener('click', () => {
        step = 2;
        render();
      });
      setTimeout(() => body.querySelector('#byok-next-btn')?.focus(), 30);
      return;
    }

    if (step === 2) {
      body.innerHTML = `
        <div class="byok-wizard">
          <div class="modal-header byok-modal-head">
            <h2 id="byok-modal-title" class="byok-title">${esc(t('byok.s2Title'))}</h2>
            <button type="button" class="btn-icon-ghost" id="byok-close-x" aria-label="${esc(t('byok.closeAria'))}">✕</button>
          </div>
          <div class="modal-content">
          ${renderStepsAndReason()}
          <form id="byok-key-form">
            <label class="field">${esc(t('byok.s2FieldLabel'))}
              <div class="byok-key-row">
                <input type="password" id="byok-key-input" autocomplete="off" spellcheck="false" placeholder="AIza…" aria-describedby="byok-probe-status" required>
                <button type="button" class="btn btn-sm" id="byok-toggle-vis" aria-pressed="false" aria-label="${esc(t('byok.s2ShowAria'))}">${esc(t('byok.s2Show'))}</button>
              </div>
            </label>
            <p class="muted byok-hint">
              ${t('byok.s2HintHtml')}
            </p>
            <div id="byok-probe-status" class="byok-status-msg" role="status" aria-live="polite" hidden></div>
            <div class="row-actions byok-actions-between">
              <button type="button" class="btn" id="byok-back-btn">${esc(t('byok.back'))}</button>
              <button type="submit" class="btn btn-primary" id="byok-test-save-btn">${esc(t('byok.testConnect'))}</button>
            </div>
          </form>
          </div>
        </div>
      `;
      body.querySelector('#byok-close-x')?.addEventListener('click', closeModal);
      body.querySelector('#byok-back-btn')?.addEventListener('click', () => {
        abortInFlight();
        clearKeyInput(body);
        step = 1;
        render();
      });
      const input = body.querySelector('#byok-key-input');
      const toggleVis = body.querySelector('#byok-toggle-vis');
      toggleVis?.addEventListener('click', () => {
        if (!input) return;
        const show = input.type === 'password';
        input.type = show ? 'text' : 'password';
        toggleVis.textContent = show ? t('byok.s2Hide') : t('byok.s2Show');
        toggleVis.setAttribute('aria-pressed', show ? 'true' : 'false');
      });

      const statusBox = body.querySelector('#byok-probe-status');
      const submitBtn = body.querySelector('#byok-test-save-btn');
      const showStatus = (msg, kind = 'info') => {
        statusBox.hidden = false;
        statusBox.className = `byok-status-msg ${kind}`;
        statusBox.setAttribute('role', kind === 'error' ? 'alert' : 'status');
        statusBox.setAttribute('aria-live', kind === 'error' ? 'assertive' : 'polite');
        statusBox.textContent = msg;
        if (input) {
          if (kind === 'error') input.setAttribute('aria-invalid', 'true');
          else input.removeAttribute('aria-invalid');
        }
      };

      input?.addEventListener('input', () => {
        input.removeAttribute('aria-invalid');
      });

      body.querySelector('#byok-key-form')?.addEventListener('submit', async (e) => {
        e.preventDefault();
        if (saving) return;
        const key = String(input.value || '').trim();
        if (!/^AIza[A-Za-z0-9_-]{26,60}$/.test(key)) {
          showStatus(t('byok.invalidFormat'), 'error');
          input.focus();
          return;
        }
        saving = true;
        submitBtn.disabled = true;
        const controller = typeof AbortController !== 'undefined' ? new AbortController() : null;
        inFlightController = controller;
        const reqSignal = controller ? { signal: controller.signal } : {};
        showStatus(t('byok.probing'), 'info');
        try {
          const probe = await api('/api/settings/test-key', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ gemini_api_key: key }),
            ...reqSignal,
          });
          if (!isActive() || controller?.signal?.aborted) return;
          if (!probe || typeof probe !== 'object' || !probe.valid) {
            showStatus(probe?.message || t('byok.probeFailed'), 'error');
            return;
          }
          showStatus(t('byok.encrypting', { tier: probe.tier === 'paid' ? t('byok.tierPaidFull') : t('byok.tierFreeFull') }), 'info');
          await api('/api/settings', {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              gemini_api_key: key,
              verify_key: true,
            }),
            ...reqSignal,
          });
          if (!isActive() || controller?.signal?.aborted) return;
          clearKeyInput(body);
          const latest = await api('/api/settings', reqSignal);
          if (!isActive() || controller?.signal?.aborted) return;
          const safeLatest = (latest && typeof latest === 'object') ? latest : {};
          state.quota = safeLatest.quota || null;
          connectedResult = {
            ...probe,
            vision_model: safeLatest.vision_model || probe.recommended_vision_model,
          };
          step = 3;
          toast(t('byok.connectedToast'));
          render();
        } catch (err) {
          if (isAbortError(err) || !isActive() || controller?.signal?.aborted) return;
          showStatus(err?.message || t('byok.validateError'), 'error');
        } finally {
          if (inFlightController === controller) inFlightController = null;
          saving = false;
          if (submitBtn && isActive()) submitBtn.disabled = false;
        }
      });

      setTimeout(() => input?.focus(), 30);
      return;
    }

    const res = connectedResult || {};
    const tierBadge = res.tier === 'paid'
      ? `<span class="badge badge-read">${esc(t('byok.tierPaidFull'))}</span>`
      : `<span class="badge">${esc(t('byok.tierFreeFull'))}</span>`;
    body.innerHTML = `
      <div class="byok-wizard">
        <div class="modal-header byok-modal-head">
          <h2 id="byok-modal-title" class="byok-title">${esc(t('byok.s3Title'))}</h2>
          <button type="button" class="btn-icon-ghost" id="byok-close-x" aria-label="${esc(t('byok.closeAria'))}">✕</button>
        </div>
        <div class="modal-content">
        ${renderStepPills()}
        <div class="byok-card">
          <div class="byok-card-head">
            <strong>${esc(t('byok.fingerprint'))} <code>${esc(res.fingerprint || 'AIza…')}</code></strong>
            ${tierBadge}
          </div>
          <p class="muted byok-summary">
            ${tHtml('byok.s3SummaryHtml', { model: res.vision_model || 'gemini-4-helium' })}
          </p>
        </div>
        ${res.tier === 'free' ? `
          <div class="byok-callout">
            ${t('byok.s3FreeCalloutHtml')}
          </div>
        ` : ''}
        <div class="row-actions byok-actions-end">
          <button type="button" class="btn btn-primary" id="byok-done-btn">${esc(t('byok.done'))}</button>
        </div>
        </div>
      </div>
    `;
    const finish = () => {
      closeModal();
      notifyConnectedOnce();
    };
    body.querySelector('#byok-close-x')?.addEventListener('click', finish);
    body.querySelector('#byok-done-btn')?.addEventListener('click', finish);
    setTimeout(() => body.querySelector('#byok-done-btn')?.focus(), 30);
  };

  function renderStepsAndReason() {
    return renderStepPills() + renderReasonBanner();
  }

  render();
  if (!modal.open) {
    modal.showModal();
  }
}
