import { api, esc, safeColor, safeHttpUrl, url, state, toast, navigate, resizeImageForUpload, handleAIError, isAbortError, confirmDialog, withSubmitLock } from '../app.js';
import { openByokWizard, renderQuotaPill } from '../byok_wizard.js';
import { isDemoMode } from '../auth.js';
import { t, tHtml, tItemType, tConfidence, tScanStatus } from '../i18n.js';

let activeCandidateId = '';
let spineRotationDeg = 90;
let keyHandler = null;
let reviewMode = ''; // 'guided' | 'batch'
let lastSessionForMode = '';
let selectedBatchIds = new Set();

function formatRouteLabel(route) {
  switch (route) {
    case 'decision_single_shelf': return t('scan.routeSingleShelf');
    case 'decision_multi_tier': return t('scan.routeMultiTier');
    case 'decision_fast_shelf': return t('scan.routeFastShelf');
    case 'single_item': return t('scan.routeSingleItem');
    case 'layout_fallback': return t('scan.routeLayoutFallback');
    default: return route || t('scan.routeStandard');
  }
}

function formatModelShort(model) {
  if (!model) return 'Neon';
  if (model.includes('helium')) return 'Helium';
  if (model.includes('neon')) return 'Neon';
  if (model.includes('hydrogen')) return 'Hydrogen';
  if (model.includes('carbon')) return 'Carbon';
  return model;
}

function formatMediaLabel(media) {
  switch (media) {
    case 'franco_belgian_bd': return t('scan.mediaBD');
    case 'manga': return t('scan.mediaManga');
    case 'novels_nonfiction': return t('scan.mediaBooks');
    case 'mixed': return t('scan.mediaMixed');
    default: return '';
  }
}

function renderTriageSummaryLine(triage) {
  if (!triage || !triage.model) return '';
  const parts = [`⚡ ${triage.latency_ms}ms`, formatRouteLabel(triage.route)];
  if (triage.tile_count > 0) {
    parts.push(`${triage.tile_count} ${triage.tile_count === 1 ? t('scan.tileSingular') : t('scan.tilePlural')}`);
  }
  if (triage.reader_model) parts.push(formatModelShort(triage.reader_model));
  return `<div class="muted" style="font-size:0.72rem;margin-top:0.15rem;">${esc(parts.join(' · '))}</div>`;
}

function isSuboptimalGeometry(sess, triage) {
  const w = Number(sess?.image_width || 0);
  const h = Number(sess?.image_height || 0);
  if (w <= 0 || h <= 0) return false;
  if (w < 900) return true;
  if (h > w * 1.15 && (triage?.shelf_tiers >= 2 || triage?.route === 'decision_multi_tier' || triage?.shot_type === 'multi_shelf_bookcase')) {
    return true;
  }
  return false;
}

function renderTriageStrip(triage, sess) {
  if (!triage || !triage.model) return '';
  const pills = [];
  pills.push(`<span class="triage-pill accent">${esc(t('scan.triagePass0', { ms: triage.latency_ms, tokens: triage.output_tokens || 0 }))}</span>`);
  pills.push(`<span class="triage-pill">${esc(formatRouteLabel(triage.route))}</span>`);
  if (triage.skipped_pass1) {
    pills.push(`<span class="triage-pill fast">${esc(t('scan.pass1Skipped'))}</span>`);
  }
  const readerShort = formatModelShort(triage.reader_model);
  if (triage.tile_count > 0) {
    pills.push(`<span class="triage-pill">${esc(triage.tile_count)} ${esc(triage.tile_count === 1 ? t('scan.tileSingular') : t('scan.tilePlural'))} · ${esc(readerShort)}</span>`);
  } else if (triage.reader_model) {
    pills.push(`<span class="triage-pill">${esc(readerShort)}</span>`);
  }
  if (sess && sess.image_width > 0 && sess.image_height > 0) {
    const dimCls = isSuboptimalGeometry(sess, triage) ? 'triage-pill warn' : 'triage-pill';
    pills.push(`<span class="${dimCls}">${esc(t('scan.triageDims', { w: sess.image_width, h: sess.image_height }))}</span>`);
  }
  const media = formatMediaLabel(triage.primary_media);
  if (media) pills.push(`<span class="triage-pill">${esc(media)}</span>`);
  if (triage.has_foliage >= 0.60) pills.push(`<span class="triage-pill warn">${esc(t('scan.flagFoliage'))}</span>`);
  if (triage.has_glare >= 0.45) pills.push(`<span class="triage-pill warn">${esc(t('scan.flagGlare'))}</span>`);
  if (triage.has_narrow_spines >= 0.65) pills.push(`<span class="triage-pill">${esc(t('scan.flagNarrowSpines'))}</span>`);
  if (triage.has_clutter >= 0.60) pills.push(`<span class="triage-pill">${esc(t('scan.flagClutter'))}</span>`);
  return `<div class="triage-strip" role="region" aria-label="${esc(t('scan.triageStripAria'))}">${pills.join('')}</div>`;
}

function renderCaptureCoaching(sess) {
  const triage = sess?.triage;
  const tips = [];
  if (isSuboptimalGeometry(sess, triage)) {
    tips.push({
      title: t('scan.coachGeometryTitle', { w: sess.image_width, h: sess.image_height }),
      body: t('scan.coachGeometryBody'),
    });
  }
  if (triage?.has_foliage >= 0.60) {
    tips.push({
      title: t('scan.coachFoliageTitle'),
      body: t('scan.coachFoliageBody'),
    });
  }
  if (triage?.has_glare >= 0.45) {
    tips.push({
      title: t('scan.coachGlareTitle'),
      body: t('scan.coachGlareBody'),
    });
  }
  if (!tips.length) return '';
  return `
    <div class="capture-coach" role="note">
      <div class="capture-coach-items">
        ${tips.map((tip) => `
          <div class="capture-coach-item">
            <strong>${esc(tip.title)}</strong>
            <span>${esc(tip.body)}</span>
          </div>
        `).join('')}
      </div>
      <button type="button" class="btn btn-sm" id="btn-coach-reshoot">${esc(t('scan.coachReshootBtn'))}</button>
    </div>
  `;
}

export async function renderScan(container, sessionId, signal) {
  if (keyHandler) {
    document.removeEventListener('keydown', keyHandler);
    keyHandler = null;
  }
  if (signal) {
    if (signal.aborted) return;
    signal.addEventListener('abort', () => {
      if (keyHandler) {
        document.removeEventListener('keydown', keyHandler);
        keyHandler = null;
      }
    }, { once: true });
  }

  if (!sessionId) {
    await renderUploadView(container, signal);
    return;
  }

  let sess;
  try {
    sess = await api('/api/scans/' + encodeURIComponent(sessionId), signal ? { signal } : {});
  } catch (err) {
    if (isAbortError(err) || signal?.aborted) return;
    toast(err.message, true);
    state.activeScanId = '';
    await renderUploadView(container, signal);
    return;
  }
  if (signal?.aborted) return;

  if (lastSessionForMode !== sess.id) {
    lastSessionForMode = sess.id;
    const cands = sess.candidates || [];
    reviewMode = cands.length >= 8 ? 'batch' : 'guided';
    selectedBatchIds = new Set(cands.filter((c) => c.status === 'pending').map((c) => c.id));
  }

  renderReviewWorkspace(container, sess);
}

