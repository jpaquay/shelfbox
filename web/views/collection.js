import { api, applyDynamicVisuals, coverImgUrl, esc, prefersReducedMotion, safeColor, state, toast, navigate, openItemDetail, openQuickAdd, refreshRefs, isAbortError } from '../app.js';
import { isDemoMode } from '../auth.js';
import { t, tHtml, tItemType, tItemTypeShort, tReadingStatus } from '../i18n.js';

const COVER_PALETTE_COUNT = 6;

const MAX_ENRICH_POLLS = 15;

const CLEARABLE_FILTER_KEYS = new Set([
  'q', 'item_type', 'location_id', 'label_id', 'series_id',
  'reading_status', 'cover_status', 'loaned',
]);

const READING_STATUS_CLASSES = new Set([
  'unread', 'reading', 'read', 'abandoned', 'wishlist',
]);

function safeCount(v) {
  const n = Number(v);
  return Number.isFinite(n) && n >= 0 ? Math.floor(n) : 0;
}

function safeRating(v) {
  const n = Number(v);
  return Number.isFinite(n) ? Math.max(0, Math.min(5, Math.round(n))) : 0;
}

function statusBadgeClass(status) {
  return typeof status === 'string' && READING_STATUS_CLASSES.has(status) ? `badge-${status}` : '';
}

function validObjects(arr) {
  return Array.isArray(arr) ? arr.filter((x) => x && typeof x === 'object') : [];
}

let enrichPollTimer = null;
let collectionFetchController = null;
let searchDebounceTimer = null;
let lastTotal = 0;

function hashPaletteIndex(seed) {
  let h = 0;
  const s = String(seed || 'shelfbox');
  for (let i = 0; i < s.length; i++) {
    h = (h * 31 + s.charCodeAt(i)) >>> 0;
  }
  return h % COVER_PALETTE_COUNT;
}

function renderPlaceholderCover(it) {
  const item = it && typeof it === 'object' ? it : {};
  const palIdx = hashPaletteIndex(item.series_name || item.publisher || item.title);
  const typeTag = tItemTypeShort(item.item_type);
  const sub = item.authors || item.illustrators || item.publisher || '';
  return `
    <div class="cover-spine-art cover-pal-${palIdx}">
      <div class="cover-spine-binding"></div>
      <div class="cover-spine-inner">
        <div class="cover-spine-top">
          <span class="cover-spine-type">${esc(typeTag)}</span>
          ${item.series_name ? `<span class="cover-spine-series">${esc(item.series_name)}</span>` : ''}
        </div>
        <strong class="cover-spine-title">${esc(item.title)}</strong>
        <div class="cover-spine-bottom">
          ${sub ? `<span>${esc(sub)}</span>` : ''}
        </div>
      </div>
    </div>
  `;
}

function renderSkeletonGrid(count = 12) {
  return `
    <div class="items-grid" aria-hidden="true">
      ${Array.from({ length: count }, () => `
        <div class="book-card skeleton-card">
          <div class="cover-frame skeleton-box"></div>
          <div class="book-card-body">
            <div class="skeleton-line short"></div>
            <div class="skeleton-line"></div>
            <div class="skeleton-line mid"></div>
          </div>
        </div>
      `).join('')}
    </div>
  `;
}

function hasActiveFilter(f) {
  return Boolean(
    f.q || f.location_id || f.label_id || f.item_type || f.reading_status || f.cover_status || f.loaned || f.series_id,
  );
}

