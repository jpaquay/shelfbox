import { api, applyDynamicVisuals, coverImgUrl, esc, toast, openItemDetail, isAbortError, withSubmitLock } from '../app.js';
import { isDemoMode } from '../auth.js';
import { getLocale, t, tHtml, tItemType, tItemTypeShort, tReadingStatus } from '../i18n.js';

const MAX_VOLUME_PILLS = 80;

const seriesUiState = {
  q: '',
  filter: 'all', // 'all' | 'gaps' | 'complete'
  sort: 'owned_desc', // 'owned_desc' | 'name_asc' | 'missing_desc'
};

let seriesFetchController = null;
let seriesDebounceTimer = null;

export async function renderSeries(container, selectedSeriesId, opts = {}) {
  if (seriesDebounceTimer) {
    clearTimeout(seriesDebounceTimer);
    seriesDebounceTimer = null;
  }
  if (seriesFetchController) {
    seriesFetchController.abort();
  }
  const controller = new AbortController();
  seriesFetchController = controller;
  const parentSignal = opts.signal || null;
  if (parentSignal) {
    if (parentSignal.aborted) {
      controller.abort();
      return;
    }
    parentSignal.addEventListener('abort', () => {
      controller.abort();
      if (seriesDebounceTimer) {
        clearTimeout(seriesDebounceTimer);
        seriesDebounceTimer = null;
      }
    }, { once: true });
  }
  const { signal } = controller;

  const activeEl = document.activeElement;
  const preserveSearchFocus = Boolean(opts.fromSearch || (activeEl && activeEl.id === 'series-search'));
  const savedSelStart = preserveSearchFocus && activeEl && typeof activeEl.selectionStart === 'number'
    ? activeEl.selectionStart
    : null;
  const savedSelEnd = preserveSearchFocus && activeEl && typeof activeEl.selectionEnd === 'number'
    ? activeEl.selectionEnd
    : null;

  let data;
  try {
    data = await api('/api/series', { signal });
  } catch (err) {
    if (isAbortError(err) || signal.aborted) return;
    throw err;
  }
  if (signal.aborted) return;
  const allSeries = (Array.isArray(data?.series) ? data.series : []).filter((sr) => sr && typeof sr === 'object' && (sr.owned_count > 0 || sr.wishlist_count > 0));

  let detail = null;
  if (selectedSeriesId) {
    try {
      detail = await api('/api/series/' + encodeURIComponent(selectedSeriesId), { signal });
    } catch (err) {
      if (isAbortError(err) || signal.aborted) return;
      detail = null;
    }
  }
  if (signal.aborted) return;

  const withGapsCount = allSeries.filter((s) => (s.missing_volumes || []).length > 0).length;
  const completeCount = allSeries.length - withGapsCount;
  const totalMissingVols = allSeries.reduce((acc, s) => acc + (s.missing_volumes || []).length, 0);

  const qLower = seriesUiState.q.trim().toLowerCase();
  const computeFiltered = () => {
    const list = allSeries.filter((sr) => {
      if (seriesUiState.filter === 'gaps' && (sr.missing_volumes || []).length === 0) return false;
      if (seriesUiState.filter === 'complete' && (sr.missing_volumes || []).length > 0) return false;
      if (qLower || seriesUiState.q.trim()) {
        const ql = seriesUiState.q.trim().toLowerCase();
        const hay = `${sr.name} ${sr.publisher || ''}`.toLowerCase();
        if (!hay.includes(ql)) return false;
      }
      return true;
    });
    const loc = getLocale();
    list.sort((a, b) => {
      const aName = String(a?.name || '');
      const bName = String(b?.name || '');
      if (seriesUiState.sort === 'owned_desc') {
        if ((Number(b.owned_count) || 0) !== (Number(a.owned_count) || 0)) return (Number(b.owned_count) || 0) - (Number(a.owned_count) || 0);
        return aName.localeCompare(bName, loc);
      }
      if (seriesUiState.sort === 'missing_desc') {
        const am = Array.isArray(a.missing_volumes) ? a.missing_volumes.length : 0;
        const bm = Array.isArray(b.missing_volumes) ? b.missing_volumes.length : 0;
        if (bm !== am) return bm - am;
        return aName.localeCompare(bName, loc);
      }
      return aName.localeCompare(bName, loc);
    });
    return list;
  };

  const renderGridHTML = (filtered) => (
    filtered.length === 0
      ? `<div class="panel empty-state"><p>${esc(t('series.empty'))}</p></div>`
      : `<div class="series-grid">
          ${filtered.map((sr) => renderSeriesCard(sr)).join('')}
        </div>`
  );

  const wireGridEvents = (scopeEl) => {
    scopeEl.querySelectorAll('img.series-card-img, .series-items-grid .cover-frame img').forEach((img) => {
      img.addEventListener('error', () => {
        const ph = document.createElement('div');
        ph.className = 'cover-placeholder';
        const strong = document.createElement('strong');
        strong.textContent = img.getAttribute('alt') || '';
        ph.appendChild(strong);
        img.replaceWith(ph);
      }, { once: true });
    });

    scopeEl.querySelectorAll('[data-open-series]').forEach((el) => {
      el.addEventListener('click', () => {
        window.location.hash = '#/series/' + encodeURIComponent(el.dataset.openSeries);
      });
    });

    scopeEl.querySelectorAll('[data-wishlist-vol]').forEach((btn) => {
      btn.addEventListener('click', async (e) => {
        e.stopPropagation();
        const sid = btn.dataset.seriesId;
        const vol = Number(btn.dataset.wishlistVol);
        btn.disabled = true;
        try {
          await api(`/api/series/${encodeURIComponent(sid)}/wishlist-missing`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ volume: vol }),
          });
          toast(t('series.addedWishlistToast', { vol }));
          renderSeries(container, selectedSeriesId, { signal: parentSignal });
        } catch (err) {
          toast(err.message, true);
          btn.disabled = false;
        }
      });
    });
  };

  container.innerHTML = `
    <div class="series-page-head">
      <div>
        <h1 class="page-heading">${esc(t('series.heading'))}</h1>
        <p class="muted series-summary-line">
          ${tHtml('series.summaryHtml', { total: allSeries.length, complete: completeCount, withGaps: withGapsCount, missingVols: totalMissingVols })}
        </p>
      </div>
    </div>

    ${detail ? renderSeriesDetail(detail) : ''}

    <div class="toolbar">
      <div class="search-box">
        <input type="search" id="series-search" aria-label="${esc(t('series.searchAria'))}" placeholder="${esc(t('series.searchPlaceholder'))}" value="${esc(seriesUiState.q)}">
        <button type="button" class="search-clear-btn" id="btn-series-search-clear" aria-label="${esc(t('series.clearSearchAria'))}" ${seriesUiState.q ? '' : 'hidden'}>×</button>
      </div>
      <div class="pill-bar">
        <button type="button" class="pill ${seriesUiState.filter === 'all' ? 'active' : ''}" aria-pressed="${seriesUiState.filter === 'all' ? 'true' : 'false'}" data-sfilter="all">${esc(t('series.filterAll', { count: allSeries.length }))}</button>
        <button type="button" class="pill ${seriesUiState.filter === 'gaps' ? 'active' : ''}" aria-pressed="${seriesUiState.filter === 'gaps' ? 'true' : 'false'}" data-sfilter="gaps">${esc(t('series.filterGaps', { count: withGapsCount }))}</button>
        <button type="button" class="pill ${seriesUiState.filter === 'complete' ? 'active' : ''}" aria-pressed="${seriesUiState.filter === 'complete' ? 'true' : 'false'}" data-sfilter="complete">${esc(t('series.filterComplete', { count: completeCount }))}</button>
      </div>
      <select id="series-sort" class="toolbar-select-auto" aria-label="${esc(t('series.sortAria'))}">
        <option value="owned_desc" ${seriesUiState.sort === 'owned_desc' ? 'selected' : ''}>${esc(t('series.sortOwned'))}</option>
        <option value="missing_desc" ${seriesUiState.sort === 'missing_desc' ? 'selected' : ''}>${esc(t('series.sortMissing'))}</option>
        <option value="name_asc" ${seriesUiState.sort === 'name_asc' ? 'selected' : ''}>${esc(t('series.sortName'))}</option>
      </select>
    </div>

    <div id="series-results" aria-live="polite">
      ${renderGridHTML(computeFiltered())}
    </div>
  `;

  const resultsEl = document.getElementById('series-results');
  const updateGridOnly = () => {
    if (!resultsEl) return;
    resultsEl.innerHTML = renderGridHTML(computeFiltered());
    applyDynamicVisuals(resultsEl);
    wireGridEvents(resultsEl);
  };
  applyDynamicVisuals(container);
  if (resultsEl) wireGridEvents(resultsEl);

  const sInput = document.getElementById('series-search');
  const sClear = document.getElementById('btn-series-search-clear');
  let isComposing = false;
  sInput?.addEventListener('compositionstart', () => { isComposing = true; });
  sInput?.addEventListener('compositionend', () => {
    isComposing = false;
    if (sClear) sClear.hidden = !sInput.value;
    clearTimeout(seriesDebounceTimer);
    seriesDebounceTimer = setTimeout(() => {
      seriesUiState.q = sInput.value;
      updateGridOnly();
    }, 150);
  });
  sInput?.addEventListener('input', () => {
    if (sClear) sClear.hidden = !sInput.value;
    if (isComposing) return;
    clearTimeout(seriesDebounceTimer);
    seriesDebounceTimer = setTimeout(() => {
      seriesUiState.q = sInput.value;
      updateGridOnly();
    }, 150);
  });
  sInput?.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && sInput.value) {
      e.preventDefault();
      e.stopPropagation();
      clearTimeout(seriesDebounceTimer);
      sInput.value = '';
      if (sClear) sClear.hidden = true;
      seriesUiState.q = '';
      updateGridOnly();
    }
  });
  sClear?.addEventListener('click', () => {
    clearTimeout(seriesDebounceTimer);
    sInput.value = '';
    sClear.hidden = true;
    sInput.focus();
    seriesUiState.q = '';
    updateGridOnly();
  });

  if (preserveSearchFocus && sInput) {
    sInput.focus();
    const posStart = savedSelStart !== null ? Math.min(savedSelStart, sInput.value.length) : sInput.value.length;
    const posEnd = savedSelEnd !== null ? Math.min(savedSelEnd, sInput.value.length) : posStart;
    sInput.setSelectionRange(posStart, posEnd);
  }

  container.querySelectorAll('[data-sfilter]').forEach((btn) => {
    btn.addEventListener('click', () => {
      seriesUiState.filter = btn.dataset.sfilter;
      container.querySelectorAll('[data-sfilter]').forEach((b) => {
        const active = b.dataset.sfilter === seriesUiState.filter;
        b.classList.toggle('active', active);
        b.setAttribute('aria-pressed', active ? 'true' : 'false');
      });
      updateGridOnly();
    });
  });

  document.getElementById('series-sort')?.addEventListener('change', (e) => {
    seriesUiState.sort = e.target.value;
    updateGridOnly();
  });

  if (detail) {
    wireGridEvents(container);
  }

  const editForm = document.getElementById('series-edit-form');
  if (editForm && detail) {
    editForm.addEventListener('submit', (e) => {
      e.preventDefault();
      withSubmitLock(editForm, async () => {
        const fd = new FormData(editForm);
        const expRaw = fd.get('expected_total').trim();
        const exp = expRaw === '' ? null : Number(expRaw);
        try {
          await api('/api/series/' + encodeURIComponent(detail.id), {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              item_type: fd.get('item_type'),
              publisher: fd.get('publisher'),
              expected_total: exp,
              notes: fd.get('notes'),
            }),
          });
          toast(t('series.updatedToast'));
          renderSeries(container, detail.id, { signal: parentSignal });
        } catch (err) {
          toast(err.message, true);
        }
      });
    });
  }

  container.querySelectorAll('button[data-item-id]').forEach((btn) => {
    btn.addEventListener('click', () => openItemDetail(btn.dataset.itemId));
  });
}

