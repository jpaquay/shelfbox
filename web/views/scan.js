import { api, applyDynamicVisuals, esc, url, safeColor, safeHttpUrl, safeImageUrl, state, toast, trapDialogTab, navigate, getScanConfig, resizeImageForUpload, handleAIError, isAbortError, confirmDialog, withSubmitLock } from '../app.js';
import { openByokWizard, renderQuotaPill } from '../byok_wizard.js';
import { clearLocalAuthState, getAuthState, isDemoMode } from '../auth.js';
import { t, tHtml, tItemType, tConfidence, tScanStatus } from '../i18n.js';

let activeCandidateId = '';
let spineRotationDeg = 90;
let keyHandler = null;
let reviewMode = ''; // 'guided' | 'batch'
let lastSessionForMode = '';
let selectedBatchIds = new Set();
let activePollTimer = null;
let activeElapsedTimer = null;

function clearActiveTimers() {
  if (activePollTimer) {
    clearTimeout(activePollTimer);
    activePollTimer = null;
  }
  if (activeElapsedTimer) {
    clearInterval(activeElapsedTimer);
    activeElapsedTimer = null;
  }
}

function isScanInProgress(sess) {
  return sess?.status === 'analyzing' || sess?.status === 'processing';
}

function scanStageLabel(stage) {
  switch (stage) {
    case 'preparing': return t('scan.stagePreparing');
    case 'triage': return t('scan.stageTriage');
    case 'layout': return t('scan.stageLayout');
    case 'reading': return t('scan.stageReading');
    case 'merging': return t('scan.stageMerging');
    case 'saving': return t('scan.stageSaving');
    default: return t('scan.progressInit');
  }
}

function scanResolutionLabel(res) {
  if (res === 'ultra_high') return t('scan.resUltraHigh');
  if (res === 'high') return t('scan.resHigh');
  return res || '';
}

function scanModeOptionLabel(modeObj) {
  const id = modeObj?.id || '';
  if (id === 'single_shelf') return t('scan.modeSingleShelf');
  if (id === 'full_shelf') return t('scan.modeFullShelf');
  return id;
}

function scanModeShortLabel(modeId) {
  if (modeId === 'full_shelf') return t('scan.modeLabelFull');
  if (modeId === 'single_shelf') return t('scan.modeLabelSingle');
  return modeId || '';
}

function stageStepIndex(stage) {
  switch (stage) {
    case 'preparing': return 0;
    case 'triage': return 1;
    case 'layout':
    case 'reading': return 2;
    case 'merging': return 3;
    case 'saving': return 4;
    default: return 0;
  }
}

function safeConfidence(raw) {
  return raw === 'high' || raw === 'medium' || raw === 'low' ? raw : 'medium';
}

function clampCoord(v) {
  const n = Number(v);
  if (!Number.isFinite(n)) return 0;
  return Math.max(0, Math.min(1000, Math.round(n)));
}

function renderInProgressSummaryLine(progress) {
  if (!progress || !progress.stage) return '';
  const parts = [scanStageLabel(progress.stage)];
  const totalTiles = Math.max(0, Number.isFinite(Number(progress.total_tiles)) ? Number(progress.total_tiles) : 0);
  const doneTiles = Math.max(0, Math.min(Number.isFinite(Number(progress.completed_tiles)) ? Number(progress.completed_tiles) : 0, totalTiles));
  if (totalTiles > 0) {
    parts.push(t('scan.progressTiles', {
      done: doneTiles,
      total: totalTiles,
    }));
  }
  const detectedSoFar = Math.max(0, Number.isFinite(Number(progress.detected_so_far)) ? Number(progress.detected_so_far) : 0);
  if (detectedSoFar > 0) {
    parts.push(t('scan.progressSpinesSoFar', { count: detectedSoFar }));
  }
  return `<div class="muted scan-summary-line">${esc(parts.join(' · '))}</div>`;
}

function renderScanProgressCard(progress, opts = {}) {
  const p = progress && typeof progress === 'object' ? progress : {};
  const stage = p.stage || 'preparing';
  const stepIdx = stageStepIndex(stage);
  const steps = [
    t('scan.stepPreparing'),
    t('scan.stepTriage'),
    t('scan.stepReading'),
    t('scan.stepMerging'),
    t('scan.stepSaving'),
  ];

  const totalTiles = Math.max(0, Number.isFinite(Number(p.total_tiles)) ? Number(p.total_tiles) : 0);
  const doneTiles = Math.max(0, Math.min(Number.isFinite(Number(p.completed_tiles)) ? Number(p.completed_tiles) : 0, totalTiles));
  let pct = Math.max(8, Math.round(((stepIdx + 0.4) / steps.length) * 100));
  if (totalTiles > 0 && stage === 'reading') {
    pct = Math.max(35, Math.min(82, 35 + Math.round((doneTiles / totalTiles) * 47)));
  } else if (stage === 'merging') {
    pct = 86;
  } else if (stage === 'saving') {
    pct = 95;
  }

  const metaParts = [];
  if (opts.batchTotal > 1) {
    metaParts.push(t('scan.progressBatch', {
      idx: opts.batchIndex || 1,
      total: opts.batchTotal,
      stage: scanStageLabel(stage),
    }));
  } else {
    metaParts.push(scanStageLabel(stage));
  }

  const tags = [];
  if (p.scan_mode) tags.push(scanModeShortLabel(p.scan_mode));
  if (p.resolution) tags.push(scanResolutionLabel(p.resolution));
  if (p.reader_model) tags.push(formatModelShort(p.reader_model));
  if (p.route) tags.push(formatRouteLabel(p.route));
  if (totalTiles > 0) {
    tags.push(t('scan.progressTiles', { done: doneTiles, total: totalTiles }));
  }
  const detectedSoFar = Math.max(0, Number.isFinite(Number(p.detected_so_far)) ? Number(p.detected_so_far) : 0);
  if (detectedSoFar > 0) {
    tags.push(t('scan.progressSpinesSoFar', { count: detectedSoFar }));
  }
  const retriedTiles = Math.max(0, Number.isFinite(Number(p.retried_tiles)) ? Number(p.retried_tiles) : 0);
  if (retriedTiles > 0) {
    tags.push(retriedTiles === 1
      ? t('scan.progressRetries', { count: retriedTiles })
      : t('scan.progressRetriesPlural', { count: retriedTiles }));
  }

  const parsedCreated = opts.createdAt ? Date.parse(opts.createdAt) : NaN;
  const optStart = Number(opts.startedAtMs);
  const startedAtMs = Number.isFinite(optStart) && optStart > 0
    ? optStart
    : (Number.isFinite(parsedCreated) && parsedCreated > 0 ? parsedCreated : 0);
  const elapsedSec = startedAtMs > 0 ? Math.max(0, Math.floor((Date.now() - startedAtMs) / 1000)) : null;

  return `
    <div class="scan-live-card" data-started-ms="${startedAtMs || ''}">
      <div class="scan-live-head">
        <div class="scan-live-title-row">
          <span class="scan-live-dot" aria-hidden="true"></span>
          <strong class="scan-live-stage">${esc(metaParts[0])}</strong>
        </div>
        ${elapsedSec !== null ? `<span class="scan-live-elapsed" data-elapsed-label>${esc(t('scan.progressElapsed', { sec: elapsedSec }))}</span>` : ''}
      </div>
      <div class="progress-track scan-live-bar" role="progressbar" aria-label="${esc(metaParts[0])}" aria-valuenow="${pct}" aria-valuemin="0" aria-valuemax="100">
        <div class="progress-fill" data-progress-pct="${pct}"></div>
      </div>
      <div class="scan-stage-steps" aria-label="${esc(t('scan.stageAlt'))}">
        ${steps.map((label, idx) => {
          const cls = idx < stepIdx ? 'is-done' : (idx === stepIdx ? 'is-active' : '');
          return `<span class="scan-stage-step ${cls}">${esc(label)}</span>`;
        }).join('')}
      </div>
      ${tags.length ? `
        <div class="scan-live-meta">
          ${tags.map((tag) => `<span class="triage-pill">${esc(tag)}</span>`).join('')}
        </div>
      ` : ''}
    </div>
  `;
}