async function renderUploadView(container, signal) {
  const reqOpts = signal ? { signal } : {};
  let scansResp;
  let settings;
  try {
    [scansResp, settings] = await Promise.all([
      api('/api/scans', reqOpts),
      api('/api/settings', reqOpts),
    ]);
  } catch (err) {
    if (isAbortError(err) || signal?.aborted) return;
    throw err;
  }
  if (signal?.aborted) return;
  const scans = scansResp.scans || [];
  const quota = settings.quota || {};
  state.quota = quota;

  const hasAI = Boolean(settings.has_api_key || quota.server_key_available || quota.has_user_key);
  const demo = isDemoMode();
  const needsSetup = !demo && (!hasAI || quota.user_key_status === 'invalid' || (!quota.has_user_key && !quota.unlimited && quota.server_key_available && quota.starter_scans_limit > 0 && quota.starter_scans_used >= quota.starter_scans_limit));

  container.innerHTML = `
    <div class="scan-landing-grid">
      <section class="panel">
        <div style="display:flex;flex-wrap:wrap;justify-content:space-between;align-items:center;gap:0.5rem;margin-bottom:0.5rem;">
          <h2 style="margin:0;">${esc(t('scan.landingTitle'))}</h2>
          <div style="display:flex;align-items:center;gap:0.45rem;flex-wrap:wrap;">
            ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : renderQuotaPill(quota)}
            ${!demo && ((!quota.has_user_key && !(quota.unlimited && quota.server_key_available)) || quota.user_key_status === 'invalid') ? `
              <button type="button" class="btn btn-sm btn-secondary" id="scan-btn-byok">
                ${esc(quota.user_key_status === 'invalid' ? t('voice.fixKey') : t('voice.connectKey'))}
              </button>
            ` : ''}
          </div>
        </div>
        <p class="muted">${esc(demo ? t('demo.readOnlyError') : t('scan.landingDesc'))}</p>

        ${needsSetup ? `
          <div class="byok-banner ${quota.user_key_status === 'invalid' ? 'danger' : 'warn'}">
            <div>
              <strong>${esc(quota.user_key_status === 'invalid' ? t('scan.keyRejected') : t('scan.keyRequired'))}</strong>
              <span style="margin-left:0.35rem;">${esc(t('scan.connectKeyShort'))}</span>
            </div>
            <button type="button" class="btn btn-sm btn-primary" id="scan-banner-byok">${esc(t('scan.guidedSetup'))}</button>
          </div>
        ` : ''}

        <div class="capture-guide">
          <div class="capture-guide-head">
            <svg class="capture-guide-icon" width="24" height="18" viewBox="0 0 24 18" fill="none" stroke="currentColor" stroke-width="1.6" aria-hidden="true">
              <rect x="1" y="1" width="22" height="16" rx="2.5"></rect>
              <path d="M5 13V5M8.5 13V4.5M12 13V6M15.5 13V5M19 13V5.5" stroke-linecap="round"></path>
            </svg>
            <strong>${esc(t('scan.guideTitle'))}</strong>
          </div>
          <ul class="capture-guide-list">
            <li>${esc(t('scan.guideRuleLandscape'))}</li>
            <li>${esc(t('scan.guideRuleWidth'))}</li>
            <li>${esc(t('scan.guideRuleClear'))}</li>
          </ul>
          <details class="capture-guide-details">
            <summary>${esc(t('scan.guideDetailsSummary'))}</summary>
            <p>${esc(t('scan.guideDetailsBody'))}</p>
          </details>
        </div>

        ${demo ? `
          <div class="dropzone" style="opacity:0.78;cursor:default;">
            <p style="margin:0 0 0.45rem;font-weight:700;">${esc(t('demo.readOnlyBadge'))}</p>
            <p class="muted" style="margin:0;font-size:0.84rem;">${esc(t('demo.readOnlyError'))}</p>
          </div>
        ` : `<div class="form-grid" style="margin-bottom:0.9rem;">
          <label class="field">${esc(t('scan.fieldMode'))}
            <select id="scan-mode-select">
              <option value="full_shelf" selected>${esc(t('scan.modeFullShelf'))}</option>
              <option value="single_shelf">${esc(t('scan.modeSingleShelf'))}</option>
            </select>
          </label>
          <label class="field">${esc(t('scan.fieldDefaultLoc'))}
            <select id="scan-loc-select">
              <option value="">${esc(t('scan.assignLater'))}</option>
              ${state.locations.map((l) => `<option value="${esc(l.id)}">${esc(l.path)}</option>`).join('')}
            </select>
          </label>
        </div>

        <div id="scan-dropzone" class="dropzone" role="button" tabindex="0" aria-label="${esc(t('scan.dropzoneAria'))}">
          <p style="margin:0 0 0.45rem;font-weight:700;">${esc(t('scan.dropTitle'))}</p>
          <p class="muted" style="margin:0 0 0.95rem;font-size:0.82rem;">${esc(t('scan.dropSubtitle'))}</p>
          <div class="row-actions" style="justify-content:center;">
            <label class="btn btn-primary" style="cursor:pointer;">
              ${esc(t('scan.takePhoto'))}
              <input type="file" id="scan-camera-input" class="sr-only" accept="image/*" capture="environment">
            </label>
            <label class="btn btn-blue" style="cursor:pointer;">
              ${esc(t('scan.choosePhotos'))}
              <input type="file" id="scan-batch-input" class="sr-only" accept="image/*" multiple>
            </label>
          </div>
        </div>`}

        <div id="scan-progress" role="status" aria-live="polite" style="display:none;margin-top:0.9rem;padding:0.85rem;border-radius:10px;background:var(--primary-soft);color:var(--primary);font-weight:600;">
          ${esc(t('scan.progressInit'))}
        </div>
        <div id="scan-error-box" class="byok-banner danger" role="alert" hidden style="margin-top:0.9rem;margin-bottom:0;"></div>
      </section>

      <section class="panel">
        <h3 style="margin-top:0;">${esc(t('scan.recentTitle'))}</h3>
        ${scans.length === 0 ? `<p class="muted">${esc(t('scan.noScans'))}</p>` : `
          <div style="display:flex;flex-direction:column;gap:0.6rem;">
            ${scans.map((sc) => `
              <div style="display:flex;flex-wrap:wrap;justify-content:space-between;align-items:center;gap:0.6rem;padding:0.6rem;border:1px solid var(--border);border-radius:10px;">
                <div style="min-width:0;">
                  <div style="font-weight:700;font-size:0.88rem;">
                    ${esc(t('scan.recentDetected', { count: sc.total_candidates }))} · <span class="badge">${esc(tScanStatus(sc.status))}</span>
                  </div>
                  <div class="muted" style="font-size:0.76rem;">
                    ${esc(t('scan.recentStats', { confirmed: sc.confirmed_count, skipped: sc.skipped_count, pending: sc.pending_count }))}
                  </div>
                  ${renderTriageSummaryLine(sc.triage)}
                </div>
                <div class="row-actions">
                  <button type="button" class="btn btn-sm btn-primary" data-resume-scan="${esc(sc.id)}" aria-label="${esc((sc.pending_count > 0 ? t('scan.resumeBtn') : t('scan.openBtn')) + ': ' + t('scan.recentDetected', { count: sc.total_candidates }))}">
                    ${esc(sc.pending_count > 0 ? t('scan.resumeBtn') : t('scan.openBtn'))}
                  </button>
                  ${demo ? '' : `<button type="button" class="btn btn-sm btn-danger" data-del-scan="${esc(sc.id)}" aria-label="${esc(t('scan.deleteBtn') + ': ' + t('scan.recentDetected', { count: sc.total_candidates }))}">${esc(t('scan.deleteBtn'))}</button>`}
                </div>
              </div>
            `).join('')}
          </div>
        `}
      </section>
    </div>
  `;

  const dz = document.getElementById('scan-dropzone');
  const cameraInput = document.getElementById('scan-camera-input');
  const batchInput = document.getElementById('scan-batch-input');

  const submitFiles = async (fileList) => {
    const files = Array.from(fileList || []).filter((f) => f && f.type.startsWith('image/'));
    if (!files.length) return;
    const scanMode = document.getElementById('scan-mode-select').value || 'full_shelf';
    const maxDim = scanMode === 'full_shelf' ? 3400 : 2560;
    const locationID = document.getElementById('scan-loc-select').value;
    const prog = document.getElementById('scan-progress');
    const errBox = document.getElementById('scan-error-box');
    if (errBox) {
      errBox.hidden = true;
      errBox.textContent = '';
    }
    prog.style.display = 'block';

    const createdSessions = [];
    let warnedPortrait = false;
    try {
      for (let i = 0; i < files.length; i++) {
        prog.textContent = files.length > 1
          ? t('scan.progressBatch', { idx: i + 1, total: files.length })
          : t('scan.progressSingle', { mode: scanMode === 'full_shelf' ? t('scan.modeLabelFull') : t('scan.modeLabelSingle') });

        const { blob, width, height } = await resizeImageForUpload(files[i], maxDim);
        if (!warnedPortrait && (width < 900 || height > width * 1.15)) {
          warnedPortrait = true;
          toast(t('scan.portraitHintToast', { w: width, h: height }));
        }
        const fd = new FormData();
        fd.append('image', blob, `shelf-${i + 1}.jpg`);
        fd.append('width', String(width));
        fd.append('height', String(height));
        fd.append('location_id', locationID);
        fd.append('scan_mode', scanMode);

        const sess = await api('/api/scans', { method: 'POST', body: fd });
        createdSessions.push(sess);
      }

      const totalFound = createdSessions.reduce((acc, s) => acc + (s.total_candidates || 0), 0);
      toast(
        createdSessions.length > 1
          ? t('scan.batchCompleteToast', { photos: createdSessions.length, spines: totalFound })
          : t('scan.detectedToast', { spines: totalFound })
      );
      const first = createdSessions[0];
      state.activeScanId = first.id;
      activeCandidateId = '';
      lastSessionForMode = '';
      navigate('#/scan/' + first.id);
    } catch (err) {
      prog.style.display = 'none';
      if (errBox) {
        errBox.hidden = false;
        errBox.textContent = err?.message || t('app.requestFailed');
      }
      handleAIError(err, () => renderUploadView(container));
    }
  };

  const openWizardForScan = () => {
    const r = quota.user_key_status === 'invalid'
      ? 'USER_KEY_INVALID'
      : (!quota.has_user_key && !quota.unlimited && quota.starter_scans_limit > 0 && quota.starter_scans_used >= quota.starter_scans_limit ? 'STARTER_QUOTA_EXCEEDED' : '');
    openByokWizard({ reason: r, onConnected: () => renderUploadView(container) });
  };
  document.getElementById('scan-btn-byok')?.addEventListener('click', openWizardForScan);
  document.getElementById('scan-banner-byok')?.addEventListener('click', openWizardForScan);

  cameraInput.addEventListener('change', (e) => submitFiles(e.target.files));
  batchInput.addEventListener('change', (e) => submitFiles(e.target.files));
  dz.addEventListener('keydown', (e) => {
    if (e.target === dz && (e.key === 'Enter' || e.key === ' ')) {
      e.preventDefault();
      batchInput.click();
    }
  });
  dz.addEventListener('dragover', (e) => {
    e.preventDefault();
    dz.classList.add('dragover');
  });
  dz.addEventListener('dragleave', () => dz.classList.remove('dragover'));
  dz.addEventListener('drop', (e) => {
    e.preventDefault();
    dz.classList.remove('dragover');
    if (e.dataTransfer.files && e.dataTransfer.files.length) {
      submitFiles(e.dataTransfer.files);
    }
  });

  container.querySelectorAll('[data-resume-scan]').forEach((btn) => {
    btn.addEventListener('click', () => {
      activeCandidateId = '';
      lastSessionForMode = '';
      navigate('#/scan/' + btn.dataset.resumeScan);
    });
  });

  container.querySelectorAll('[data-del-scan]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const ok = await confirmDialog({
        title: t('scan.confirmDeleteTitle'),
        message: t('scan.confirmDeleteBody'),
        confirmLabel: t('scan.deleteBtn'),
      });
      if (!ok) return;
      await withSubmitLock(btn, async () => {
        try {
          await api('/api/scans/' + encodeURIComponent(btn.dataset.delScan), { method: 'DELETE' });
          toast(t('scan.deletedToast'));
          renderUploadView(container, signal);
        } catch (err) {
          toast(err.message, true);
        }
      });
    });
  });
}