function renderStatsAndProgressHTML(st, f) {
  const stats = st && typeof st === 'object' ? st : {};
  const totalItems = safeCount(stats.total_items);
  const wishlistCount = safeCount(stats.wishlist_count);
  const missingCovers = safeCount(stats.missing_covers);
  const booksCount = safeCount(stats.books_count);
  const comicsCount = safeCount(stats.comics_count);
  const seriesCount = safeCount(stats.series_count);
  const loanedCount = safeCount(stats.loaned_count);
  const totalOwned = Math.max(0, totalItems - wishlistCount);
  const coveredCount = Math.max(0, totalOwned - missingCovers);
  const coverPct = totalOwned > 0 ? Math.round((coveredCount / totalOwned) * 100) : 0;
  const coversProgressKey = stats.blob_backend === 'gcs'
    ? 'collection.coversProgressCloudHtml'
    : 'collection.coversProgressHtml';

  return `
    <div class="stats-strip">
      <div class="stat-card"><div class="stat-val">${esc(totalOwned)}${wishlistCount ? `<span class="stat-sub"> +${esc(wishlistCount)}</span>` : ''}</div><div class="stat-lbl">${esc(t('collection.statTotal'))}</div></div>
      <div class="stat-card"><div class="stat-val">${esc(booksCount)}</div><div class="stat-lbl">${esc(t('collection.statBooks'))}</div></div>
      <div class="stat-card"><div class="stat-val">${esc(comicsCount)}</div><div class="stat-lbl">${esc(t('collection.statComics'))}</div></div>
      <div class="stat-card"><div class="stat-val">${esc(seriesCount)}</div><div class="stat-lbl">${esc(t('collection.statSeries'))}</div></div>
      <div class="stat-card"><div class="stat-val">${esc(coveredCount)}<span class="stat-sub">/${esc(totalOwned)}</span></div><div class="stat-lbl">${esc(t('collection.statCovers', { pct: coverPct }))}</div></div>
      <div class="stat-card"><div class="stat-val">${esc(loanedCount)}</div><div class="stat-lbl">${esc(t('collection.statLoaned'))}</div></div>
    </div>

    ${totalOwned > 0 ? `
      <div class="cover-progress-bar-wrap">
        <div class="cover-progress-meta">
          <span>${tHtml(coversProgressKey, { covered: coveredCount, total: totalOwned, pct: coverPct })}${missingCovers ? ` · <span class="muted">${esc(t('collection.coversMissing', { count: missingCovers }))}</span>` : ''}</span>
          <div class="row-actions">
            ${missingCovers ? `<button type="button" class="btn btn-sm ${f.cover_status === 'missing_cover' ? 'btn-primary' : ''}" id="btn-filter-missing-covers" aria-pressed="${f.cover_status === 'missing_cover' ? 'true' : 'false'}">${esc(t('collection.viewMissing', { count: missingCovers }))}</button>` : ''}
            ${missingCovers && !isDemoMode() ? `<button type="button" class="btn btn-sm btn-blue" id="btn-collect-covers">${esc(t('collection.collectCovers'))}</button>` : ''}
          </div>
        </div>
        <div class="progress-track cover-progress-track" role="progressbar" aria-label="${esc(t('collection.statCovers', { pct: coverPct }))}" aria-valuenow="${coverPct}" aria-valuemin="0" aria-valuemax="100"><div class="progress-fill" data-progress-pct="${coverPct}"></div></div>
      </div>
    ` : ''}
  `;
}

function renderActiveFilterChips(f, items) {
  const chips = [];
  const locations = validObjects(state.locations);
  const labels = validObjects(state.labels);
  const validItems = validObjects(items);
  if (f.q) {
    chips.push({ key: 'q', label: `"${f.q}"` });
  }
  if (f.item_type) {
    chips.push({ key: 'item_type', label: t('collection.filterChipType', { val: tItemType(f.item_type) }) });
  }
  if (f.location_id) {
    const loc = locations.find((l) => l.id === f.location_id);
    chips.push({ key: 'location_id', label: t('collection.filterChipLocation', { val: loc ? loc.path : f.location_id }) });
  }
  if (f.label_id) {
    const lb = labels.find((l) => l.id === f.label_id);
    chips.push({ key: 'label_id', label: t('collection.filterChipLabel', { val: lb ? lb.name : f.label_id }), color: lb ? safeColor(lb.color) : '' });
  }
  if (f.series_id) {
    const sName = validItems.find((i) => i.series_id === f.series_id)?.series_name || f.series_id;
    chips.push({ key: 'series_id', label: t('collection.filterChipSeries', { val: sName }) });
  }
  if (f.reading_status) {
    chips.push({ key: 'reading_status', label: t('collection.filterChipStatus', { val: tReadingStatus(f.reading_status) }) });
  }
  if (f.cover_status) {
    const covLbl = f.cover_status === 'with_cover' ? t('collection.filterWithCovers') : t('collection.filterMissingCovers');
    chips.push({ key: 'cover_status', label: t('collection.filterChipCover', { val: covLbl }) });
  }
  if (f.loaned === 'true') {
    chips.push({ key: 'loaned', label: t('collection.filterChipLoaned') });
  }
  if (!chips.length) return '';

  return `
    <div class="active-filters-bar" role="region" aria-label="${esc(t('collection.filtersActive'))}">
      ${chips.map((c) => `
        <button type="button" class="filter-chip" data-clear-chip="${esc(c.key)}" aria-label="${esc(t('collection.removeFilterAria', { filter: c.label }))}">
          ${c.color ? `<span class="label-dot label-dot-chip" data-bg-color="${esc(c.color)}"></span>` : ''}
          <span>${esc(c.label)}</span>
          <span aria-hidden="true">×</span>
        </button>
      `).join('')}
    </div>
  `;
}