function renderSeriesCard(sr) {
  const ownedVols = Array.isArray(sr.owned_volumes) ? sr.owned_volumes : [];
  const denom = Number(sr.expected_total) || Number(sr.max_volume) || Number(sr.owned_count) || 0;
  const pct = denom > 0 ? Math.min(100, Math.round((ownedVols.length / denom) * 100)) : 100;
  const coverSrc = coverImgUrl(sr);

  return `
    <div class="panel series-card">
      <div class="series-card-top">
        <div class="series-card-thumb">
          ${coverSrc
            ? `<img src="${esc(coverSrc)}" alt="${esc(sr.name)}" width="56" height="82" loading="lazy" decoding="async" class="series-card-img">`
            : `<span class="muted series-card-type-fallback">${esc(tItemTypeShort(sr.item_type))}</span>`
          }
        </div>
        <div class="series-card-meta">
          <div class="series-card-title-row">
            <button type="button" class="series-title-btn" data-open-series="${esc(sr.id)}">${esc(sr.name)}</button>
            <span class="badge">${esc(tItemType(sr.item_type))}</span>
          </div>
          <div class="muted series-card-sub">
            ${sr.publisher ? esc(sr.publisher) + ' · ' : ''}
            ${esc(t('series.ownedCount', { count: sr.owned_count }))}${sr.expected_total ? esc(t('series.totalSuffix', { count: sr.expected_total })) : ''}${sr.wishlist_count ? esc(t('series.wishlistSuffix', { count: sr.wishlist_count })) : ''}
          </div>
          <div class="progress-track" role="progressbar" aria-label="${esc(sr.name)}" aria-valuenow="${pct}" aria-valuemin="0" aria-valuemax="100"><div class="progress-fill" data-progress-pct="${pct}"></div></div>
        </div>
      </div>

      ${renderVolumePills(sr)}

      <div class="series-card-actions">
        <button type="button" class="btn btn-sm" data-open-series="${esc(sr.id)}">${esc(t('series.openDetails'))}</button>
      </div>
    </div>
  `;
}