function startElapsedTicker(rootEl, startedAtMs) {
  if (activeElapsedTimer) {
    clearInterval(activeElapsedTimer);
    activeElapsedTimer = null;
  }
  if (!startedAtMs) return;
  activeElapsedTimer = setInterval(() => {
    const label = rootEl?.querySelector('[data-elapsed-label]');
    if (!label) return;
    const sec = Math.max(0, Math.floor((Date.now() - startedAtMs) / 1000));
    label.textContent = t('scan.progressElapsed', { sec });
  }, 1000);
}

export async function postScanWithProgress(formData, onProgress, signal) {
  if (isDemoMode()) {
    const sess = await api('/api/scans', { method: 'POST', body: formData, signal });
    return { session: sess };
  }
  if (typeof navigator !== 'undefined' && navigator.onLine === false) {
    const offlineErr = new Error(t('app.offlineWriteError'));
    offlineErr.status = 503;
    offlineErr.code = 'OFFLINE';
    throw offlineErr;
  }

  const res = await fetch(url('/api/scans'), {
    method: 'POST',
    headers: { Accept: 'text/event-stream' },
    body: formData,
    signal,
  });

  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    let code = '';
    try {
      const data = await res.json();
      if (data?.error) msg = data.error;
      if (data?.code) code = String(data.code);
    } catch {
      // ignore non-json error
    }
    if (res.status === 401) {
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

  const ct = (res.headers.get('Content-Type') || '').toLowerCase();
  if (!ct.includes('text/event-stream') || !res.body) {
    const sess = await res.json();
    return { session: sess };
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buf = '';
  let lastSessionId = '';
  let completedSession = null;

  const processFrame = (frameText) => {
    const lines = frameText.split(/\r?\n/);
    let evName = 'message';
    const dataLines = [];
    for (const line of lines) {
      if (!line || line.startsWith(':')) continue;
      if (line.startsWith('event:')) {
        evName = line.slice(6).trim();
      } else if (line.startsWith('data:')) {
        dataLines.push(line.slice(5).trimStart());
      }
    }
    if (!dataLines.length) return;
    let payload = null;
    try {
      payload = JSON.parse(dataLines.join('\n'));
    } catch {
      return;
    }
    if (payload?.session_id) {
      lastSessionId = payload.session_id;
    }
    if (evName === 'progress' && onProgress) {
      onProgress(payload);
    } else if (evName === 'complete') {
      completedSession = payload;
    } else if (evName === 'error') {
      const err = new Error(payload?.error || t('app.requestFailed'));
      err.status = Number(payload?.status || 502);
      err.code = String(payload?.code || '');
      err.fromStream = true;
      throw err;
    }
  };

  let streamDone = false;
  try {
    while (true) {
      if (signal?.aborted) break;
      const { value, done } = await reader.read();
      if (done) {
        buf += decoder.decode();
        streamDone = true;
        break;
      }
      buf += decoder.decode(value, { stream: true });
      const parts = buf.split(/\r?\n\r?\n/);
      buf = parts.pop() || '';
      for (const part of parts) {
        if (part.trim()) processFrame(part);
      }
    }
    if (buf.trim() && !signal?.aborted) {
      processFrame(buf);
    }
  } catch (err) {
    if (!err?.fromStream && !isAbortError(err) && lastSessionId) {
      return { resumeSessionId: lastSessionId };
    }
    throw err;
  } finally {
    if (!streamDone) {
      try {
        await reader.cancel();
      } catch {
        // ignore cancel errors
      }
    }
    try {
      reader.releaseLock();
    } catch {
      // ignore release errors
    }
  }

  if (signal?.aborted) {
    const abortErr = new Error('Aborted');
    abortErr.name = 'AbortError';
    throw abortErr;
  }
  if (completedSession) {
    return { session: completedSession };
  }
  if (lastSessionId) {
    return { resumeSessionId: lastSessionId };
  }
  throw new Error(t('app.requestFailed'));
}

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
  if (typeof model !== 'string' || !model) return 'Neon';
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
  const parts = [`⚡ ${Number(triage.latency_ms) || 0}ms`, formatRouteLabel(triage.route)];
  if (triage.tile_count > 0) {
    parts.push(`${triage.tile_count} ${triage.tile_count === 1 ? t('scan.tileSingular') : t('scan.tilePlural')}`);
  }
  if (triage.reader_model) parts.push(formatModelShort(triage.reader_model));
  return `<div class="muted scan-triage-summary">${esc(parts.join(' · '))}</div>`;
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
  pills.push(`<span class="triage-pill accent">${esc(t('scan.triagePass0', { ms: Number(triage.latency_ms) || 0, tokens: Number(triage.output_tokens) || 0 }))}</span>`);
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
  clearActiveTimers();
  if (keyHandler) {
    document.removeEventListener('keydown', keyHandler);
    keyHandler = null;
  }
  if (signal) {
    if (signal.aborted) return;
    signal.addEventListener('abort', () => {
      clearActiveTimers();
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

  if (!sess || typeof sess !== 'object' || (typeof Response !== 'undefined' && sess instanceof Response)) {
    toast(t('app.requestFailed'), true);
    state.activeScanId = '';
    await renderUploadView(container, signal);
    return;
  }

  if (lastSessionForMode !== sess.id) {
    lastSessionForMode = sess.id;
    const cands = Array.isArray(sess?.candidates) ? sess.candidates : [];
    reviewMode = cands.length >= 8 ? 'batch' : 'guided';
    selectedBatchIds = new Set(cands.filter((c) => c && c.status === 'pending').map((c) => c.id));
  }

  await renderReviewWorkspace(container, sess, signal);
}

async function renderUploadView(container, signal) {
  clearActiveTimers();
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
  const scans = Array.isArray(scansResp?.scans) ? scansResp.scans : [];
  const safeSettings = (settings && typeof settings === 'object' && !(typeof Response !== 'undefined' && settings instanceof Response)) ? settings : {};
  const quota = safeSettings.quota || {};
  state.quota = quota;
  state.scanConfig = safeSettings.scan_config || state.scanConfig;
  const scanCfg = state.scanConfig || {};
  const modes = Array.isArray(scanCfg.modes) ? scanCfg.modes : [];
  const defaultMode = scanCfg.default_mode || modes[0]?.id || '';

  const hasAI = Boolean(safeSettings.has_api_key || quota.server_key_available || quota.has_user_key);
  const demo = isDemoMode();
  const keyUnreadable = quota.user_key_status === 'unreadable';
  const keyNeedsFix = quota.user_key_status === 'invalid' || keyUnreadable;
  const needsSetup = !demo && (!hasAI || keyNeedsFix || (!quota.has_user_key && !quota.unlimited && quota.server_key_available && quota.starter_scans_limit > 0 && quota.starter_scans_used >= quota.starter_scans_limit));
  const safeLocations = Array.isArray(state.locations) ? state.locations : [];

  container.innerHTML = `
    <div class="scan-landing-grid">
      <section class="panel">
        <div class="scan-landing-head">
          <h1 class="page-heading">${esc(t('scan.landingTitle'))}</h1>
          <div class="scan-landing-badges">
            ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : renderQuotaPill(quota)}
            ${!demo && ((!quota.has_user_key && !(quota.unlimited && quota.server_key_available)) || keyNeedsFix) ? `
              <button type="button" class="btn btn-sm btn-secondary" id="scan-btn-byok">
                ${esc(keyNeedsFix ? t('voice.fixKey') : t('voice.connectKey'))}
              </button>
            ` : ''}
          </div>
        </div>
        <p class="muted">${esc(demo ? t('demo.readOnlyError') : t('scan.landingDesc'))}</p>

        ${needsSetup ? `
          <div class="byok-banner ${keyNeedsFix ? 'danger' : 'warn'}">
            <div>
              <strong>${esc(keyUnreadable ? t('byok.reasonKeyUnreadableTitle') : (quota.user_key_status === 'invalid' ? t('scan.keyRejected') : t('scan.keyRequired')))}</strong>
              <span class="scan-setup-hint">${esc(t('scan.connectKeyShort'))}</span>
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
          <div class="dropzone dropzone-readonly">
            <p class="dropzone-title">${esc(t('demo.readOnlyBadge'))}</p>
            <p class="muted dropzone-ro-msg">${esc(t('demo.readOnlyError'))}</p>
          </div>
        ` : `<div class="form-grid scan-mode-grid">
          <label class="field">${esc(t('scan.fieldMode'))}
            <select id="scan-mode-select">
              ${modes.map((m) => `<option value="${esc(m.id)}" ${m.id === defaultMode ? 'selected' : ''}>${esc(scanModeOptionLabel(m))}</option>`).join('')}
            </select>
          </label>
          <label class="field">${esc(t('scan.fieldDefaultLoc'))}
            <select id="scan-loc-select">
              <option value="">${esc(t('scan.assignLater'))}</option>
              ${safeLocations.map((l) => `<option value="${esc(l.id)}">${esc(l.path)}</option>`).join('')}
            </select>
          </label>
        </div>

        <div id="scan-dropzone" class="dropzone" role="region" aria-label="${esc(t('scan.dropzoneAria'))}">
          <p class="dropzone-title">${esc(t('scan.dropTitle'))}</p>
          <p class="muted dropzone-sub">${esc(t('scan.dropSubtitle'))}</p>
          <div class="row-actions dropzone-actions">
            <label class="btn btn-primary file-btn-label">
              ${esc(t('scan.takePhoto'))}
              <input type="file" id="scan-camera-input" class="sr-only" accept="image/*" capture="environment">
            </label>
            <label class="btn btn-blue file-btn-label">
              ${esc(t('scan.choosePhotos'))}
              <input type="file" id="scan-batch-input" class="sr-only" accept="image/*" multiple>
            </label>
          </div>
        </div>`}

        <div id="scan-progress" class="scan-progress-slot" role="status" aria-live="polite" hidden></div>
        <div id="scan-error-box" class="byok-banner danger scan-error-slot" role="alert" hidden></div>
      </section>

      <section class="panel">
        <h2 class="panel-heading-top">${esc(t('scan.recentTitle'))}</h2>
        ${scans.length === 0 ? `<p class="muted">${esc(t('scan.noScans'))}</p>` : `
          <div class="recent-scans-list">
            ${scans.map((sc) => {
              const active = isScanInProgress(sc);
              return `
              <div class="recent-scan-row">
                <div class="recent-scan-info">
                  <div class="recent-scan-title">
                    ${active ? esc(t('scan.analyzingTitle')) : esc(t('scan.recentDetected', { count: sc.total_candidates }))} · <span class="badge">${esc(tScanStatus(sc.status))}</span>
                  </div>
                  ${active
                    ? renderInProgressSummaryLine(sc.progress)
                    : `<div class="muted recent-scan-stats">
                        ${esc(t('scan.recentStats', { confirmed: sc.confirmed_count, skipped: sc.skipped_count, pending: sc.pending_count }))}
                      </div>
                      ${renderTriageSummaryLine(sc.triage)}`}
                </div>
                <div class="row-actions">
                  <button type="button" class="btn btn-sm btn-primary" data-resume-scan="${esc(sc.id)}" aria-label="${esc((active ? t('scan.viewProgressBtn') : (sc.pending_count > 0 ? t('scan.resumeBtn') : t('scan.openBtn'))) + ': ' + t('scan.recentDetected', { count: sc.total_candidates }))}">
                    ${esc(active ? t('scan.viewProgressBtn') : (sc.pending_count > 0 ? t('scan.resumeBtn') : t('scan.openBtn')))}
                  </button>
                  ${demo ? '' : `<button type="button" class="btn btn-sm btn-danger" data-del-scan="${esc(sc.id)}" aria-label="${esc(t('scan.deleteBtn') + ': ' + t('scan.recentDetected', { count: sc.total_candidates }))}">${esc(t('scan.deleteBtn'))}</button>`}
                </div>
              </div>
            `;
            }).join('')}
          </div>
        `}
      </section>
    </div>
  `;

  const dz = document.getElementById('scan-dropzone');
  const cameraInput = document.getElementById('scan-camera-input');
  const batchInput = document.getElementById('scan-batch-input');

  const submitFiles = async (fileList) => {
    const files = Array.from(fileList || []).filter((f) => f && typeof f.type === 'string' && f.type.startsWith('image/'));
    if (!files.length) return;
    clearActiveTimers();
    const scanMode = document.getElementById('scan-mode-select')?.value || defaultMode;
    const selectedModeObj = modes.find((m) => m.id === scanMode) || modes[0] || {};
    const maxDim = Number(selectedModeObj.max_dim || 0);
    const locationID = document.getElementById('scan-loc-select')?.value || '';
    const prog = document.getElementById('scan-progress');
    const errBox = document.getElementById('scan-error-box');
    if (errBox) {
      errBox.hidden = true;
      errBox.textContent = '';
    }
    if (!prog) return;
    prog.hidden = false;

    const createdSessions = [];
    let warnedPortrait = false;
    try {
      for (let i = 0; i < files.length; i++) {
        if (signal?.aborted) return;
        const startedAtMs = Date.now();
        const renderBatchProgress = (p) => {
          prog.innerHTML = renderScanProgressCard(p, {
            batchIndex: i + 1,
            batchTotal: files.length,
            startedAtMs,
          });
          applyDynamicVisuals(prog);
        };
        renderBatchProgress({
          stage: 'preparing',
          scan_mode: scanMode,
          resolution: selectedModeObj.resolution || '',
        });
        startElapsedTicker(prog, startedAtMs);

        const { blob, width, height } = await resizeImageForUpload(files[i], maxDim);
        if (signal?.aborted) return;
        if (!warnedPortrait && (width < 900 || height > width * 1.15)) {
          warnedPortrait = true;
          toast(t('scan.portraitHintToast', { w: width, h: height }));
        }
        const fd = new FormData();
        fd.append('image', blob, `shelf-${i + 1}.jpg`);
        fd.append('width', String(width));
        fd.append('height', String(height));
        fd.append('location_id', locationID);
        if (scanMode) fd.append('scan_mode', scanMode);

        const outcome = await postScanWithProgress(fd, renderBatchProgress, signal);
        if (signal?.aborted) return;
        if (outcome.resumeSessionId) {
          clearActiveTimers();
          state.activeScanId = outcome.resumeSessionId;
          activeCandidateId = '';
          lastSessionForMode = '';
          navigate('#/scan/' + encodeURIComponent(outcome.resumeSessionId));
          return;
        }
        if (outcome.session) {
          createdSessions.push(outcome.session);
        }
      }

      clearActiveTimers();
      const totalFound = createdSessions.reduce((acc, s) => acc + (Number(s?.total_candidates) || 0), 0);
      toast(
        createdSessions.length > 1
          ? t('scan.batchCompleteToast', { photos: createdSessions.length, spines: totalFound })
          : t('scan.detectedToast', { spines: totalFound })
      );
      const first = createdSessions[0];
      if (!first || !first.id) {
        throw new Error(t('app.requestFailed'));
      }
      state.activeScanId = first.id;
      activeCandidateId = '';
      lastSessionForMode = '';
      navigate('#/scan/' + encodeURIComponent(first.id));
    } catch (err) {
      clearActiveTimers();
      if (isAbortError(err) || signal?.aborted) return;
      prog.hidden = true;
      prog.innerHTML = '';
      if (errBox) {
        errBox.hidden = false;
        errBox.textContent = err?.message || t('app.requestFailed');
      }
      handleAIError(err, () => renderUploadView(container, signal));
    }
  };

  const openWizardForScan = () => {
    const r = keyUnreadable
      ? 'USER_KEY_UNREADABLE'
      : (quota.user_key_status === 'invalid'
        ? 'USER_KEY_INVALID'
        : (!quota.has_user_key && !quota.unlimited && quota.starter_scans_limit > 0 && quota.starter_scans_used >= quota.starter_scans_limit ? 'STARTER_QUOTA_EXCEEDED' : ''));
    openByokWizard({ reason: r, onConnected: () => { if (!signal?.aborted) renderUploadView(container, signal); } });
  };
  document.getElementById('scan-btn-byok')?.addEventListener('click', openWizardForScan);
  document.getElementById('scan-banner-byok')?.addEventListener('click', openWizardForScan);

  cameraInput?.addEventListener('change', (e) => submitFiles(e.target.files));
  batchInput?.addEventListener('change', (e) => submitFiles(e.target.files));
  dz?.addEventListener('dragover', (e) => {
    e.preventDefault();
    dz.classList.add('dragover');
  });
  dz?.addEventListener('dragleave', () => dz.classList.remove('dragover'));
  dz?.addEventListener('drop', (e) => {
    e.preventDefault();
    dz.classList.remove('dragover');
    if (e.dataTransfer?.files?.length) {
      submitFiles(e.dataTransfer.files);
    }
  });

  container.querySelectorAll('[data-resume-scan]').forEach((btn) => {
    btn.addEventListener('click', () => {
      activeCandidateId = '';
      lastSessionForMode = '';
      navigate('#/scan/' + encodeURIComponent(btn.dataset.resumeScan));
    });
  });

  container.querySelectorAll('[data-del-scan]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const ok = await confirmDialog({
        title: t('scan.confirmDeleteTitle'),
        message: t('scan.confirmDeleteBody'),
        confirmLabel: t('scan.deleteBtn'),
      });
      if (!ok || signal?.aborted) return;
      await withSubmitLock(btn, async () => {
        try {
          await api('/api/scans/' + encodeURIComponent(btn.dataset.delScan), { method: 'DELETE' });
          if (signal?.aborted) return;
          toast(t('scan.deletedToast'));
          renderUploadView(container, signal);
        } catch (err) {
          toast(err.message, true);
        }
      });
    });
  });

  const pollMs = Number(scanCfg.poll_interval_ms || 0);
  if (pollMs > 0 && scans.some(isScanInProgress) && !signal?.aborted) {
    activePollTimer = setTimeout(() => {
      if (!signal?.aborted) {
        renderUploadView(container, signal);
      }
    }, pollMs);
  }
}