function renderResultsHTML(items, total, f, st) {
  const validItems = validObjects(items);
  const safeTotal = safeCount(total);
  const limit = safeCount(f.limit) > 0 ? safeCount(f.limit) : 120;
  const offset = safeCount(f.offset);
  const startNum = safeTotal === 0 ? 0 : offset + 1;
  const endNum = Math.min(offset + validItems.length, safeTotal);

  return `
    ${renderActiveFilterChips(f, validItems)}
    <div class="pager-bar">
      <span class="muted">${tHtml('collection.showingRange', { start: startNum, end: endNum, total: safeTotal })}</span>
      ${safeTotal > limit ? `
        <div class="row-actions">
          <button type="button" class="btn btn-sm" id="btn-prev-page" ${offset <= 0 ? 'disabled' : ''}>${esc(t('collection.prev'))}</button>
          <span class="muted pager-meta">${esc(t('collection.pageOf', { page: Math.floor(offset / limit) + 1, pages: Math.max(1, Math.ceil(safeTotal / limit)) }))}</span>
          <button type="button" class="btn btn-sm" id="btn-next-page" ${offset + validItems.length >= safeTotal ? 'disabled' : ''}>${esc(t('collection.next'))}</button>
        </div>
      ` : ''}
    </div>

    ${validItems.length === 0 ? renderEmpty(safeCount(st?.total_items)) : (f.viewMode === 'table' ? renderTable(validItems) : renderGrid(validItems))}

    ${safeTotal > limit ? `
      <div class="pager-bar pager-bar-bottom">
        <span class="muted">${tHtml('collection.showingRangeShort', { start: startNum, end: endNum, total: safeTotal })}</span>
        <div class="row-actions">
          <button type="button" class="btn btn-sm" id="btn-prev-page-bot" ${offset <= 0 ? 'disabled' : ''}>${esc(t('collection.prev'))}</button>
          <button type="button" class="btn btn-sm" id="btn-next-page-bot" ${offset + validItems.length >= safeTotal ? 'disabled' : ''}>${esc(t('collection.next'))}</button>
        </div>
      </div>
    ` : ''}
  `;
}

function syncFilterControlStates(container, f, st) {
  const anyQuickOrSide = Boolean(f.location_id || f.label_id || f.loaned || f.reading_status || f.cover_status);
  const badge = container.querySelector('.filter-details > summary .badge');
  if (badge) badge.hidden = !anyQuickOrSide;

  container.querySelectorAll('[data-quick]').forEach((btn) => {
    const qk = btn.dataset.quick;
    let active = false;
    if (qk === 'all') active = !f.location_id && !f.label_id && !f.loaned && !f.reading_status && !f.cover_status;
    else if (qk === 'with_cover' || qk === 'missing_cover') active = f.cover_status === qk;
    else if (qk === 'loaned') active = f.loaned === 'true';
    else if (qk === 'wishlist' || qk === 'reading') active = f.reading_status === qk;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-pressed', active ? 'true' : 'false');
  });

  container.querySelectorAll('[data-loc]').forEach((btn) => {
    const active = String(f.location_id || '') === btn.dataset.loc;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-pressed', active ? 'true' : 'false');
  });

  container.querySelectorAll('[data-lbl]').forEach((btn) => {
    const active = String(f.label_id || '') === btn.dataset.lbl;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-pressed', active ? 'true' : 'false');
  });

  container.querySelectorAll('[data-type]').forEach((btn) => {
    const active = f.item_type === btn.dataset.type;
    btn.classList.toggle('active', active);
    btn.setAttribute('aria-pressed', active ? 'true' : 'false');
  });

  const clearBtn = document.getElementById('btn-clear-filters');
  if (clearBtn) {
    clearBtn.hidden = !hasActiveFilter(f);
  }

  const missingBtn = document.getElementById('btn-filter-missing-covers');
  if (missingBtn) {
    const active = f.cover_status === 'missing_cover';
    missingBtn.classList.toggle('btn-primary', active);
    missingBtn.setAttribute('aria-pressed', active ? 'true' : 'false');
  }

  const viewBtn = document.getElementById('btn-view-toggle');
  if (viewBtn) {
    viewBtn.textContent = f.viewMode === 'grid' ? t('collection.tableView') : t('collection.gridView');
    viewBtn.setAttribute('aria-pressed', f.viewMode === 'table' ? 'true' : 'false');
  }

  const searchInput = document.getElementById('col-search');
  if (searchInput && document.activeElement !== searchInput && searchInput.value !== f.q) {
    searchInput.value = f.q;
  }
  const searchClear = document.getElementById('btn-col-search-clear');
  if (searchClear) {
    searchClear.hidden = !((searchInput && searchInput.value) || f.q);
  }

  const sortSel = document.getElementById('col-sort');
  if (sortSel && sortSel.value !== f.sort) sortSel.value = f.sort;
  const limitSel = document.getElementById('col-limit');
  if (limitSel && Number(limitSel.value) !== (f.limit || 120)) limitSel.value = String(f.limit || 120);
}