function renderVolumePills(sr) {
  const owned = new Set(sr.owned_volumes || []);
  const wish = new Set(sr.wishlist_volumes || []);
  const missing = new Set(sr.missing_volumes || []);
  const maxV = Math.max(sr.max_volume || 0, sr.expected_total || 0);
  if (maxV === 0) return '';
  const demo = isDemoMode();

  const pills = [];
  for (let v = 1; v <= Math.min(maxV, MAX_VOLUME_PILLS); v++) {
    if (owned.has(v)) {
      pills.push(`<span class="vol-pill owned" title="${esc(t('series.volOwnedTitle'))}">#${v}</span>`);
    } else if (wish.has(v)) {
      pills.push(`<span class="vol-pill wishlist" title="${esc(t('series.volWishlistTitle'))}">#${v}</span>`);
    } else if (missing.has(v)) {
      pills.push(`<button type="button" class="vol-pill missing" data-series-id="${esc(sr.id)}" data-wishlist-vol="${v}" title="${esc(demo ? t('demo.readOnlyBadge') : t('series.volMissingTitle', { vol: v }))}" ${demo ? 'disabled' : ''}>+ #${v}</button>`);
    }
  }
  if (maxV > MAX_VOLUME_PILLS) {
    const remaining = maxV - MAX_VOLUME_PILLS;
    pills.push(`<span class="vol-pill more" title="${esc(t('series.volMoreTitle', { shown: MAX_VOLUME_PILLS, total: maxV }))}">${esc(t('series.volMoreLabel', { count: remaining, total: maxV }))}</span>`);
  }
  return `<div class="vol-pills">${pills.join('')}</div>`;
}