async function renderReviewWorkspace(container, sess, signal) {
  clearActiveTimers();
  if (keyHandler) {
    document.removeEventListener('keydown', keyHandler);
    keyHandler = null;
  }

  if (isScanInProgress(sess)) {
    const scanCfg = state.scanConfig || await getScanConfig({ signal }).catch(() => null);
    if (signal?.aborted) return;

    const parsedCreated = sess.created_at ? Date.parse(sess.created_at) : NaN;
    const createdMs = Number.isFinite(parsedCreated) && parsedCreated > 0 ? parsedCreated : Date.now();
    const prog = sess.progress || {
      stage: 'preparing',
      reader_model: sess.model_used || '',
    };

    const scanImgSrc = safeImageUrl(sess.image_url);
    container.innerHTML = `
      <div class="scan-workspace-head">
        <div>
          <h1 class="page-heading">${esc(t('scan.analyzingTitle'))}</h1>
          <p class="muted scan-analyzing-hint">${esc(t('scan.analyzingHint'))}</p>
        </div>
        <div class="row-actions">
          <button type="button" class="btn btn-sm" id="btn-refresh-scan">${esc(t('scan.refreshNowBtn'))}</button>
          <button type="button" class="btn btn-sm btn-primary" id="btn-back-scans">${esc(t('scan.backToScansBtn'))}</button>
        </div>
      </div>

      <div id="review-live-progress" class="review-live-progress" role="status" aria-live="polite">
        ${renderScanProgressCard(prog, { startedAtMs: createdMs })}
      </div>

      ${scanImgSrc ? `
        <div class="panel scan-stage-panel">
          <div class="shelf-stage">
            <img src="${esc(scanImgSrc)}" alt="${esc(t('scan.stageAlt'))}" ${sess.image_width > 0 && sess.image_height > 0 ? `width="${Number(sess.image_width)}" height="${Number(sess.image_height)}" data-aspect-w="${Number(sess.image_width)}" data-aspect-h="${Number(sess.image_height)}"` : ''} decoding="async">
          </div>
        </div>
      ` : ''}
    `;
    applyDynamicVisuals(container);

    startElapsedTicker(container, createdMs);

    const goBack = () => {
      clearActiveTimers();
      state.activeScanId = '';
      lastSessionForMode = '';
      navigate('#/scan');
    };
    document.getElementById('btn-back-scans')?.addEventListener('click', goBack);

    const pollOnce = async () => {
      if (signal?.aborted) return;
      try {
        const latest = await api('/api/scans/' + encodeURIComponent(sess.id), signal ? { signal } : {});
        if (signal?.aborted) return;
        if (!isScanInProgress(latest)) {
          const cands = latest.candidates || [];
          reviewMode = cands.length >= 8 ? 'batch' : 'guided';
          selectedBatchIds = new Set(cands.filter((c) => c.status === 'pending').map((c) => c.id));
          await renderReviewWorkspace(container, latest, signal);
          return;
        }
        const liveHost = document.getElementById('review-live-progress');
        if (liveHost) {
          liveHost.innerHTML = renderScanProgressCard(latest.progress || prog, { startedAtMs: createdMs });
          applyDynamicVisuals(liveHost);
        }
      } catch (err) {
        if (isAbortError(err) || signal?.aborted) return;
      }
      const intervalMs = Number(scanCfg?.poll_interval_ms || 0);
      if (intervalMs > 0 && !signal?.aborted) {
        activePollTimer = setTimeout(pollOnce, intervalMs);
      }
    };

    document.getElementById('btn-refresh-scan')?.addEventListener('click', () => {
      clearActiveTimers();
      startElapsedTicker(container, createdMs);
      pollOnce();
    });

    const intervalMs = Number(scanCfg?.poll_interval_ms || 0);
    if (intervalMs > 0 && !signal?.aborted) {
      activePollTimer = setTimeout(pollOnce, intervalMs);
    }
    return;
  }

  const cands = Array.isArray(sess?.candidates) ? sess.candidates : [];
  if (!cands.length) {
    container.innerHTML = `
      <div class="panel empty-state">
        <h1>${esc(t('scan.noSpinesTitle'))}</h1>
        <p>${esc(sess.error_message || t('scan.noSpinesHint'))}</p>
        <div class="row-actions empty-actions">
          <button type="button" class="btn btn-primary" id="btn-scan-another">${esc(t('scan.uploadAnother'))}</button>
        </div>
      </div>
    `;
    document.getElementById('btn-scan-another')?.addEventListener('click', () => {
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
  const workspaceImgSrc = safeImageUrl(sess.image_url);
  const safeCandStatus = (raw) => (raw === 'confirmed' || raw === 'skipped' ? raw : 'pending');

  container.innerHTML = `
    <div class="scan-workspace-head">
      <div>
        <h1 class="page-heading">${esc(reviewMode === 'batch' ? t('scan.workspaceBatchTitle') : t('scan.workspaceGuidedTitle'))}</h1>
        <div class="muted scan-workspace-counts">
          ${reviewMode === 'batch'
            ? tHtml('scan.workspaceBatchCount', { total: cands.length })
            : tHtml('scan.workspaceBookOf', { current: currentIdx + 1, total: cands.length })}
          · <span class="scan-count-confirmed">${esc(t('scan.workspaceConfirmed', { count: sess.confirmed_count }))}</span>
          · <span>${esc(t('scan.workspaceSkipped', { count: sess.skipped_count }))}</span>
          · <span class="scan-count-remaining">${esc(t('scan.workspaceRemaining', { count: sess.pending_count }))}</span>
        </div>
      </div>
      <div class="row-actions">
        <div class="mode-tabs" role="tablist" aria-label="${esc(t('scan.modeTabsAria'))}">
          <button type="button" class="mode-tab ${reviewMode === 'guided' ? 'active' : ''}" role="tab" tabindex="${reviewMode === 'guided' ? '0' : '-1'}" aria-selected="${reviewMode === 'guided' ? 'true' : 'false'}" data-set-mode="guided">${esc(t('scan.modeGuidedTab'))}</button>
          <button type="button" class="mode-tab ${reviewMode === 'batch' ? 'active' : ''}" role="tab" tabindex="${reviewMode === 'batch' ? '0' : '-1'}" aria-selected="${reviewMode === 'batch' ? 'true' : 'false'}" data-set-mode="batch">${esc(t('scan.modeBatchTab'))}</button>
        </div>
        ${isDemoMode()
          ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>`
          : `<button type="button" class="btn btn-sm" id="btn-add-missed">${esc(t('scan.addMissedBtn'))}</button>`}
        <button type="button" class="btn btn-sm" id="btn-new-scan">${esc(t('scan.newScanBtn'))}</button>
        <a href="#/collection" class="btn btn-sm btn-primary">${esc(t('scan.doneBtn'))}</a>
      </div>
    </div>

    <div class="progress-track scan-workspace-progress" role="progressbar" aria-label="${esc(reviewMode === 'batch' ? t('scan.workspaceBatchTitle') : t('scan.workspaceGuidedTitle'))}" aria-valuenow="${pct}" aria-valuemin="0" aria-valuemax="100"><div class="progress-fill" data-progress-pct="${pct}"></div></div>
    ${renderTriageStrip(sess.triage, sess)}
    ${renderCaptureCoaching(sess)}

    <div class="scan-workspace">
      <div class="panel scan-stage-panel">
        <div class="shelf-stage">
          <img id="shelf-photo-img" src="${esc(workspaceImgSrc)}" alt="${esc(t('scan.stageAlt'))}" ${sess.image_width > 0 && sess.image_height > 0 ? `width="${Number(sess.image_width)}" height="${Number(sess.image_height)}" data-aspect-w="${Number(sess.image_width)}" data-aspect-h="${Number(sess.image_height)}"` : ''} decoding="async">
          <svg class="shelf-overlay" viewBox="0 0 1000 1000" preserveAspectRatio="none" role="group" aria-label="${esc(t('scan.stageAlt'))}">
            ${cands.map((c, idx) => {
              const x = clampCoord(c.box_xmin);
              const y = clampCoord(c.box_ymin);
              const xmax = clampCoord(c.box_xmax);
              const ymax = clampCoord(c.box_ymax);
              const w = Math.max(8, xmax - x);
              const h = Math.max(8, ymax - y);
              const st = safeCandStatus(c.status);
              const isActive = reviewMode === 'guided' && c.id === cand.id;
              const cls = `spine-box ${st} ${isActive ? 'active' : ''}`;
              return `
                <g class="spine-box-group" data-pick-cand="${esc(c.id)}" role="button" tabindex="0" aria-label="${esc(t('scan.spineOverlayAria', { num: idx + 1, title: c.title }))}" aria-pressed="${isActive ? 'true' : 'false'}">
                  <rect class="${cls}" x="${x}" y="${y}" width="${w}" height="${h}" rx="4"></rect>
                  <rect x="${x}" y="${Math.max(0, y - 22)}" width="28" height="22" rx="4" fill="${isActive ? '#1d4ed8' : (st === 'confirmed' ? '#15803d' : '#18181b')}"></rect>
                  <text x="${x + 14}" y="${Math.max(15, y - 6)}" text-anchor="middle" fill="#fff" font-size="14" font-weight="bold">${idx + 1}</text>
                </g>
              `;
            }).join('')}
          </svg>
        </div>

        <div class="cand-pick-strip">
          ${cands.map((c, idx) => {
            const st = safeCandStatus(c.status);
            const isActive = reviewMode === 'guided' && c.id === cand.id;
            const statusCls = isActive ? 'btn-blue' : (st === 'confirmed' ? 'is-confirmed' : (st === 'skipped' ? 'is-skipped' : ''));
            return `
              <button type="button" class="btn btn-sm cand-pick-btn ${statusCls}" data-pick-cand="${esc(c.id)}" aria-pressed="${isActive ? 'true' : 'false'}">
                #${idx + 1} ${st === 'confirmed' ? '✓' : (st === 'skipped' ? '—' : '')}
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
          <div class="full row-actions row-actions-end missed-form-actions">
            <button type="button" class="btn" id="btn-cancel-missed-modal">${esc(t('byok.cancel'))}</button>
            <button type="submit" class="btn btn-primary">${esc(t('scan.missedSubmitBtn'))}</button>
          </div>
        </form>
      </div>
    </dialog>
  `;
  applyDynamicVisuals(container);

  const modeTabs = Array.from(container.querySelectorAll('[data-set-mode]'));
  modeTabs.forEach((btn, idx) => {
    btn.addEventListener('click', () => {
      reviewMode = btn.dataset.setMode;
      renderReviewWorkspace(container, sess, signal);
    });
    btn.addEventListener('keydown', (e) => {
      if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
        e.preventDefault();
        const nextIdx = (idx + (e.key === 'ArrowRight' ? 1 : modeTabs.length - 1)) % modeTabs.length;
        const nextTab = modeTabs[nextIdx];
        if (nextTab) {
          reviewMode = nextTab.dataset.setMode;
          renderReviewWorkspace(container, sess, signal);
          container.querySelector(`[data-set-mode="${CSS.escape(reviewMode)}"]`)?.focus();
        }
      }
    });
  });

  const pickCandidate = (candId) => {
    activeCandidateId = candId;
    reviewMode = 'guided';
    renderReviewWorkspace(container, sess, signal);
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
  document.getElementById('btn-new-scan')?.addEventListener('click', startNewScan);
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
  missedModal?.addEventListener('keydown', (e) => trapDialogTab(e, missedModal));

  document.getElementById('btn-add-missed')?.addEventListener('click', (e) => {
    if (!missedModal || !missedForm) return;
    missedOpenerEl = e.currentTarget instanceof HTMLElement ? e.currentTarget : (document.activeElement instanceof HTMLElement ? document.activeElement : null);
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
        if (!res || !res.candidate?.id || !res.session) {
          throw new Error(t('app.requestFailed'));
        }
        if (signal?.aborted) return;
        closeMissedModal();
        activeCandidateId = res.candidate.id;
        selectedBatchIds.add(res.candidate.id);
        renderReviewWorkspace(container, res.session, signal);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  if (reviewMode === 'batch') {
    wireBatchPaneEvents(container, sess, cands, signal);
  } else {
    wireGuidedPaneEvents(container, sess, cands, cand, currentIdx, signal);
  }
}

function renderBatchPaneHTML(sess, cands) {
  const safeLocations = Array.isArray(state.locations) ? state.locations : [];
  const pendingCands = cands.filter((c) => c.status === 'pending');
  const highPendingCount = pendingCands.filter((c) => c.confidence === 'high').length;
  const selectedPending = pendingCands.filter((c) => selectedBatchIds.has(c.id));

  const demo = isDemoMode();
  return `
    <div class="batch-toolbar">
      <div class="batch-toolbar-top">
        <div class="pill-bar">
          <button type="button" class="pill" id="btn-sel-all" ${demo ? 'disabled' : ''}>${esc(t('scan.batchAllPending', { count: pendingCands.length }))}</button>
          <button type="button" class="pill" id="btn-sel-high" ${demo ? 'disabled' : ''}>${esc(t('scan.batchHighConf', { count: highPendingCount }))}</button>
          <button type="button" class="pill" id="btn-sel-none" ${demo ? 'disabled' : ''}>${esc(t('scan.batchClear'))}</button>
        </div>
        <select id="batch-loc-select" class="batch-loc-select" aria-label="${esc(t('scan.batchLocAria'))}" ${demo ? 'disabled' : ''}>
          <option value="">${esc(t('scan.batchDefaultLoc'))}</option>
          ${safeLocations.map((l) => `<option value="${esc(l.id)}" ${sess.default_location_id === l.id ? 'selected' : ''}>${esc(l.path)}</option>`).join('')}
        </select>
      </div>

      ${demo ? `<p class="muted demo-ro-sub">${esc(t('demo.readOnlyError'))}</p>` : `
      <div class="row-actions batch-action-bar">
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
        const st = c.status === 'confirmed' || c.status === 'skipped' ? c.status : 'pending';
        const isPending = st === 'pending';
        const checked = isPending && selectedBatchIds.has(c.id);
        return `
          <div class="batch-row ${st !== 'pending' ? 'is-' + st : ''}">
            <label class="batch-check">
              <input type="checkbox" data-batch-check="${esc(c.id)}" aria-label="${esc(t('scan.batchSelectSpineAria', { num: idx + 1, title: c.title }))}" ${checked ? 'checked' : ''} ${!isPending ? 'disabled' : ''}>
              <span class="batch-pos">#${idx + 1}</span>
            </label>
            <div class="batch-info">
              <div class="batch-title">${esc(c.title)}</div>
              <div class="muted batch-sub">
                ${c.series_name ? `<strong>${esc(c.series_name)}${c.volume_number ? ' #' + esc(c.volume_number) : ''}</strong> · ` : ''}
                ${esc(c.authors || c.illustrators || c.publisher || tItemType(c.item_type))}
                ${c.language ? ` · ${esc(c.language)}` : ''}
              </div>
              ${c.raw_spine_text && c.confidence === 'low' ? `<div class="muted batch-ocr">OCR: "${esc(c.raw_spine_text)}"</div>` : ''}
            </div>
            <div class="batch-actions">
              <span class="badge conf-${esc(safeConfidence(c.confidence))}">${esc(tConfidence(c.confidence))}</span>
              ${st !== 'pending' ? `<span class="badge badge-${st === 'confirmed' ? 'read' : ''}">${esc(tScanStatus(st))}</span>` : ''}
              <button type="button" class="btn btn-sm" data-edit-cand="${esc(c.id)}" aria-label="${esc(t('scan.batchEditBtn') + ': ' + c.title)}">${esc(t('scan.batchEditBtn'))}</button>
            </div>
          </div>
        `;
      }).join('')}
    </div>
  `;
}

function wireBatchPaneEvents(container, sess, cands, signal) {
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
      renderReviewWorkspace(container, sess, signal);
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
        if (!res || typeof res !== 'object' || !res.session || typeof res.session !== 'object') {
          throw new Error(t('app.requestFailed'));
        }
        if (signal?.aborted) return;
        toast(t('scan.batchConfirmedToast', { count: Number(res.confirmed_count) || 0 }));
        const nextPending = (Array.isArray(res.session.candidates) ? res.session.candidates : []).filter((c) => c && c.status === 'pending').map((c) => c.id);
        selectedBatchIds = new Set(nextPending);
        renderReviewWorkspace(container, res.session, signal);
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
        if (!updated || typeof updated !== 'object') {
          throw new Error(t('app.requestFailed'));
        }
        if (signal?.aborted) return;
        toast(t('scan.batchSkippedToast', { count: ids.length }));
        selectedBatchIds = new Set((Array.isArray(updated.candidates) ? updated.candidates : []).filter((c) => c && c.status === 'pending').map((c) => c.id));
        renderReviewWorkspace(container, updated, signal);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });
}

function renderGuidedPaneHTML(sess, cands, cand, currentIdx) {
  const demo = isDemoMode();
  const safeLocations = Array.isArray(state.locations) ? state.locations : [];
  const safeLabels = Array.isArray(state.labels) ? state.labels : [];
  return `
    <div class="spine-crop-bar">
      <canvas id="spine-crop-canvas" class="spine-crop-canvas" role="img" aria-label="${esc(t('scan.spineTitle', { num: currentIdx + 1 }))}"></canvas>
      <div class="spine-crop-meta">
        <div class="spine-crop-head">
          <strong>${esc(t('scan.spineTitle', { num: currentIdx + 1 }))}</strong>
          <span class="badge conf-${esc(safeConfidence(cand.confidence))}">${esc(tConfidence(cand.confidence))} · ${esc(tScanStatus(cand.status))}</span>
        </div>
        ${cand.raw_spine_text ? `<div class="muted spine-ocr-line">OCR: "${esc(cand.raw_spine_text)}"</div>` : ''}
        <button type="button" class="btn btn-sm spine-rotate-btn" id="btn-rotate-crop">${esc(t('scan.rotateBtn'))}</button>
      </div>
    </div>

    <form id="cand-confirm-form" class="form-grid">
      <fieldset ${demo ? 'disabled' : ''} class="fieldset-contents">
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
          ${safeLocations.map((l) => `<option value="${esc(l.id)}" ${sess.default_location_id === l.id ? 'selected' : ''}>${esc(l.path)}</option>`).join('')}
        </select>
      </label>
      ${safeLabels.length ? `
        <div class="full">
          <span class="labels-group-heading">${esc(t('scan.labelsHeading'))}</span>
          <div class="labels-pill-list">
            ${safeLabels.map((lb) => `
              <label class="label-check-pill">
                <input type="checkbox" name="label_ids" value="${esc(lb.id)}">
                <span class="label-dot label-dot-pill" data-bg-color="${esc(safeColor(lb.color))}"></span>${esc(lb.name)}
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
          ? `<span class="muted detail-ro-tag">${esc(t('demo.readOnlyBadge'))}</span>`
          : `<div class="row-actions">
          <button type="button" class="btn" id="btn-skip-cand">${esc(t('scan.skipBtn'))}</button>
          <button type="submit" class="btn btn-primary">${esc(t('scan.confirmNextBtn'))}</button>
        </div>`}
      </div>
      </fieldset>
    </form>

    <div class="cand-lookup-section">
      <div class="cand-lookup-head">
        <strong class="cand-lookup-title">${esc(t('scan.lookupTitle'))}</strong>
        <button type="button" class="btn btn-sm" id="btn-refresh-lookup">${esc(t('scan.reSearchBtn'))}</button>
      </div>
      <div id="cand-matches" class="match-list" aria-live="polite">
        <div class="muted picker-status-note">${esc(t('scan.lookupInit'))}</div>
      </div>
    </div>
  `;
}

function wireGuidedPaneEvents(container, sess, cands, cand, currentIdx, signal) {
  const imgEl = document.getElementById('shelf-photo-img');
  const drawCrop = () => drawSpineCrop(imgEl, document.getElementById('spine-crop-canvas'), cand, spineRotationDeg);
  if (imgEl) {
    if (imgEl.complete && imgEl.naturalWidth > 0) {
      drawCrop();
    } else {
      imgEl.addEventListener('load', drawCrop, { once: true });
    }
  }

  document.getElementById('btn-rotate-crop')?.addEventListener('click', () => {
    spineRotationDeg = (spineRotationDeg + 90) % 360;
    drawCrop();
  });

  const loadMatches = async (customForm = false) => {
    const box = document.getElementById('cand-matches');
    if (!box) return;
    box.innerHTML = `<div class="muted picker-status-note">${esc(t('scan.lookupSearching'))}</div>`;
    try {
      let data;
      const reqOpts = signal ? { signal } : {};
      if (customForm) {
        const formEl = document.getElementById('cand-confirm-form');
        if (!formEl) return;
        const fd = new FormData(formEl);
        const qs = new URLSearchParams({
          isbn: String(fd.get('isbn13') || ''),
          title: String(fd.get('title') || ''),
          series: String(fd.get('series_name') || ''),
          volume: String(fd.get('volume_number') || ''),
          author: String(fd.get('authors') || ''),
          lang: String(fd.get('language') || ''),
        });
        data = await api('/api/lookup?' + qs.toString(), reqOpts);
      } else {
        data = await api(`/api/scans/${encodeURIComponent(sess.id)}/candidates/${encodeURIComponent(cand.id)}/lookup`, reqOpts);
      }
      if (signal?.aborted || activeCandidateId !== cand.id) return;
      renderMatchCards(box, Array.isArray(data?.matches) ? data.matches : []);
    } catch (err) {
      if (isAbortError(err) || signal?.aborted || activeCandidateId !== cand.id) return;
      box.innerHTML = `<div class="muted picker-status-note">${esc(t('scan.lookupUnavailable'))}</div>`;
    }
  };
  loadMatches(false);
  document.getElementById('btn-refresh-lookup')?.addEventListener('click', () => loadMatches(true));

  document.getElementById('btn-prev-cand')?.addEventListener('click', () => {
    if (currentIdx > 0) {
      activeCandidateId = cands[currentIdx - 1].id;
      renderReviewWorkspace(container, sess, signal);
    }
  });
  document.getElementById('btn-next-cand')?.addEventListener('click', () => {
    if (currentIdx < cands.length - 1) {
      activeCandidateId = cands[currentIdx + 1].id;
      renderReviewWorkspace(container, sess, signal);
    }
  });

  const advanceToNextPending = (updatedSess) => {
    const list = Array.isArray(updatedSess?.candidates) ? updatedSess.candidates : [];
    const nextPending = list.find((c, i) => i > currentIdx && c && c.status === 'pending')
      || list.find((c) => c && c.status === 'pending');
    if (nextPending) {
      activeCandidateId = nextPending.id;
      renderReviewWorkspace(container, updatedSess, signal);
    } else {
      toast(t('scan.allReviewedToast'));
      renderReviewWorkspace(container, updatedSess, signal);
    }
  };

  document.getElementById('btn-skip-cand')?.addEventListener('click', (e) => withSubmitLock(e.currentTarget, async () => {
    try {
      const updated = await api(`/api/scans/${encodeURIComponent(sess.id)}/candidates/${encodeURIComponent(cand.id)}/skip`, {
        method: 'POST',
      });
      if (!updated || typeof updated !== 'object') {
        throw new Error(t('app.requestFailed'));
      }
      if (signal?.aborted) return;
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
        if (!res || !res.item || !res.session) {
          throw new Error(t('app.requestFailed'));
        }
        if (signal?.aborted) return;
        toast(t('scan.savedItemToast', { title: res.item.title }));
        advanceToNextPending(res.session);
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  keyHandler = (e) => {
    if (e.ctrlKey || e.metaKey || e.altKey) return;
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
  const safeMatches = (Array.isArray(matches) ? matches : []).filter((m) => m && typeof m === 'object');
  if (!safeMatches.length) {
    box.innerHTML = `<div class="muted picker-status-note">${esc(t('scan.noMatches'))}</div>`;
    return;
  }
  box.innerHTML = safeMatches.map((m, idx) => {
    const safeCover = safeHttpUrl(m.cover_url);
    return `
    <button type="button" class="match-card" data-match-idx="${idx}" aria-pressed="false">
      ${safeCover ? `<img src="${esc(safeCover)}" alt="" loading="lazy" decoding="async" referrerpolicy="no-referrer">` : `<div class="match-card-placeholder"></div>`}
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
      const idx = Number(card.dataset.matchIdx);
      if (!Number.isInteger(idx) || idx < 0 || idx >= safeMatches.length) return;
      box.querySelectorAll('.match-card').forEach((c) => {
        c.classList.remove('selected');
        c.setAttribute('aria-pressed', 'false');
      });
      card.classList.add('selected');
      card.setAttribute('aria-pressed', 'true');
      const m = safeMatches[idx];
      const form = document.getElementById('cand-confirm-form');
      if (!form) return;
      if (m.authors && form.authors && !form.authors.value) form.authors.value = m.authors;
      if (m.publisher && form.publisher) form.publisher.value = m.publisher;
      if (m.isbn13 && form.isbn13) form.isbn13.value = m.isbn13;
      else if (m.isbn10 && form.isbn13 && !form.isbn13.value) form.isbn13.value = m.isbn10;
      if (m.language && form.language && !form.language.value) form.language.value = m.language;
      if (m.summary && form.summary) form.summary.value = m.summary;
      const safeMatchCover = safeHttpUrl(m.cover_url);
      if (safeMatchCover && form.cover_source_url) form.cover_source_url.value = safeMatchCover;
      if (m.published_year && form.published_year) form.published_year.value = String(m.published_year);
      toast(t('scan.appliedMatchToast'));
    });
  });

  if (safeMatches[0] && (safeMatches[0].cover_url || safeMatches[0].summary)) {
    box.querySelector('.match-card')?.click();
  }
}