function wireResultsEvents(container, items, total, f, parentSignal) {
  const resultsEl = document.getElementById('col-results');
  if (!resultsEl) return;

  const limit = f.limit || 120;
  const offset = f.offset || 0;
  const scrollTop = () => window.scrollTo({ top: 0, behavior: prefersReducedMotion() ? 'auto' : 'smooth' });

  const goPrev = () => {
    f.offset = Math.max(0, offset - limit);
    fetchAndUpdateResults(container, parentSignal);
    scrollTop();
  };
  const goNext = () => {
    if (offset + items.length < total) {
      f.offset = offset + limit;
      fetchAndUpdateResults(container, parentSignal);
      scrollTop();
    }
  };
  document.getElementById('btn-prev-page')?.addEventListener('click', goPrev);
  document.getElementById('btn-prev-page-bot')?.addEventListener('click', goPrev);
  document.getElementById('btn-next-page')?.addEventListener('click', goNext);
  document.getElementById('btn-next-page-bot')?.addEventListener('click', goNext);

  resultsEl.querySelectorAll('[data-clear-chip]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const k = btn.dataset.clearChip;
      if (!CLEARABLE_FILTER_KEYS.has(k)) return;
      f[k] = '';
      f.offset = 0;
      if (k === 'q') {
        const searchEl = document.getElementById('col-search');
        if (searchEl) searchEl.value = '';
      }
      fetchAndUpdateResults(container, parentSignal);
    });
  });

  document.getElementById('btn-empty-scan')?.addEventListener('click', () => navigate('#/scan'));
  document.getElementById('btn-empty-add')?.addEventListener('click', () => openQuickAdd());

  const validItems = validObjects(items);
  const itemById = new Map(validItems.map((it) => [String(it.id), it]));
  resultsEl.querySelectorAll('img.col-cover-img').forEach((img) => {
    img.addEventListener('error', () => {
      const id = img.dataset.coverItemId;
      const it = itemById.get(id);
      if (!it) return;
      if (img.dataset.tableCover === '1') {
        const fallback = document.createElement('span');
        fallback.className = 'muted table-cover-empty';
        fallback.textContent = '—';
        img.replaceWith(fallback);
      } else {
        const fallback = document.createElement('div');
        fallback.className = 'cover-placeholder';
        const strong = document.createElement('strong');
        strong.textContent = it.title || '';
        fallback.appendChild(strong);
        img.replaceWith(fallback);
      }
    }, { once: true });
  });

  resultsEl.querySelectorAll('button[data-item-id]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (btn.dataset.itemId) openItemDetail(btn.dataset.itemId);
    });
  });

  resultsEl.querySelectorAll('tr.clickable-row[data-item-id]').forEach((row) => {
    row.addEventListener('click', (e) => {
      if (e.target.closest('button, a, input, select')) return;
      if (row.dataset.itemId) openItemDetail(row.dataset.itemId);
    });
  });

  applyDynamicVisuals(resultsEl);
}

async function fetchAndUpdateResults(container, parentSignal) {
  if (collectionFetchController) {
    collectionFetchController.abort();
  }
  const controller = new AbortController();
  collectionFetchController = controller;
  if (parentSignal) {
    if (parentSignal.aborted) {
      controller.abort();
      return;
    }
    parentSignal.addEventListener('abort', () => controller.abort(), { once: true });
  }
  const { signal } = controller;
  const f = state.collectionFilter;
  const st = state.stats || {};
  const resultsEl = document.getElementById('col-results');
  if (resultsEl) resultsEl.setAttribute('aria-busy', 'true');
  syncFilterControlStates(container, f, st);

  const params = new URLSearchParams();
  if (f.q) params.set('q', f.q);
  if (f.location_id) params.set('location_id', f.location_id);
  if (f.label_id) params.set('label_id', f.label_id);
  if (f.item_type) params.set('item_type', f.item_type);
  if (f.reading_status) params.set('reading_status', f.reading_status);
  if (f.cover_status) params.set('cover_status', f.cover_status);
  if (f.loaned) params.set('loaned', f.loaned);
  if (f.series_id) params.set('series_id', f.series_id);
  if (f.sort) params.set('sort', f.sort);
  params.set('limit', String(f.limit || 120));
  params.set('offset', String(f.offset || 0));

  let data;
  try {
    data = await api('/api/items?' + params.toString(), { signal });
  } catch (err) {
    if (isAbortError(err) || signal.aborted) return;
    if (resultsEl) {
      resultsEl.removeAttribute('aria-busy');
      resultsEl.innerHTML = `
        <div class="panel error-recovery-panel" role="alert">
          <p class="error-recovery-msg">${esc(err?.message || t('app.requestFailed'))}</p>
          <button type="button" class="btn btn-primary btn-sm" id="btn-col-retry">${esc(t('app.retryBtn'))}</button>
        </div>
      `;
      document.getElementById('btn-col-retry')?.addEventListener('click', () => fetchAndUpdateResults(container, parentSignal));
    }
    return;
  }
  if (signal.aborted) return;

  const items = validObjects(Array.isArray(data?.items) ? data.items : []);
  const total = safeCount(data?.total);
  state.lastItems = items;
  lastTotal = total;

  if (resultsEl) {
    resultsEl.removeAttribute('aria-busy');
    resultsEl.innerHTML = renderResultsHTML(items, total, f, st);
    wireResultsEvents(container, items, total, f, parentSignal);
  }
}

