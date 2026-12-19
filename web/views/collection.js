import { api, coverImgUrl, esc, url, state, toast, navigate, openItemDetail, openQuickAdd, refreshRefs } from '../app.js';
import { t, tItemType, tItemTypeShort, tReadingStatus } from '../i18n.js';

const COVER_PALETTES = [
  { bg: 'linear-gradient(145deg, #3b2621 0%, #6d3b2e 100%)', spine: '#c2410c', fg: '#fef3c7' },
  { bg: 'linear-gradient(145deg, #172554 0%, #1e3a8a 100%)', spine: '#3b82f6', fg: '#eff6ff' },
  { bg: 'linear-gradient(145deg, #14332a 0%, #1f5141 100%)', spine: '#10b981', fg: '#ecfdf5' },
  { bg: 'linear-gradient(145deg, #3b2f1e 0%, #6b4f28 100%)', spine: '#f59e0b', fg: '#fffbeb' },
  { bg: 'linear-gradient(145deg, #311d3f 0%, #522b5b 100%)', spine: '#c084fc', fg: '#faf5ff' },
  { bg: 'linear-gradient(145deg, #1f242d 0%, #334155 100%)', spine: '#94a3b8', fg: '#f8fafc' },
];

let enrichPollTimer = null;

function hashPalette(seed) {
  let h = 0;
  const s = String(seed || 'shelfbox');
  for (let i = 0; i < s.length; i++) {
    h = (h * 31 + s.charCodeAt(i)) >>> 0;
  }
  return COVER_PALETTES[h % COVER_PALETTES.length];
}

function renderPlaceholderCover(it) {
  const pal = hashPalette(it.series_name || it.publisher || it.title);
  const typeTag = tItemTypeShort(it.item_type);
  const sub = it.authors || it.publisher || '';
  return `
    <div class="cover-spine-art" style="background:${pal.bg};color:${pal.fg};">
      <div class="cover-spine-binding" style="background:${pal.spine};"></div>
      <div class="cover-spine-inner">
        <div class="cover-spine-top">
          <span class="cover-spine-type">${esc(typeTag)}</span>
          ${it.series_name ? `<span class="cover-spine-series">${esc(it.series_name)}</span>` : ''}
        </div>
        <strong class="cover-spine-title">${esc(it.title)}</strong>
        <div class="cover-spine-bottom">
          ${sub ? `<span>${esc(sub)}</span>` : ''}
        </div>
      </div>
    </div>
  `;
}