function drawSpineCrop(img, canvas, cand, rotationDeg) {
  if (!img || !canvas || !cand || !img.naturalWidth || !img.naturalHeight) return;
  const w = img.naturalWidth;
  const h = img.naturalHeight;
  const xmin = clampCoord(cand.box_xmin);
  const ymin = clampCoord(cand.box_ymin);
  const xmax = Math.max(xmin, clampCoord(cand.box_xmax));
  const ymax = Math.max(ymin, clampCoord(cand.box_ymax));
  const padX = Math.round((xmax - xmin) * 0.15);
  const padY = Math.round((ymax - ymin) * 0.08);
  const x0 = Math.max(0, Math.floor(((xmin - padX) / 1000) * w));
  const y0 = Math.max(0, Math.floor(((ymin - padY) / 1000) * h));
  const x1 = Math.min(w, Math.ceil(((xmax + padX) / 1000) * w));
  const y1 = Math.min(h, Math.ceil(((ymax + padY) / 1000) * h));
  const sw = Math.max(10, x1 - x0);
  const sh = Math.max(10, y1 - y0);

  const rotated = rotationDeg === 90 || rotationDeg === 270;
  canvas.width = rotated ? sh : sw;
  canvas.height = rotated ? sw : sh;
  const ctx = canvas.getContext('2d');
  if (!ctx) return;
  ctx.save();
  ctx.translate(canvas.width / 2, canvas.height / 2);
  ctx.rotate((rotationDeg * Math.PI) / 180);
  ctx.drawImage(img, x0, y0, sw, sh, -sw / 2, -sh / 2, sw, sh);
  ctx.restore();
}