export async function renderCollection(container, opts = {}) {
  if (enrichPollTimer) {
    clearTimeout(enrichPollTimer);
    enrichPollTimer = null;
  }
  if (searchDebounceTimer) {
    clearTimeout(searchDebounceTimer);
    searchDebounceTimer = null;
  }
  const parentSignal = opts.signal || null;
  if (parentSignal) {
    if (parentSignal.aborted) return;
    parentSignal.addEventListener('abort', () => {
      if (enrichPollTimer) {
        clearTimeout(enrichPollTimer);
        enrichPollTimer = null;
      }
      if (searchDebounceTimer) {
        clearTimeout(searchDebounceTimer);
        searchDebounceTimer = null;
      }
    }, { once: true });
  }

  const st = state.stats || {};
  const f = state.collectionFilter;
  const locations = validObjects(state.locations);
  const labels = validObjects(state.labels);
  const limit = safeCount(f.limit) > 0 ? safeCount(f.limit) : 120;
  const totalOwned = Math.max(0, safeCount(st.total_items) - safeCount(st.wishlist_count));
  const coveredCount = Math.max(0, totalOwned - safeCount(st.missing_covers));
  const isDesktop = typeof window !== 'undefined' && window.matchMedia
    ? window.matchMedia('(min-width: 961px)').matches
    : true;
  const openFiltersDetails = isDesktop || Boolean(f.location_id || f.label_id || f.loaned || f.reading_status || f.cover_status);

  container.innerHTML = `
    <h1 class="sr-only">${esc(t('nav.collection'))}</h1>
    <div id="col-stats-wrap">${renderStatsAndProgressHTML(st, f)}</div>

    <div class="collection-layout">
      <aside class="sidebar" aria-label="${esc(t('collection.filtersSummary'))}">
        <details class="filter-details" ${openFiltersDetails ? 'open' : ''}>
          <summary>
            <span>${esc(t('collection.filtersSummary'))}</span>
            <span class="badge" ${(f.location_id || f.label_id || f.loaned || f.reading_status || f.cover_status) ? '' : 'hidden'}>${esc(t('collection.filtersActive'))}</span>
          </summary>
          <div class="filter-details-body">
            <div class="sidebar-section">
              <h2 class="sidebar-heading">${esc(t('collection.quickFilters'))}</h2>
              <ul class="side-list">
                <li><button type="button" class="side-item ${!f.location_id && !f.label_id && !f.loaned && !f.reading_status && !f.cover_status ? 'active' : ''}" aria-pressed="${!f.location_id && !f.label_id && !f.loaned && !f.reading_status && !f.cover_status ? 'true' : 'false'}" data-quick="all"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-layers"/></svg><span>${esc(t('collection.filterAll'))}</span></span><span class="side-count">${esc(safeCount(st.total_items))}</span></button></li>
                <li><button type="button" class="side-item ${f.cover_status === 'with_cover' ? 'active' : ''}" aria-pressed="${f.cover_status === 'with_cover' ? 'true' : 'false'}" data-quick="with_cover"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-image"/></svg><span>${esc(t('collection.filterWithCovers'))}</span></span><span class="side-count">${esc(coveredCount)}</span></button></li>
                <li><button type="button" class="side-item ${f.cover_status === 'missing_cover' ? 'active' : ''}" aria-pressed="${f.cover_status === 'missing_cover' ? 'true' : 'false'}" data-quick="missing_cover"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-image-off"/></svg><span>${esc(t('collection.filterMissingCovers'))}</span></span><span class="side-count">${esc(safeCount(st.missing_covers))}</span></button></li>
                <li><button type="button" class="side-item ${f.loaned === 'true' ? 'active' : ''}" aria-pressed="${f.loaned === 'true' ? 'true' : 'false'}" data-quick="loaned"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-share"/></svg><span>${esc(t('collection.filterLoaned'))}</span></span><span class="side-count">${esc(safeCount(st.loaned_count))}</span></button></li>
                <li><button type="button" class="side-item ${f.reading_status === 'wishlist' ? 'active' : ''}" aria-pressed="${f.reading_status === 'wishlist' ? 'true' : 'false'}" data-quick="wishlist"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-bookmark"/></svg><span>${esc(t('collection.filterWishlist'))}</span></span><span class="side-count">${esc(safeCount(st.wishlist_count))}</span></button></li>
                <li><button type="button" class="side-item ${f.reading_status === 'reading' ? 'active' : ''}" aria-pressed="${f.reading_status === 'reading' ? 'true' : 'false'}" data-quick="reading"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-book-open"/></svg><span>${esc(t('collection.filterReading'))}</span></span></button></li>
              </ul>
            </div>

            <div class="sidebar-section">
              <div class="sidebar-section-head">
                <h2 class="sidebar-heading sidebar-heading-inline">${esc(t('collection.locationsHeading'))}</h2>
                <a href="#/locations" class="muted sidebar-manage-link">${esc(t('collection.manageLink'))}</a>
              </div>
              <ul class="side-list">
                ${locations.length === 0 ? `<li class="muted sidebar-empty-note">${esc(t('collection.noLocations'))}</li>` : ''}
                ${locations.map((loc) => `
                  <li>
                    <button type="button" class="side-item ${String(f.location_id || '') === String(loc.id) ? 'active' : ''}" aria-pressed="${String(f.location_id || '') === String(loc.id) ? 'true' : 'false'}" data-loc="${esc(loc.id)}" title="${esc(loc.path)}">
                      <span class="truncate-text">${esc(loc.path)}</span>
                      <span class="side-count">${esc(safeCount(loc.total_count))}</span>
                    </button>
                  </li>
                `).join('')}
              </ul>
            </div>

            <div class="sidebar-section">
              <div class="sidebar-section-head">
                <h2 class="sidebar-heading sidebar-heading-inline">${esc(t('collection.labelsHeading'))}</h2>
                <a href="#/locations" class="muted sidebar-manage-link">${esc(t('collection.manageLink'))}</a>
              </div>
              <ul class="side-list">
                ${labels.length === 0 ? `<li class="muted sidebar-empty-note">${esc(t('collection.noLabels'))}</li>` : ''}
                ${labels.map((lb) => `
                  <li>
                    <button type="button" class="side-item ${String(f.label_id || '') === String(lb.id) ? 'active' : ''}" aria-pressed="${String(f.label_id || '') === String(lb.id) ? 'true' : 'false'}" data-lbl="${esc(lb.id)}">
                      <span class="side-label-main">
                        <span class="label-dot" data-bg-color="${esc(safeColor(lb.color))}"></span>${esc(lb.name)}
                      </span>
                      <span class="side-count">${esc(safeCount(lb.item_count))}</span>
                    </button>
                  </li>
                `).join('')}
              </ul>
            </div>
          </div>
        </details>
      </aside>

      <section>
        <div class="toolbar">
          <div class="search-box">
            <input type="search" id="col-search" aria-label="${esc(t('collection.searchAria'))}" placeholder="${esc(t('collection.searchPlaceholder'))}" value="${esc(f.q)}">
            <button type="button" class="search-clear-btn" id="btn-col-search-clear" aria-label="${esc(t('collection.clearSearchAria'))}" ${f.q ? '' : 'hidden'}>×</button>
          </div>
          <select id="col-sort" class="toolbar-select-auto" aria-label="${esc(t('collection.sortAria'))}">
            <option value="updated_desc" ${f.sort === 'updated_desc' ? 'selected' : ''}>${esc(t('collection.sortUpdated'))}</option>
            <option value="series_asc" ${f.sort === 'series_asc' ? 'selected' : ''}>${esc(t('collection.sortSeries'))}</option>
            <option value="title_asc" ${f.sort === 'title_asc' ? 'selected' : ''}>${esc(t('collection.sortTitle'))}</option>
            <option value="year_desc" ${f.sort === 'year_desc' ? 'selected' : ''}>${esc(t('collection.sortYear'))}</option>
          </select>
          <select id="col-limit" class="toolbar-select-auto" aria-label="${esc(t('collection.itemsPerPageAria'))}">
            ${[60, 120, 240, 500, 1000].map((n) => `<option value="${n}" ${limit === n ? 'selected' : ''}>${esc(t('collection.perPage', { n }))}</option>`).join('')}
          </select>
          <button type="button" class="btn btn-sm" id="btn-view-toggle" aria-pressed="${f.viewMode === 'table' ? 'true' : 'false'}">${esc(f.viewMode === 'grid' ? t('collection.tableView') : t('collection.gridView'))}</button>
        </div>

        <div class="pill-bar col-type-pills">
          ${['', 'book', 'comic', 'manga', 'graphic_novel', 'magazine'].map((tp) => {
            const label = tp === '' ? t('collection.allTypes') : tItemType(tp);
            return `<button type="button" class="pill ${f.item_type === tp ? 'active' : ''}" aria-pressed="${f.item_type === tp ? 'true' : 'false'}" data-type="${tp}">${esc(label)}</button>`;
          }).join('')}
          <button type="button" class="pill" id="btn-clear-filters" ${hasActiveFilter(f) ? '' : 'hidden'}>${esc(t('collection.clearFilters'))}</button>
        </div>

        <div id="col-results" aria-live="polite">
          ${renderSkeletonGrid()}
        </div>
      </section>
    </div>
  `;
  applyDynamicVisuals(container);

  const searchEl = document.getElementById('col-search');
  const searchClearBtn = document.getElementById('btn-col-search-clear');
  let isComposing = false;
  const triggerSearch = () => {
    clearTimeout(searchDebounceTimer);
    searchDebounceTimer = setTimeout(() => {
      f.q = searchEl.value.trim();
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    }, 220);
  };
  searchEl.addEventListener('compositionstart', () => { isComposing = true; });
  searchEl.addEventListener('compositionend', () => {
    isComposing = false;
    if (searchClearBtn) searchClearBtn.hidden = !searchEl.value;
    triggerSearch();
  });
  searchEl.addEventListener('input', () => {
    if (searchClearBtn) searchClearBtn.hidden = !searchEl.value;
    if (!isComposing) triggerSearch();
  });
  searchEl.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && searchEl.value) {
      e.preventDefault();
      e.stopPropagation();
      clearTimeout(searchDebounceTimer);
      searchEl.value = '';
      if (searchClearBtn) searchClearBtn.hidden = true;
      if (f.q) {
        f.q = '';
        f.offset = 0;
        fetchAndUpdateResults(container, parentSignal);
      }
    }
  });
  searchClearBtn?.addEventListener('click', () => {
    clearTimeout(searchDebounceTimer);
    searchEl.value = '';
    searchClearBtn.hidden = true;
    searchEl.focus();
    if (f.q) {
      f.q = '';
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    }
  });

  document.getElementById('col-sort').addEventListener('change', (e) => {
    f.sort = e.target.value;
    f.offset = 0;
    fetchAndUpdateResults(container, parentSignal);
  });

  document.getElementById('col-limit').addEventListener('change', (e) => {
    f.limit = Number(e.target.value) || 120;
    f.offset = 0;
    fetchAndUpdateResults(container, parentSignal);
  });

  document.getElementById('btn-view-toggle').addEventListener('click', () => {
    f.viewMode = f.viewMode === 'grid' ? 'table' : 'grid';
    syncFilterControlStates(container, f, state.stats || {});
    const resultsEl = document.getElementById('col-results');
    if (resultsEl) {
      resultsEl.innerHTML = renderResultsHTML(state.lastItems || [], lastTotal, f, state.stats || {});
      wireResultsEvents(container, state.lastItems || [], lastTotal, f, parentSignal);
    }
  });

  const wireProgressButtons = () => {
    document.getElementById('btn-filter-missing-covers')?.addEventListener('click', () => {
      f.cover_status = f.cover_status === 'missing_cover' ? '' : 'missing_cover';
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    });

    document.getElementById('btn-collect-covers')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      btn.disabled = true;
      try {
        const res = await api('/api/enrich/missing', { method: 'POST' });
        if (parentSignal?.aborted || state.activeRoute !== 'collection') return;
        const queued = safeCount(res?.queued);
        toast(t('collection.queuedCoversToast', { count: queued }));
        if (!queued) {
          btn.disabled = false;
          return;
        }
        let pollCount = 0;
        let lastMissing = safeCount(state.stats?.missing_covers);
        let stagnantCount = 0;
        const poll = async () => {
          if (state.activeRoute !== 'collection' || parentSignal?.aborted) return;
          pollCount += 1;
          try {
            await refreshRefs({ signal: parentSignal });
            if (parentSignal?.aborted || state.activeRoute !== 'collection') return;
            const curMissing = safeCount(state.stats?.missing_covers);
            const statsWrap = document.getElementById('col-stats-wrap');
            if (statsWrap) {
              statsWrap.innerHTML = renderStatsAndProgressHTML(state.stats || {}, f);
              applyDynamicVisuals(statsWrap);
              wireProgressButtons();
            }
            await fetchAndUpdateResults(container, parentSignal);
            if (parentSignal?.aborted || state.activeRoute !== 'collection') return;
            if (curMissing < lastMissing) {
              lastMissing = curMissing;
              stagnantCount = 0;
            } else {
              stagnantCount += 1;
            }
            if (curMissing > 0 && pollCount < MAX_ENRICH_POLLS && stagnantCount < 3 && !parentSignal?.aborted) {
              enrichPollTimer = setTimeout(poll, 5000);
            } else {
              const b = document.getElementById('btn-collect-covers');
              if (b) b.disabled = false;
            }
          } catch (pollErr) {
            if (!isAbortError(pollErr)) toast(pollErr?.message || t('app.requestFailed'), true);
            const b = document.getElementById('btn-collect-covers');
            if (b) b.disabled = false;
          }
        };
        enrichPollTimer = setTimeout(poll, 3500);
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
        btn.disabled = false;
      }
    });
  };
  wireProgressButtons();

  container.querySelectorAll('[data-type]').forEach((btn) => {
    btn.addEventListener('click', () => {
      f.item_type = btn.dataset.type;
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    });
  });

  container.querySelectorAll('[data-loc]').forEach((btn) => {
    btn.addEventListener('click', () => {
      f.location_id = f.location_id === btn.dataset.loc ? '' : btn.dataset.loc;
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    });
  });

  container.querySelectorAll('[data-lbl]').forEach((btn) => {
    btn.addEventListener('click', () => {
      f.label_id = f.label_id === btn.dataset.lbl ? '' : btn.dataset.lbl;
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    });
  });

  container.querySelectorAll('[data-quick]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const qk = btn.dataset.quick;
      f.location_id = '';
      f.label_id = '';
      f.series_id = '';
      f.loaned = qk === 'loaned' ? 'true' : '';
      f.reading_status = (qk === 'wishlist' || qk === 'reading') ? qk : '';
      f.cover_status = (qk === 'with_cover' || qk === 'missing_cover') ? qk : '';
      f.offset = 0;
      fetchAndUpdateResults(container, parentSignal);
    });
  });

  document.getElementById('btn-clear-filters')?.addEventListener('click', () => {
    Object.assign(f, {
      q: '', location_id: '', label_id: '', item_type: '',
      reading_status: '', cover_status: '', loaned: '', series_id: '', offset: 0,
    });
    if (searchEl) searchEl.value = '';
    if (searchClearBtn) searchClearBtn.hidden = true;
    fetchAndUpdateResults(container, parentSignal);
  });

  await fetchAndUpdateResults(container, parentSignal);
}