function renderReviewWorkspace(container, sess) {
  if (keyHandler) {
    document.removeEventListener('keydown', keyHandler);
    keyHandler = null;
  }

  const cands = sess.candidates || [];
  if (!cands.length) {
    container.innerHTML = `
      <div class="panel empty-state">
        <h3>${esc(t('scan.noSpinesTitle'))}</h3>
        <p>${esc(sess.error_message || t('scan.noSpinesHint'))}</p>
        <div class="row-actions" style="justify-content:center;margin-top:1rem;">
          <button type="button" class="btn btn-primary" id="btn-scan-another">${esc(t('scan.uploadAnother'))}</button>
        </div>
      </div>
    `;
    document.getElementById('btn-scan-another').addEventListener('click', () => {
      state.activeScanId = '';
      lastSessionForMode = '';
      navigate('#/scan');
    });
    return;
  }

  let currentIdx = cands.findIndex((c) => c.id === activeCandidateId);
  if (currentIdx === -1) {
    currentIdx = cands.findIndex((c) => c.status === 'pending');
  }
  if (currentIdx === -1) {
    currentIdx = 0;
  }
  const cand = cands[currentIdx];
  activeCandidateId = cand.id;

  const doneCount = sess.confirmed_count + sess.skipped_count;
  const pct = sess.total_candidates > 0 ? Math.round((doneCount / sess.total_candidates) * 100) : 0;

  container.innerHTML = `
    <div style="display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:0.7rem;margin-bottom:0.85rem;">
      <div>
        <h2 style="margin:0;">${esc(reviewMode === 'batch' ? t('scan.workspaceBatchTitle') : t('scan.workspaceGuidedTitle'))}</h2>
        <div class="muted" style="font-size:0.82rem;">
          ${reviewMode === 'batch'
            ? tHtml('scan.workspaceBatchCount', { total: cands.length })
            : tHtml('scan.workspaceBookOf', { current: currentIdx + 1, total: cands.length })}
          · <span style="color:var(--success);font-weight:600;">${esc(t('scan.workspaceConfirmed', { count: sess.confirmed_count }))}</span>
          · <span>${esc(t('scan.workspaceSkipped', { count: sess.skipped_count }))}</span>
          · <span style="color:var(--accent);font-weight:600;">${esc(t('scan.workspaceRemaining', { count: sess.pending_count }))}</span>
        </div>
      </div>
      <div class="row-actions">
        <div class="mode-tabs" role="tablist" aria-label="${esc(t('scan.modeTabsAria'))}">
          <button type="button" class="mode-tab ${reviewMode === 'guided' ? 'active' : ''}" role="tab" aria-selected="${reviewMode === 'guided' ? 'true' : 'false'}" data-set-mode="guided">${esc(t('scan.modeGuidedTab'))}</button>
          <button type="button" class="mode-tab ${reviewMode === 'batch' ? 'active' : ''}" role="tab" aria-selected="${reviewMode === 'batch' ? 'true' : 'false'}" data-set-mode="batch">${esc(t('scan.modeBatchTab'))}</button>
        </div>
        ${isDemoMode()
          ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>`
          : `<button type="button" class="btn btn-sm" id="btn-add-missed">${esc(t('scan.addMissedBtn'))}</button>`}
        <button type="button" class="btn btn-sm" id="btn-new-scan">${esc(t('scan.newScanBtn'))}</button>
        <a href="#/collection" class="btn btn-sm btn-primary">${esc(t('scan.doneBtn'))}</a>
      </div>
    </div>

    <div class="progress-track" role="progressbar" aria-label="${esc(reviewMode === 'batch' ? t('scan.workspaceBatchTitle') : t('scan.workspaceGuidedTitle'))}" aria-valuenow="${pct}" aria-valuemin="0" aria-valuemax="100" style="margin-bottom:0.65rem;"><div class="progress-fill" style="width:${pct}%"></div></div>
    ${renderTriageStrip(sess.triage, sess)}
    ${renderCaptureCoaching(sess)}

    <div class="scan-workspace">
      <div class="panel" style="padding:0.75rem;">
        <div class="shelf-stage">
          <img id="shelf-photo-img" src="${esc(url(sess.image_url))}" alt="${esc(t('scan.stageAlt'))}" ${sess.image_width > 0 && sess.image_height > 0 ? `width="${Number(sess.image_width)}" height="${Number(sess.image_height)}" style="aspect-ratio:${Number(sess.image_width)}/${Number(sess.image_height)};"` : ''} decoding="async">
          <svg class="shelf-overlay" viewBox="0 0 1000 1000" preserveAspectRatio="none" role="group" aria-label="${esc(t('scan.stageAlt'))}">
            ${cands.map((c, idx) => {
              const x = Number(c.box_xmin) || 0;
              const y = Number(c.box_ymin) || 0;
              const w = Math.max(8, (Number(c.box_xmax) || 0) - x);
              const h = Math.max(8, (Number(c.box_ymax) || 0) - y);
              const isActive = reviewMode === 'guided' && c.id === cand.id;
              const cls = `spine-box ${esc(c.status)} ${isActive ? 'active' : ''}`;
              return `
                <g class="spine-box-group" data-pick-cand="${esc(c.id)}" role="button" tabindex="0" aria-label="${esc(t('scan.spineOverlayAria', { num: idx + 1, title: c.title }))}" aria-pressed="${isActive ? 'true' : 'false'}" style="cursor:pointer;">
                  <rect class="${cls}" x="${x}" y="${y}" width="${w}" height="${h}" rx="4"></rect>
                  <rect x="${x}" y="${Math.max(0, y - 22)}" width="28" height="22" rx="4" fill="${isActive ? '#2563eb' : (c.status === 'confirmed' ? '#16a34a' : '#18181b')}"></rect>
                  <text x="${x + 14}" y="${Math.max(15, y - 6)}" text-anchor="middle" fill="#fff" font-size="14" font-weight="bold">${idx + 1}</text>
                </g>
              `;
            }).join('')}
          </svg>
        </div>

        <div style="display:flex;flex-wrap:wrap;gap:0.3rem;margin-top:0.7rem;">
          ${cands.map((c, idx) => {
            const isActive = reviewMode === 'guided' && c.id === cand.id;
            return `
              <button type="button" class="btn btn-sm ${isActive ? 'btn-blue' : ''}" data-pick-cand="${esc(c.id)}" aria-pressed="${isActive ? 'true' : 'false'}"
                style="${c.status === 'confirmed' ? 'border-color:var(--success);color:var(--success);' : (c.status === 'skipped' ? 'opacity:0.5;' : '')}">
                #${idx + 1} ${c.status === 'confirmed' ? '✓' : (c.status === 'skipped' ? '—' : '')}
              </button>
            `;
          }).join('')}
        </div>
      </div>

      <div class="panel" id="review-right-pane">
        ${reviewMode === 'batch' ? renderBatchPaneHTML(sess, cands) : renderGuidedPaneHTML(sess, cands, cand, currentIdx)}
      </div>
    </div>

    <dialog id="missed-spine-modal" class="sheet-modal confirm-modal" aria-labelledby="missed-spine-title">
      <div class="modal-header">
        <h2 id="missed-spine-title">${esc(t('scan.missedModalTitle'))}</h2>
        <button type="button" class="btn-icon-ghost" id="btn-close-missed-modal" aria-label="${esc(t('byok.closeAria'))}">✕</button>
      </div>
      <div class="modal-content">
        <form id="missed-spine-form" class="form-grid">
          <label class="field full">${esc(t('scan.fieldTitleReq'))}
            <input type="text" name="title" placeholder="${esc(t('scan.addMissedPrompt'))}" required>
          </label>
          <label class="field">${esc(t('scan.fieldSeries'))}
            <input type="text" name="series_name" placeholder="${esc(t('scan.seriesPlaceholder'))}">
          </label>
          <label class="field">${esc(t('scan.fieldVolume'))}
            <input type="text" name="volume_number" placeholder="${esc(t('scan.volumePlaceholder'))}">
          </label>
          <label class="field">${esc(t('scan.fieldAuthors'))}
            <input type="text" name="authors">
          </label>
          <label class="field">${esc(t('scan.fieldType'))}
            <select name="item_type">
              ${['book', 'comic', 'manga', 'graphic_novel', 'magazine'].map((tp) => `<option value="${tp}">${esc(tItemType(tp))}</option>`).join('')}
            </select>
          </label>
          <div class="full row-actions" style="justify-content:flex-end;margin-top:0.35rem;">
            <button type="button" class="btn" id="btn-cancel-missed-modal">${esc(t('byok.cancel'))}</button>
            <button type="submit" class="btn btn-primary">${esc(t('scan.missedSubmitBtn'))}</button>
          </div>
        </form>
      </div>
    </dialog>
  `;

  container.querySelectorAll('[data-set-mode]').forEach((btn) => {
    btn.addEventListener('click', () => {
      reviewMode = btn.dataset.setMode;
      renderReviewWorkspace(container, sess);
    });
  });

  const pickCandidate = (candId) => {
    activeCandidateId = candId;
    reviewMode = 'guided';
    renderReviewWorkspace(container, sess);
  };

  container.querySelectorAll('[data-pick-cand]').forEach((el) => {
    el.addEventListener('click', () => pickCandidate(el.dataset.pickCand));
    el.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') {
        e.preventDefault();
        pickCandidate(el.dataset.pickCand);
      }
    });
  });

  const startNewScan = () => {
    state.activeScanId = '';
    activeCandidateId = '';
    lastSessionForMode = '';
    navigate('#/scan');
  };
  document.getElementById('btn-new-scan').addEventListener('click', startNewScan);
  document.getElementById('btn-coach-reshoot')?.addEventListener('click', startNewScan);

  const missedModal = document.getElementById('missed-spine-modal');
  const missedForm = document.getElementById('missed-spine-form');
  let missedOpenerEl = null;
  const closeMissedModal = () => {
    try {
      if (missedModal?.open) missedModal.close();
    } catch {
      // ignore
    }
  };
  missedModal?.addEventListener('close', () => {
    if (missedOpenerEl && missedOpenerEl.isConnected) missedOpenerEl.focus();
    missedOpenerEl = null;
  });
  document.getElementById('btn-close-missed-modal')?.addEventListener('click', closeMissedModal);
  document.getElementById('btn-cancel-missed-modal')?.addEventListener('click', closeMissedModal);
  missedModal?.addEventListener('click', (e) => {
    if (e.target === missedModal) closeMissedModal();
  });

  document.getElementById('btn-add-missed')?.addEventListener('click', (e) => {
    if (!missedModal || !missedForm) return;
    missedOpenerEl = e.currentTarget instanceof HTMLElement ? e.currentTarget : null;
    missedForm.reset();
    if (!missedModal.open) missedModal.showModal();
    missedForm.querySelector('input[name="title"]')?.focus();
  });

  missedForm?.addEventListener('submit', (e) => {
    e.preventDefault();
    withSubmitLock(missedForm, async () => {
      const fd = new FormData(missedForm);
      const title = String(fd.get('title') || '').trim();
      if (!title) return;
      try {
        const res = await api(`/api/scans/${encodeURIComponent(sess.id)}/candidates`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            title,
            series_name: String(fd.get('series_name') || '').trim(),
            volume_number: String(fd.get('volume_number') || '').trim(),
            authors: String(fd.get('authors') || '').trim(),
            item_type: String(fd.get('item_type') || 'book'),
          }),
        });
        closeMissedModal();
        activeCandidateId = res.candidate.id;
        selectedBatchIds.add(res.candidate.id);
        renderReviewWorkspace(container, res.session);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  if (reviewMode === 'batch') {
    wireBatchPaneEvents(container, sess, cands);
  } else {
    wireGuidedPaneEvents(container, sess, cands, cand, currentIdx);
  }
}

function renderBatchPaneHTML(sess, cands) {
  const pendingCands = cands.filter((c) => c.status === 'pending');
  const highPendingCount = pendingCands.filter((c) => c.confidence === 'high').length;
  const selectedPending = pendingCands.filter((c) => selectedBatchIds.has(c.id));

  const demo = isDemoMode();
  return `
    <div class="batch-toolbar">
      <div style="display:flex;flex-wrap:wrap;gap:0.4rem;align-items:center;justify-content:space-between;">
        <div class="pill-bar">
          <button type="button" class="pill" id="btn-sel-all" ${demo ? 'disabled' : ''}>${esc(t('scan.batchAllPending', { count: pendingCands.length }))}</button>
          <button type="button" class="pill" id="btn-sel-high" ${demo ? 'disabled' : ''}>${esc(t('scan.batchHighConf', { count: highPendingCount }))}</button>
          <button type="button" class="pill" id="btn-sel-none" ${demo ? 'disabled' : ''}>${esc(t('scan.batchClear'))}</button>
        </div>
        <select id="batch-loc-select" style="width:auto;min-width:170px;" aria-label="${esc(t('scan.batchLocAria'))}" ${demo ? 'disabled' : ''}>
          <option value="">${esc(t('scan.batchDefaultLoc'))}</option>
          ${state.locations.map((l) => `<option value="${esc(l.id)}" ${sess.default_location_id === l.id ? 'selected' : ''}>${esc(l.path)}</option>`).join('')}
        </select>
      </div>

      ${demo ? `<p class="muted" style="margin:0.5rem 0 0;font-size:0.8rem;">${esc(t('demo.readOnlyError'))}</p>` : `
      <div class="row-actions" style="margin-top:0.6rem;">
        <button type="button" class="btn btn-primary" id="btn-confirm-high" ${highPendingCount === 0 ? 'disabled' : ''}>
          ${esc(t('scan.batchConfirmHigh', { count: highPendingCount }))}
        </button>
        <button type="button" class="btn btn-blue" id="btn-confirm-selected" ${selectedPending.length === 0 ? 'disabled' : ''}>
          ${esc(t('scan.batchConfirmSel', { count: selectedPending.length }))}
        </button>
        <button type="button" class="btn" id="btn-skip-selected" ${selectedPending.length === 0 ? 'disabled' : ''}>
          ${esc(t('scan.batchSkipSel'))}
        </button>
      </div>`}
    </div>

    <div class="batch-list">
      ${cands.map((c, idx) => {
        const isPending = c.status === 'pending';
        const checked = isPending && selectedBatchIds.has(c.id);
        return `
          <div class="batch-row ${c.status !== 'pending' ? 'is-' + esc(c.status) : ''}">
            <label class="batch-check">
              <input type="checkbox" data-batch-check="${esc(c.id)}" aria-label="#${idx + 1} ${esc(c.title)}" ${checked ? 'checked' : ''} ${!isPending ? 'disabled' : ''}>
              <span class="batch-pos">#${idx + 1}</span>
            </label>
            <div class="batch-info">
              <div class="batch-title">${esc(c.title)}</div>
              <div class="muted" style="font-size:0.78rem;">
                ${c.series_name ? `<strong>${esc(c.series_name)}${c.volume_number ? ' #' + esc(c.volume_number) : ''}</strong> · ` : ''}
                ${esc(c.authors || c.illustrators || c.publisher || tItemType(c.item_type))}
                ${c.language ? ` · ${esc(c.language)}` : ''}
              </div>
              ${c.raw_spine_text && c.confidence === 'low' ? `<div class="muted" style="font-size:0.73rem;">OCR: "${esc(c.raw_spine_text)}"</div>` : ''}
            </div>
            <div class="batch-actions">
              <span class="badge conf-${esc(c.confidence)}">${esc(tConfidence(c.confidence))}</span>
              ${c.status !== 'pending' ? `<span class="badge badge-${c.status === 'confirmed' ? 'read' : ''}">${esc(tScanStatus(c.status))}</span>` : ''}
              <button type="button" class="btn btn-sm" data-edit-cand="${esc(c.id)}" aria-label="${esc(t('scan.batchEditBtn') + ': ' + c.title)}">${esc(t('scan.batchEditBtn'))}</button>
            </div>
          </div>
        `;
      }).join('')}
    </div>
  `;
}

function wireBatchPaneEvents(container, sess, cands) {
  const pendingIds = cands.filter((c) => c.status === 'pending').map((c) => c.id);
  const confirmSelBtn = document.getElementById('btn-confirm-selected');
  const skipSelBtn = document.getElementById('btn-skip-selected');
  const checkboxes = Array.from(container.querySelectorAll('[data-batch-check]'));

  const updateBatchSelectionUI = (syncCheckboxes = false) => {
    const selectedCount = pendingIds.filter((id) => selectedBatchIds.has(id)).length;
    if (confirmSelBtn) {
      confirmSelBtn.textContent = t('scan.batchConfirmSel', { count: selectedCount });
      confirmSelBtn.disabled = selectedCount === 0;
    }
    if (skipSelBtn) {
      skipSelBtn.disabled = selectedCount === 0;
    }
    if (syncCheckboxes) {
      checkboxes.forEach((cb) => {
        if (!cb.disabled) {
          cb.checked = selectedBatchIds.has(cb.dataset.batchCheck);
        }
      });
    }
  };

  checkboxes.forEach((cb) => {
    cb.addEventListener('change', () => {
      if (cb.checked) selectedBatchIds.add(cb.dataset.batchCheck);
      else selectedBatchIds.delete(cb.dataset.batchCheck);
      updateBatchSelectionUI(false);
    });
  });

  document.getElementById('btn-sel-all')?.addEventListener('click', () => {
    selectedBatchIds = new Set(pendingIds);
    updateBatchSelectionUI(true);
  });

  document.getElementById('btn-sel-high')?.addEventListener('click', () => {
    selectedBatchIds = new Set(cands.filter((c) => c.status === 'pending' && c.confidence === 'high').map((c) => c.id));
    updateBatchSelectionUI(true);
  });

  document.getElementById('btn-sel-none')?.addEventListener('click', () => {
    selectedBatchIds.clear();
    updateBatchSelectionUI(true);
  });

  container.querySelectorAll('[data-edit-cand]').forEach((btn) => {
    btn.addEventListener('click', () => {
      activeCandidateId = btn.dataset.editCand;
      reviewMode = 'guided';
      renderReviewWorkspace(container, sess);
    });
  });

  const runBatchConfirm = async (btn, payload) => {
    await withSubmitLock(btn, async () => {
      try {
        const res = await api(`/api/scans/${encodeURIComponent(sess.id)}/confirm-batch`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
        });
        toast(t('scan.batchConfirmedToast', { count: res.confirmed_count }));
        const nextPending = (res.session.candidates || []).filter((c) => c.status === 'pending').map((c) => c.id);
        selectedBatchIds = new Set(nextPending);
        renderReviewWorkspace(container, res.session);
      } catch (err) {
        toast(err.message, true);
      }
    });
  };

  document.getElementById('btn-confirm-high')?.addEventListener('click', (e) => {
    const loc = document.getElementById('batch-loc-select')?.value || '';
    runBatchConfirm(e.currentTarget, { min_confidence: 'high', location_id: loc });
  });

  confirmSelBtn?.addEventListener('click', (e) => {
    const ids = pendingIds.filter((id) => selectedBatchIds.has(id));
    if (!ids.length) return;
    const loc = document.getElementById('batch-loc-select')?.value || '';
    runBatchConfirm(e.currentTarget, { candidate_ids: ids, location_id: loc });
  });

  skipSelBtn?.addEventListener('click', (e) => {
    const ids = pendingIds.filter((id) => selectedBatchIds.has(id));
    if (!ids.length) return;
    withSubmitLock(e.currentTarget, async () => {
      try {
        const updated = await api(`/api/scans/${encodeURIComponent(sess.id)}/skip-batch`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ candidate_ids: ids }),
        });
        toast(t('scan.batchSkippedToast', { count: ids.length }));
        selectedBatchIds = new Set((updated.candidates || []).filter((c) => c.status === 'pending').map((c) => c.id));
        renderReviewWorkspace(container, updated);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });
}

function renderGuidedPaneHTML(sess, cands, cand, currentIdx) {
  const demo = isDemoMode();
  return `
    <div class="spine-crop-bar">
      <canvas id="spine-crop-canvas" class="spine-crop-canvas"></canvas>
      <div style="flex:1;min-width:0;">
        <div style="display:flex;justify-content:space-between;align-items:center;gap:0.4rem;">
          <strong>${esc(t('scan.spineTitle', { num: currentIdx + 1 }))}</strong>
          <span class="badge conf-${esc(cand.confidence)}">${esc(tConfidence(cand.confidence))} · ${esc(tScanStatus(cand.status))}</span>
        </div>
        ${cand.raw_spine_text ? `<div class="muted" style="font-size:0.78rem;margin-top:0.25rem;">OCR: "${esc(cand.raw_spine_text)}"</div>` : ''}
        <button type="button" class="btn btn-sm" id="btn-rotate-crop" style="margin-top:0.45rem;">${esc(t('scan.rotateBtn'))}</button>
      </div>
    </div>

    <form id="cand-confirm-form" class="form-grid">
      <fieldset ${demo ? 'disabled' : ''} style="border:0;margin:0;padding:0;display:contents;">
      <label class="field full">${esc(t('scan.fieldTitleReq'))}
        <input type="text" name="title" value="${esc(cand.title)}" required autofocus>
      </label>
      <label class="field">${esc(t('scan.fieldSeries'))}
        <input type="text" name="series_name" value="${esc(cand.series_name)}" placeholder="${esc(t('scan.seriesPlaceholder'))}">
      </label>
      <label class="field">${esc(t('scan.fieldVolume'))}
        <input type="text" name="volume_number" value="${esc(cand.volume_number)}" placeholder="${esc(t('scan.volumePlaceholder'))}">
      </label>
      <label class="field">${esc(t('scan.fieldType'))}
        <select name="item_type">
          ${['book', 'comic', 'manga', 'graphic_novel', 'magazine'].map((tp) => `<option value="${tp}" ${cand.item_type === tp ? 'selected' : ''}>${esc(tItemType(tp))}</option>`).join('')}
        </select>
      </label>
      <label class="field">${esc(t('scan.fieldLanguage'))}
        <input type="text" name="language" value="${esc(cand.language)}" placeholder="${esc(t('scan.languagePlaceholder'))}">
      </label>
      <label class="field">${esc(t('scan.fieldAuthors'))}
        <input type="text" name="authors" value="${esc(cand.authors)}">
      </label>
      <label class="field">${esc(t('scan.fieldIllustrators'))}
        <input type="text" name="illustrators" value="${esc(cand.illustrators)}">
      </label>
      <label class="field">${esc(t('scan.fieldPublisher'))}
        <input type="text" name="publisher" value="${esc(cand.publisher)}">
      </label>
      <label class="field">${esc(t('scan.fieldIsbn'))}
        <input type="text" name="isbn13" value="${esc(cand.isbn)}">
      </label>
      <label class="field full">${esc(t('scan.fieldLocation'))}
        <select name="location_id">
          <option value="">${esc(t('scan.noneOption'))}</option>
          ${state.locations.map((l) => `<option value="${esc(l.id)}" ${sess.default_location_id === l.id ? 'selected' : ''}>${esc(l.path)}</option>`).join('')}
        </select>
      </label>
      ${state.labels.length ? `
        <div class="full">
          <span style="font-size:0.8rem;font-weight:600;color:var(--text-muted);display:block;margin-bottom:0.3rem;">${esc(t('scan.labelsHeading'))}</span>
          <div style="display:flex;flex-wrap:wrap;gap:0.4rem;">
            ${state.labels.map((lb) => `
              <label style="display:inline-flex;align-items:center;gap:0.3rem;padding:0.18rem 0.5rem;border:1px solid var(--border);border-radius:999px;font-size:0.78rem;cursor:pointer;">
                <input type="checkbox" name="label_ids" value="${esc(lb.id)}">
                <span class="label-dot" style="background:${esc(safeColor(lb.color))};margin:0;"></span>${esc(lb.name)}
              </label>
            `).join('')}
          </div>
        </div>
      ` : ''}
      <label class="field full">${esc(t('scan.fieldSummary'))}
        <textarea name="summary" rows="2"></textarea>
      </label>
      <input type="hidden" name="cover_source_url" value="">
      <input type="hidden" name="published_year" value="">

      <div class="full scan-confirm-bar">
        <div class="row-actions">
          <button type="button" class="btn btn-sm" id="btn-prev-cand" ${currentIdx === 0 ? 'disabled' : ''}>${esc(t('scan.prevBtn'))}</button>
          <button type="button" class="btn btn-sm" id="btn-next-cand" ${currentIdx >= cands.length - 1 ? 'disabled' : ''}>${esc(t('scan.nextBtn'))}</button>
        </div>
        ${demo
          ? `<span class="muted" style="font-size:0.78rem;">${esc(t('demo.readOnlyBadge'))}</span>`
          : `<div class="row-actions">
          <button type="button" class="btn" id="btn-skip-cand">${esc(t('scan.skipBtn'))}</button>
          <button type="submit" class="btn btn-primary">${esc(t('scan.confirmNextBtn'))}</button>
        </div>`}
      </div>
      </fieldset>
    </form>

    <div style="margin-top:1rem;border-top:1px solid var(--border);padding-top:0.8rem;">
      <div style="display:flex;justify-content:space-between;align-items:center;">
        <strong style="font-size:0.88rem;">${esc(t('scan.lookupTitle'))}</strong>
        <button type="button" class="btn btn-sm" id="btn-refresh-lookup">${esc(t('scan.reSearchBtn'))}</button>
      </div>
      <div id="cand-matches" class="match-list" aria-live="polite">
        <div class="muted" style="font-size:0.82rem;">${esc(t('scan.lookupInit'))}</div>
      </div>
    </div>
  `;
}

function wireGuidedPaneEvents(container, sess, cands, cand, currentIdx) {
  const imgEl = document.getElementById('shelf-photo-img');
  const drawCrop = () => drawSpineCrop(imgEl, document.getElementById('spine-crop-canvas'), cand, spineRotationDeg);
  if (imgEl.complete && imgEl.naturalWidth > 0) {
    drawCrop();
  } else {
    imgEl.addEventListener('load', drawCrop, { once: true });
  }

  document.getElementById('btn-rotate-crop')?.addEventListener('click', () => {
    spineRotationDeg = (spineRotationDeg + 90) % 360;
    drawCrop();
  });

  const loadMatches = async (customForm = false) => {
    const box = document.getElementById('cand-matches');
    if (!box) return;
    box.innerHTML = `<div class="muted" style="font-size:0.82rem;">${esc(t('scan.lookupSearching'))}</div>`;
    try {
      let data;
      if (customForm) {
        const fd = new FormData(document.getElementById('cand-confirm-form'));
        const qs = new URLSearchParams({
          isbn: fd.get('isbn13'),
          title: fd.get('title'),
          series: fd.get('series_name'),
          volume: fd.get('volume_number'),
          author: fd.get('authors'),
          lang: fd.get('language'),
        });
        data = await api('/api/lookup?' + qs.toString());
      } else {
        data = await api(`/api/scans/${encodeURIComponent(sess.id)}/candidates/${encodeURIComponent(cand.id)}/lookup`);
      }
      renderMatchCards(box, data.matches || []);
    } catch {
      box.innerHTML = `<div class="muted" style="font-size:0.82rem;">${esc(t('scan.lookupUnavailable'))}</div>`;
    }
  };
  loadMatches(false);
  document.getElementById('btn-refresh-lookup')?.addEventListener('click', () => loadMatches(true));

  document.getElementById('btn-prev-cand')?.addEventListener('click', () => {
    if (currentIdx > 0) {
      activeCandidateId = cands[currentIdx - 1].id;
      renderReviewWorkspace(container, sess);
    }
  });
  document.getElementById('btn-next-cand')?.addEventListener('click', () => {
    if (currentIdx < cands.length - 1) {
      activeCandidateId = cands[currentIdx + 1].id;
      renderReviewWorkspace(container, sess);
    }
  });

  const advanceToNextPending = (updatedSess) => {
    const list = updatedSess.candidates || [];
    const nextPending = list.find((c, i) => i > currentIdx && c.status === 'pending')
      || list.find((c) => c.status === 'pending');
    if (nextPending) {
      activeCandidateId = nextPending.id;
      renderReviewWorkspace(container, updatedSess);
    } else {
      toast(t('scan.allReviewedToast'));
      renderReviewWorkspace(container, updatedSess);
    }
  };

  document.getElementById('btn-skip-cand')?.addEventListener('click', (e) => withSubmitLock(e.currentTarget, async () => {
    try {
      const updated = await api(`/api/scans/${encodeURIComponent(sess.id)}/candidates/${encodeURIComponent(cand.id)}/skip`, {
        method: 'POST',
      });
      advanceToNextPending(updated);
    } catch (err) {
      toast(err.message, true);
    }
  }));

  document.getElementById('cand-confirm-form')?.addEventListener('submit', (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    withSubmitLock(form, async () => {
      const fd = new FormData(form);
      const yrRaw = fd.get('published_year');
      const payload = {
        title: fd.get('title'),
        series_name: fd.get('series_name'),
        volume_number: fd.get('volume_number'),
        item_type: fd.get('item_type'),
        language: fd.get('language'),
        authors: fd.get('authors'),
        illustrators: fd.get('illustrators'),
        publisher: fd.get('publisher'),
        isbn13: fd.get('isbn13'),
        location_id: fd.get('location_id'),
        label_ids: fd.getAll('label_ids'),
        summary: fd.get('summary'),
        cover_source_url: fd.get('cover_source_url'),
        published_year: yrRaw ? Number(yrRaw) : null,
        reading_status: 'unread',
      };
      try {
        const res = await api(`/api/scans/${encodeURIComponent(sess.id)}/candidates/${encodeURIComponent(cand.id)}/confirm`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(payload),
        });
        toast(t('scan.savedItemToast', { title: res.item.title }));
        advanceToNextPending(res.session);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  keyHandler = (e) => {
    if (document.querySelector('dialog[open]')) return;
    const tag = (e.target && e.target.tagName) || '';
    const inField = tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || Boolean(e.target?.isContentEditable);
    if (!inField && (e.key === 's' || e.key === 'S')) {
      e.preventDefault();
      document.getElementById('btn-skip-cand')?.click();
    } else if (!inField && e.key === 'ArrowLeft') {
      document.getElementById('btn-prev-cand')?.click();
    } else if (!inField && e.key === 'ArrowRight') {
      document.getElementById('btn-next-cand')?.click();
    }
  };
  document.addEventListener('keydown', keyHandler);
}

function renderMatchCards(box, matches) {
  if (!matches.length) {
    box.innerHTML = `<div class="muted" style="font-size:0.82rem;">${esc(t('scan.noMatches'))}</div>`;
    return;
  }
  box.innerHTML = matches.map((m, idx) => {
    const safeCover = safeHttpUrl(m.cover_url);
    return `
    <button type="button" class="match-card" data-match-idx="${idx}" aria-pressed="false">
      ${safeCover ? `<img src="${esc(safeCover)}" alt="" loading="lazy" decoding="async" referrerpolicy="no-referrer">` : `<div style="width:48px;height:70px;background:var(--surface-alt);border-radius:4px;flex-shrink:0;"></div>`}
      <div class="match-card-info">
        <strong>${esc(m.title)}</strong>
        <small>${esc(m.authors || '')} ${m.publisher ? '· ' + esc(m.publisher) : ''} ${m.published_year ? '(' + esc(m.published_year) + ')' : ''} · <span class="badge">${esc(m.source)}</span></small>
        ${m.summary ? `<p class="match-card-summary">${esc(m.summary)}</p>` : ''}
      </div>
    </button>
  `;
  }).join('');

  box.querySelectorAll('img').forEach((img) => {
    img.addEventListener('error', () => { img.hidden = true; }, { once: true });
  });

  box.querySelectorAll('.match-card').forEach((card) => {
    card.addEventListener('click', () => {
      box.querySelectorAll('.match-card').forEach((c) => {
        c.classList.remove('selected');
        c.setAttribute('aria-pressed', 'false');
      });
      card.classList.add('selected');
      card.setAttribute('aria-pressed', 'true');
      const m = matches[Number(card.dataset.matchIdx)];
      const form = document.getElementById('cand-confirm-form');
      if (!form) return;
      if (m.authors && !form.authors.value) form.authors.value = m.authors;
      if (m.publisher) form.publisher.value = m.publisher;
      if (m.isbn13) form.isbn13.value = m.isbn13;
      else if (m.isbn10 && !form.isbn13.value) form.isbn13.value = m.isbn10;
      if (m.language && !form.language.value) form.language.value = m.language;
      if (m.summary) form.summary.value = m.summary;
      const safeMatchCover = safeHttpUrl(m.cover_url);
      if (safeMatchCover) form.cover_source_url.value = safeMatchCover;
      if (m.published_year) form.published_year.value = String(m.published_year);
      toast(t('scan.appliedMatchToast'));
    });
  });

  if (matches[0] && (matches[0].cover_url || matches[0].summary)) {
    box.querySelector('.match-card')?.click();
  }
}

function drawSpineCrop(img, canvas, cand, rotationDeg) {
  if (!img || !canvas || !img.naturalWidth) return;
  const w = img.naturalWidth;
  const h = img.naturalHeight;
  const padX = Math.round((cand.box_xmax - cand.box_xmin) * 0.15);
  const padY = Math.round((cand.box_ymax - cand.box_ymin) * 0.08);
  const x0 = Math.max(0, Math.floor(((cand.box_xmin - padX) / 1000) * w));
  const y0 = Math.max(0, Math.floor(((cand.box_ymin - padY) / 1000) * h));
  const x1 = Math.min(w, Math.ceil(((cand.box_xmax + padX) / 1000) * w));
  const y1 = Math.min(h, Math.ceil(((cand.box_ymax + padY) / 1000) * h));
  const sw = Math.max(10, x1 - x0);
  const sh = Math.max(10, y1 - y0);

  const rotated = rotationDeg === 90 || rotationDeg === 270;
  canvas.width = rotated ? sh : sw;
  canvas.height = rotated ? sw : sh;
  const ctx = canvas.getContext('2d');
  ctx.save();
  ctx.translate(canvas.width / 2, canvas.height / 2);
  ctx.rotate((rotationDeg * Math.PI) / 180);
  ctx.drawImage(img, x0, y0, sw, sh, -sw / 2, -sh / 2, sw, sh);
  ctx.restore();
}