function renderSeriesDetail(sr) {
  const demo = isDemoMode();
  return `
    <div class="panel series-detail-panel">
      <div class="series-detail-head">
        <div>
          <h2 class="series-detail-title">${esc(sr.name)} ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : ''}</h2>
          <span class="muted">${esc(t('series.detailStats', { owned: sr.owned_count, missing: (sr.missing_volumes || []).length }))}</span>
        </div>
        <a href="#/series" class="btn btn-sm">${esc(t('series.backAll'))}</a>
      </div>

      ${renderVolumePills(sr)}

      <form id="series-edit-form" class="form-grid series-edit-form">
        <fieldset ${demo ? 'disabled' : ''} class="fieldset-contents">
        <label class="field">${esc(t('series.fieldType'))}
          <select name="item_type">
            ${['comic', 'manga', 'graphic_novel', 'book', 'magazine'].map((tp) => `<option value="${tp}" ${sr.item_type === tp ? 'selected' : ''}>${esc(tItemType(tp))}</option>`).join('')}
          </select>
        </label>
        <label class="field">${esc(t('series.fieldExpectedTotal'))}
          <input type="number" name="expected_total" min="1" max="500" placeholder="${esc(t('series.expectedTotalPlaceholder'))}" value="${esc(sr.expected_total || '')}">
        </label>
        <label class="field">${esc(t('series.fieldPublisher'))}
          <input type="text" name="publisher" value="${esc(sr.publisher)}">
        </label>
        <label class="field">${esc(t('series.fieldNotes'))}
          <input type="text" name="notes" value="${esc(sr.notes)}">
        </label>
        <div class="full">
          ${demo ? '' : `<button type="submit" class="btn btn-primary btn-sm">${esc(t('series.saveBtn'))}</button>`}
        </div>
        </fieldset>
      </form>

      <div class="items-grid series-items-grid">
        ${(Array.isArray(sr.items) ? sr.items : []).map((it) => {
          const itemCover = coverImgUrl(it);
          return `
          <article class="book-card">
            <div class="cover-frame">
              ${itemCover
                ? `<img src="${esc(itemCover)}" alt="${esc(it.title)}" width="200" height="300" loading="lazy" decoding="async">`
                : `<div class="cover-placeholder"><strong>${esc(it.title)}</strong></div>`
              }
              ${it.volume_number ? `<span class="vol-badge">#${esc(it.volume_number)}</span>` : ''}
            </div>
            <div class="book-card-body">
              <button type="button" class="book-card-btn" data-item-id="${esc(it.id)}">${esc(it.title)}</button>
              <div class="book-card-footer">
                <span class="badge badge-${esc(it.reading_status)}">${esc(tReadingStatus(it.reading_status))}</span>
              </div>
            </div>
          </article>
        `;
        }).join('')}
      </div>
    </div>
  `;
}