function renderEmpty(totalCount) {
  if (totalCount === 0) {
    return `
      <div class="panel empty-state">
        <h2>${esc(t('collection.emptyTitle'))}</h2>
        <p>${esc(t('collection.emptyBody'))}</p>
        <div class="row-actions empty-actions">
          <button type="button" class="btn btn-primary" id="btn-empty-scan">${esc(t('collection.emptyScanBtn'))}</button>
          <button type="button" class="btn" id="btn-empty-add">${esc(t('collection.emptyAddBtn'))}</button>
        </div>
      </div>
    `;
  }
  return `<div class="panel empty-state"><p>${esc(t('collection.noMatch'))}</p></div>`;
}

function renderGrid(items) {
  const validItems = validObjects(items);
  return `
    <div class="items-grid">
      ${validItems.map((it, idx) => {
        const labels = validObjects(it.labels);
        const hasWarnLbl = labels.length > 0;
        const labelNames = labels.map((l) => l.name || '').filter(Boolean).join(', ');
        const pipAriaLabel = labelNames || t('collection.labelsHeading');
        const rating = safeRating(it.rating);
        const stars = rating > 0 ? '★'.repeat(rating) : '';
        const coverSrc = coverImgUrl(it);
        const isPriority = idx < 6;
        const stCls = statusBadgeClass(it.reading_status);
        return `
          <article class="book-card">
            <div class="cover-frame">
              ${coverSrc
                ? `<img class="col-cover-img" data-cover-item-id="${esc(it.id)}" src="${esc(coverSrc)}" alt="${esc(it.title)}" width="200" height="300" ${isPriority ? 'fetchpriority="high"' : 'loading="lazy"'} decoding="async">`
                : renderPlaceholderCover(it)
              }
              ${it.volume_number ? `<span class="vol-badge">#${esc(it.volume_number)}</span>` : ''}
              ${hasWarnLbl ? `<span class="lbl-pip" role="img" aria-label="${esc(pipAriaLabel)}" title="${esc(pipAriaLabel)}" data-bg-color="${esc(safeColor(labels[0].color))}"></span>` : ''}
              ${it.loaned_to ? `<span class="loan-badge">${esc(t('collection.lentBadge', { name: it.loaned_to }))}</span>` : ''}
            </div>
            <div class="book-card-body">
              ${it.series_name ? `<div class="book-card-series">${esc(it.series_name)}</div>` : ''}
              <button type="button" class="book-card-btn" data-item-id="${esc(it.id)}">${esc(it.title)}</button>
              <div class="book-card-meta">${esc(it.authors || it.illustrators || it.publisher || '')}</div>
              <div class="book-card-footer">
                <span class="badge ${stCls}">${esc(tReadingStatus(it.reading_status))}</span>
                ${stars ? `<span class="card-stars" role="img" title="${esc(t('item.rateTitle', { n: rating }))}" aria-label="${esc(t('item.rateTitle', { n: rating }))}">${stars}</span>` : ''}
                ${it.location_path ? `<span class="muted card-loc-text" title="${esc(it.location_path)}">${esc(it.location_path)}</span>` : ''}
              </div>
            </div>
          </article>
        `;
      }).join('')}
    </div>
  `;
}