export async function renderCollection(container) {
  if (enrichPollTimer) {
    clearTimeout(enrichPollTimer);
    enrichPollTimer = null;
  }

  const st = state.stats || {};
  const f = state.collectionFilter;
  const limit = f.limit || 120;
  const offset = f.offset || 0;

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
  params.set('limit', String(limit));
  params.set('offset', String(offset));

  const data = await api('/api/items?' + params.toString());
  const items = data.items || [];
  const total = data.total || 0;
  state.lastItems = items;

  const totalOwned = Math.max(0, (st.total_items || 0) - (st.wishlist_count || 0));
  const coveredCount = Math.max(0, totalOwned - (st.missing_covers || 0));
  const coverPct = totalOwned > 0 ? Math.round((coveredCount / totalOwned) * 100) : 0;
  const coversProgressKey = st.blob_backend === 'gcs'
    ? 'collection.coversProgressCloudHtml'
    : 'collection.coversProgressHtml';
  const hasActiveFilter = Boolean(
    f.q || f.location_id || f.label_id || f.item_type || f.reading_status || f.cover_status || f.loaned || f.series_id,
  );

  const startNum = total === 0 ? 0 : offset + 1;
  const endNum = Math.min(offset + items.length, total);

  container.innerHTML = `
    <div class="stats-strip">
      <div class="stat-card"><div class="stat-val">${st.total_items || 0}</div><div class="stat-lbl">${esc(t('collection.statTotal'))}</div></div>
      <div class="stat-card"><div class="stat-val">${st.books_count || 0}</div><div class="stat-lbl">${esc(t('collection.statBooks'))}</div></div>
      <div class="stat-card"><div class="stat-val">${st.comics_count || 0}</div><div class="stat-lbl">${esc(t('collection.statComics'))}</div></div>
      <div class="stat-card"><div class="stat-val">${st.series_count || 0}</div><div class="stat-lbl">${esc(t('collection.statSeries'))}</div></div>
      <div class="stat-card"><div class="stat-val">${coveredCount}<span class="stat-sub">/${totalOwned}</span></div><div class="stat-lbl">${esc(t('collection.statCovers', { pct: coverPct }))}</div></div>
      <div class="stat-card"><div class="stat-val">${st.loaned_count || 0}</div><div class="stat-lbl">${esc(t('collection.statLoaned'))}</div></div>
    </div>

    ${totalOwned > 0 ? `
      <div class="cover-progress-bar-wrap">
        <div class="cover-progress-meta">
          <span>${t(coversProgressKey, { covered: coveredCount, total: totalOwned, pct: coverPct })}${st.missing_covers ? ` · <span class="muted">${esc(t('collection.coversMissing', { count: st.missing_covers }))}</span>` : ''}</span>
          <div class="row-actions">
            ${st.missing_covers ? `<button type="button" class="btn btn-sm ${f.cover_status === 'missing_cover' ? 'btn-primary' : ''}" id="btn-filter-missing-covers">${esc(t('collection.viewMissing', { count: st.missing_covers }))}</button>` : ''}
            ${st.missing_covers ? `<button type="button" class="btn btn-sm btn-blue" id="btn-collect-covers">${esc(t('collection.collectCovers'))}</button>` : ''}
          </div>
        </div>
        <div class="progress-track" style="margin:0.35rem 0 0;height:6px;"><div class="progress-fill" style="width:${coverPct}%"></div></div>
      </div>
    ` : ''}

    <div class="collection-layout">
      <aside class="sidebar">
        <details class="filter-details" ${(f.location_id || f.label_id || f.loaned || f.reading_status || f.cover_status) ? 'open' : ''}>
          <summary>
            <span>${esc(t('collection.filtersSummary'))}</span>
            ${(f.location_id || f.label_id || f.loaned || f.reading_status || f.cover_status) ? `<span class="badge">${esc(t('collection.filtersActive'))}</span>` : ''}
          </summary>
          <div class="filter-details-body">
            <div class="sidebar-section">
              <h3 class="sidebar-heading">${esc(t('collection.quickFilters'))}</h3>
              <ul class="side-list">
                <li><button class="side-item ${!f.location_id && !f.label_id && !f.loaned && !f.reading_status && !f.cover_status ? 'active' : ''}" data-quick="all"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-layers"/></svg><span>${esc(t('collection.filterAll'))}</span></span><span class="side-count">${st.total_items || 0}</span></button></li>
                <li><button class="side-item ${f.cover_status === 'with_cover' ? 'active' : ''}" data-quick="with_cover"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-image"/></svg><span>${esc(t('collection.filterWithCovers'))}</span></span><span class="side-count">${coveredCount}</span></button></li>
                <li><button class="side-item ${f.cover_status === 'missing_cover' ? 'active' : ''}" data-quick="missing_cover"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-image-off"/></svg><span>${esc(t('collection.filterMissingCovers'))}</span></span><span class="side-count">${st.missing_covers || 0}</span></button></li>
                <li><button class="side-item ${f.loaned === 'true' ? 'active' : ''}" data-quick="loaned"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-share"/></svg><span>${esc(t('collection.filterLoaned'))}</span></span><span class="side-count">${st.loaned_count || 0}</span></button></li>
                <li><button class="side-item ${f.reading_status === 'wishlist' ? 'active' : ''}" data-quick="wishlist"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-bookmark"/></svg><span>${esc(t('collection.filterWishlist'))}</span></span><span class="side-count">${st.wishlist_count || 0}</span></button></li>
                <li><button class="side-item ${f.reading_status === 'reading' ? 'active' : ''}" data-quick="reading"><span class="side-item-label"><svg class="side-icon" width="15" height="15" aria-hidden="true"><use href="#ic-book-open"/></svg><span>${esc(t('collection.filterReading'))}</span></span></button></li>
              </ul>
            </div>

            <div class="sidebar-section">
              <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:0.35rem;">
                <h3 class="sidebar-heading" style="margin:0;">${esc(t('collection.locationsHeading'))}</h3>
                <a href="#/locations" class="muted" style="font-size:0.75rem;">${esc(t('collection.manageLink'))}</a>
              </div>
              <ul class="side-list">
                ${state.locations.length === 0 ? `<li class="muted" style="font-size:0.8rem;padding:0.25rem 0.5rem;">${esc(t('collection.noLocations'))}</li>` : ''}
                ${state.locations.map((loc) => `
                  <li>
                    <button class="side-item ${f.location_id === loc.id ? 'active' : ''}" data-loc="${esc(loc.id)}" title="${esc(loc.path)}">
                      <span style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">${esc(loc.path)}</span>
                      <span class="side-count">${loc.total_count}</span>
                    </button>
                  </li>
                `).join('')}
              </ul>
            </div>

            <div class="sidebar-section">
              <div style="display:flex;justify-content:space-between;align-items:center;margin-bottom:0.35rem;">
                <h3 class="sidebar-heading" style="margin:0;">${esc(t('collection.labelsHeading'))}</h3>
                <a href="#/locations" class="muted" style="font-size:0.75rem;">${esc(t('collection.manageLink'))}</a>
              </div>
              <ul class="side-list">
                ${state.labels.length === 0 ? `<li class="muted" style="font-size:0.8rem;padding:0.25rem 0.5rem;">${esc(t('collection.noLabels'))}</li>` : ''}
                ${state.labels.map((lb) => `
                  <li>
                    <button class="side-item ${f.label_id === lb.id ? 'active' : ''}" data-lbl="${esc(lb.id)}">
                      <span style="display:flex;align-items:center;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;">
                        <span class="label-dot" style="background:${esc(lb.color)};"></span>${esc(lb.name)}
                      </span>
                      <span class="side-count">${lb.item_count}</span>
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
            <input type="search" id="col-search" placeholder="${esc(t('collection.searchPlaceholder'))}" value="${esc(f.q)}">
          </div>
          <select id="col-sort" style="width:auto;">
            <option value="updated_desc" ${f.sort === 'updated_desc' ? 'selected' : ''}>${esc(t('collection.sortUpdated'))}</option>
            <option value="series_asc" ${f.sort === 'series_asc' ? 'selected' : ''}>${esc(t('collection.sortSeries'))}</option>
            <option value="title_asc" ${f.sort === 'title_asc' ? 'selected' : ''}>${esc(t('collection.sortTitle'))}</option>
            <option value="year_desc" ${f.sort === 'year_desc' ? 'selected' : ''}>${esc(t('collection.sortYear'))}</option>
          </select>
          <select id="col-limit" style="width:auto;" aria-label="${esc(t('collection.itemsPerPageAria'))}">
            ${[60, 120, 240, 500, 1000].map((n) => `<option value="${n}" ${limit === n ? 'selected' : ''}>${esc(t('collection.perPage', { n }))}</option>`).join('')}
          </select>
          <button type="button" class="btn btn-sm" id="btn-view-toggle">${esc(f.viewMode === 'grid' ? t('collection.tableView') : t('collection.gridView'))}</button>
        </div>

        <div class="pill-bar" style="margin-bottom:0.65rem;">
          ${['', 'book', 'comic', 'manga', 'graphic_novel', 'magazine'].map((tp) => {
            const label = tp === '' ? t('collection.allTypes') : tItemType(tp);
            return `<button type="button" class="pill ${f.item_type === tp ? 'active' : ''}" data-type="${tp}">${esc(label)}</button>`;
          }).join('')}
          ${hasActiveFilter ? `<button type="button" class="pill" id="btn-clear-filters">${esc(t('collection.clearFilters'))}</button>` : ''}
        </div>

        <div class="pager-bar">
          <span class="muted">${t('collection.showingRange', { start: startNum, end: endNum, total })}</span>
          ${total > limit ? `
            <div class="row-actions">
              <button type="button" class="btn btn-sm" id="btn-prev-page" ${offset <= 0 ? 'disabled' : ''}>${esc(t('collection.prev'))}</button>
              <span class="muted" style="font-size:0.8rem;">${esc(t('collection.pageOf', { page: Math.floor(offset / limit) + 1, pages: Math.max(1, Math.ceil(total / limit)) }))}</span>
              <button type="button" class="btn btn-sm" id="btn-next-page" ${offset + items.length >= total ? 'disabled' : ''}>${esc(t('collection.next'))}</button>
            </div>
          ` : ''}
        </div>

        ${items.length === 0 ? renderEmpty(st.total_items || 0) : (f.viewMode === 'table' ? renderTable(items) : renderGrid(items))}

        ${total > limit ? `
          <div class="pager-bar" style="margin-top:1rem;">
            <span class="muted">${t('collection.showingRangeShort', { start: startNum, end: endNum, total })}</span>
            <div class="row-actions">
              <button type="button" class="btn btn-sm" id="btn-prev-page-bot" ${offset <= 0 ? 'disabled' : ''}>${esc(t('collection.prev'))}</button>
              <button type="button" class="btn btn-sm" id="btn-next-page-bot" ${offset + items.length >= total ? 'disabled' : ''}>${esc(t('collection.next'))}</button>
            </div>
          </div>
        ` : ''}
      </section>
    </div>
  `;

  let timer = null;
  const searchEl = document.getElementById('col-search');
  searchEl.addEventListener('input', () => {
    clearTimeout(timer);
    timer = setTimeout(() => {
      f.q = searchEl.value.trim();
      f.offset = 0;
      renderCollection(container);
    }, 220);
  });
  if (f.q) {
    searchEl.focus();
    searchEl.setSelectionRange(searchEl.value.length, searchEl.value.length);
  }

  document.getElementById('col-sort').addEventListener('change', (e) => {
    f.sort = e.target.value;
    f.offset = 0;
    renderCollection(container);
  });

  document.getElementById('col-limit').addEventListener('change', (e) => {
    f.limit = Number(e.target.value) || 120;
    f.offset = 0;
    renderCollection(container);
  });

  document.getElementById('btn-view-toggle').addEventListener('click', () => {
    f.viewMode = f.viewMode === 'grid' ? 'table' : 'grid';
    renderCollection(container);
  });

  document.getElementById('btn-filter-missing-covers')?.addEventListener('click', () => {
    f.cover_status = f.cover_status === 'missing_cover' ? '' : 'missing_cover';
    f.offset = 0;
    renderCollection(container);
  });

  document.getElementById('btn-collect-covers')?.addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    try {
      const res = await api('/api/enrich/missing', { method: 'POST' });
      toast(t('collection.queuedCoversToast', { count: res.queued }));
      const poll = async () => {
        if (state.activeRoute !== 'collection') return;
        await refreshRefs();
        await renderCollection(container);
        if ((state.stats?.missing_covers || 0) > 0) {
          enrichPollTimer = setTimeout(poll, 5000);
        }
      };
      enrichPollTimer = setTimeout(poll, 3500);
    } catch (err) {
      toast(err.message, true);
      btn.disabled = false;
    }
  });

  const goPrev = () => {
    f.offset = Math.max(0, offset - limit);
    renderCollection(container);
    window.scrollTo({ top: 0, behavior: 'smooth' });
  };
  const goNext = () => {
    if (offset + items.length < total) {
      f.offset = offset + limit;
      renderCollection(container);
      window.scrollTo({ top: 0, behavior: 'smooth' });
    }
  };
  document.getElementById('btn-prev-page')?.addEventListener('click', goPrev);
  document.getElementById('btn-prev-page-bot')?.addEventListener('click', goPrev);
  document.getElementById('btn-next-page')?.addEventListener('click', goNext);
  document.getElementById('btn-next-page-bot')?.addEventListener('click', goNext);

  container.querySelectorAll('[data-type]').forEach((btn) => {
    btn.addEventListener('click', () => {
      f.item_type = btn.dataset.type;
      f.offset = 0;
      renderCollection(container);
    });
  });

  container.querySelectorAll('[data-loc]').forEach((btn) => {
    btn.addEventListener('click', () => {
      f.location_id = f.location_id === btn.dataset.loc ? '' : btn.dataset.loc;
      f.offset = 0;
      renderCollection(container);
    });
  });

  container.querySelectorAll('[data-lbl]').forEach((btn) => {
    btn.addEventListener('click', () => {
      f.label_id = f.label_id === btn.dataset.lbl ? '' : btn.dataset.lbl;
      f.offset = 0;
      renderCollection(container);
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
      renderCollection(container);
    });
  });

  const clearBtn = document.getElementById('btn-clear-filters');
  if (clearBtn) {
    clearBtn.addEventListener('click', () => {
      Object.assign(f, {
        q: '', location_id: '', label_id: '', item_type: '',
        reading_status: '', cover_status: '', loaned: '', series_id: '', offset: 0,
      });
      renderCollection(container);
    });
  }

  document.getElementById('btn-empty-scan')?.addEventListener('click', () => navigate('#/scan'));
  document.getElementById('btn-empty-add')?.addEventListener('click', () => openQuickAdd());

  container.querySelectorAll('[data-item-id]').forEach((el) => {
    el.addEventListener('click', () => openItemDetail(el.dataset.itemId));
  });
}

function renderEmpty(totalCount) {
  if (totalCount === 0) {
    return `
      <div class="panel empty-state">
        <h3>${esc(t('collection.emptyTitle'))}</h3>
        <p>${esc(t('collection.emptyBody'))}</p>
        <div class="row-actions" style="justify-content:center;margin-top:1rem;">
          <button type="button" class="btn btn-primary" id="btn-empty-scan">${esc(t('collection.emptyScanBtn'))}</button>
          <button type="button" class="btn" id="btn-empty-add">${esc(t('collection.emptyAddBtn'))}</button>
        </div>
      </div>
    `;
  }
  return `<div class="panel empty-state"><p>${esc(t('collection.noMatch'))}</p></div>`;
}

function renderGrid(items) {
  return `
    <div class="items-grid">
      ${items.map((it) => {
        const hasWarnLbl = (it.labels || []).length > 0;
        const stars = it.rating > 0 ? '★'.repeat(it.rating) : '';
        return `
          <article class="book-card" data-item-id="${esc(it.id)}">
            <div class="cover-frame">
              ${it.cover_url
                ? `<img src="${esc(coverImgUrl(it))}" alt="${esc(it.title)}" loading="lazy" decoding="async">`
                : renderPlaceholderCover(it)
              }
              ${it.volume_number ? `<span class="vol-badge">#${esc(it.volume_number)}</span>` : ''}
              ${hasWarnLbl ? `<span class="lbl-pip" title="${esc(it.labels.map((l) => l.name).join(', '))}" style="background:${esc(it.labels[0].color || '#f59e0b')};"></span>` : ''}
              ${it.loaned_to ? `<span class="loan-badge">${esc(t('collection.lentBadge', { name: it.loaned_to }))}</span>` : ''}
            </div>
            <div class="book-card-body">
              ${it.series_name ? `<div class="book-card-series">${esc(it.series_name)}</div>` : ''}
              <div class="book-card-title">${esc(it.title)}</div>
              <div class="book-card-meta">${esc(it.authors || it.illustrators || it.publisher || '')}</div>
              <div class="book-card-footer">
                <span class="badge badge-${esc(it.reading_status)}">${esc(tReadingStatus(it.reading_status))}</span>
                ${stars ? `<span class="card-stars" title="${it.rating}/5">${stars}</span>` : ''}
                ${it.location_path ? `<span class="muted" style="font-size:0.7rem;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;" title="${esc(it.location_path)}">${esc(it.location_path)}</span>` : ''}
              </div>
            </div>
          </article>
        `;
      }).join('')}
    </div>
  `;
}

function renderTable(items) {
  return `
    <div class="table-wrap">
      <table class="data-table">
        <thead>
          <tr>
            <th>${esc(t('collection.thCover'))}</th>
            <th>${esc(t('collection.thTitle'))}</th>
            <th>${esc(t('collection.thSeriesVol'))}</th>
            <th>${esc(t('collection.thAuthors'))}</th>
            <th>${esc(t('collection.thType'))}</th>
            <th>${esc(t('collection.thLocation'))}</th>
            <th>${esc(t('collection.thStatus'))}</th>
            <th>${esc(t('collection.thLoanedTo'))}</th>
          </tr>
        </thead>
        <tbody>
          ${items.map((it) => `
            <tr data-item-id="${esc(it.id)}">
              <td style="width:44px;">
                ${it.cover_url
                  ? `<img src="${esc(coverImgUrl(it))}" alt="" style="width:32px;height:46px;object-fit:cover;border-radius:4px;display:block;">`
                  : `<span class="muted" style="font-size:0.72rem;">—</span>`
                }
              </td>
              <td><strong>${esc(it.title)}</strong></td>
              <td>${esc(it.series_name)}${it.volume_number ? ` #${esc(it.volume_number)}` : ''}</td>
              <td>${esc(it.authors)}</td>
              <td><span class="badge">${esc(tItemType(it.item_type))}</span></td>
              <td>${esc(it.location_path || '—')}</td>
              <td><span class="badge badge-${esc(it.reading_status)}">${esc(tReadingStatus(it.reading_status))}</span></td>
              <td>${it.loaned_to ? `<span class="badge badge-loaned">${esc(it.loaned_to)}</span>` : '—'}</td>
            </tr>
          `).join('')}
        </tbody>
      </table>
    </div>
  `;
}