function renderTable(items) {
  const validItems = validObjects(items);
  return `
    <div class="table-wrap">
      <table class="data-table" aria-label="${esc(t('nav.collection'))}">
        <thead>
          <tr>
            <th scope="col">${esc(t('collection.thCover'))}</th>
            <th scope="col">${esc(t('collection.thTitle'))}</th>
            <th scope="col">${esc(t('collection.thSeriesVol'))}</th>
            <th scope="col">${esc(t('collection.thAuthors'))}</th>
            <th scope="col">${esc(t('collection.thType'))}</th>
            <th scope="col">${esc(t('collection.thLocation'))}</th>
            <th scope="col">${esc(t('collection.thStatus'))}</th>
            <th scope="col">${esc(t('collection.thLoanedTo'))}</th>
          </tr>
        </thead>
        <tbody>
          ${validItems.map((it) => {
            const coverSrc = coverImgUrl(it);
            const stCls = statusBadgeClass(it.reading_status);
            return `
            <tr class="clickable-row" data-item-id="${esc(it.id)}">
              <td class="table-cover-col">
                ${coverSrc
                  ? `<img class="col-cover-img table-cover-thumb" data-table-cover="1" data-cover-item-id="${esc(it.id)}" src="${esc(coverSrc)}" alt="" width="32" height="46" loading="lazy" decoding="async">`
                  : `<span class="muted table-cover-empty">—</span>`
                }
              </td>
              <td><button type="button" class="table-item-btn" data-item-id="${esc(it.id)}"><strong>${esc(it.title)}</strong></button></td>
              <td>${esc(it.series_name)}${it.volume_number ? ` #${esc(it.volume_number)}` : ''}</td>
              <td>${esc(it.authors)}</td>
              <td><span class="badge">${esc(tItemType(it.item_type))}</span></td>
              <td>${esc(it.location_path || '—')}</td>
              <td><span class="badge ${stCls}">${esc(tReadingStatus(it.reading_status))}</span></td>
              <td>${it.loaned_to ? `<span class="badge badge-loaned">${esc(it.loaned_to)}</span>` : '—'}</td>
            </tr>
          `;
          }).join('')}
        </tbody>
      </table>
    </div>
  `;
}
