import { api, applyDynamicVisuals, coverImgUrl, esc, safeColor, safeHttpUrl, state, toast, trapDialogTab, getScanConfig, resizeImageForUpload, handleAIError, confirmDialog, withSubmitLock } from '../app.js';
import { isDemoMode } from '../auth.js';
import { t, tHtml, tItemType, tReadingStatus } from '../i18n.js';

const READING_STATUS_CLASSES = new Set([
  'unread', 'reading', 'read', 'abandoned', 'wishlist',
]);

function statusBadgeClass(status) {
  return typeof status === 'string' && READING_STATUS_CLASSES.has(status) ? `badge-${status}` : '';
}

function validObjects(arr) {
  return Array.isArray(arr) ? arr.filter((x) => x && typeof x === 'object') : [];
}

function safeRating(v) {
  const n = Number(v);
  return Number.isFinite(n) ? Math.max(0, Math.min(5, Math.round(n))) : 0;
}

let activeItemModalGen = 0;
let activeItemModalCleanup = null;
let activeAddModalCleanup = null;

export async function openItemModal(itemId, onChanged) {
  const modal = document.getElementById('item-modal');
  const body = document.getElementById('item-modal-body');
  if (!modal || !body) return;
  if (typeof activeItemModalCleanup === 'function') {
    activeItemModalCleanup();
    activeItemModalCleanup = null;
  }
  const modalGen = ++activeItemModalGen;
  const openerEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  const openerItemId = itemId;

  const item = await api('/api/items/' + encodeURIComponent(itemId));
  if (modalGen !== activeItemModalGen) return;
  if (!item || typeof item !== 'object' || !item.id) {
    toast(t('app.requestFailed'), true);
    return;
  }
  let modalKeyHandler = null;
  let modalClosed = false;

  const cleanupListeners = () => {
    modalClosed = true;
    if (modalKeyHandler) {
      document.removeEventListener('keydown', modalKeyHandler);
      modalKeyHandler = null;
    }
    modal.removeEventListener('close', restoreOpenerFocus);
    if (activeItemModalCleanup === cleanupListeners) {
      activeItemModalCleanup = null;
    }
  };

  const restoreOpenerFocus = () => {
    cleanupListeners();
    if (openerEl && openerEl.isConnected) {
      openerEl.focus();
      return;
    }
    if (openerItemId !== null && openerItemId !== undefined && openerItemId !== '') {
      const fallbackCard = document.querySelector(`[data-item-id="${CSS.escape(String(openerItemId))}"]`);
      if (fallbackCard instanceof HTMLElement) {
        fallbackCard.focus();
      }
    }
  };

  activeItemModalCleanup = cleanupListeners;

  if (!modal.dataset.backdropBound) {
    modal.dataset.backdropBound = '1';
    modal.addEventListener('click', (e) => {
      if (e.target === modal) modal.close();
    });
    modal.addEventListener('keydown', (e) => trapDialogTab(e, modal));
  }
  modal.addEventListener('close', restoreOpenerFocus, { once: true });

  renderItemDetail(item);
  if (!modal.open) modal.showModal();

  function renderItemDetail(it, focusTargetId = 'btn-close-item-modal') {
    if (modalClosed || !it || typeof it !== 'object' || !it.id) return;
    if (modalKeyHandler) {
      document.removeEventListener('keydown', modalKeyHandler);
      modalKeyHandler = null;
    }
    const itemLabels = validObjects(it.labels);
    const labelSet = new Set(itemLabels.filter((l) => l.id).map((l) => l.id));
    const locations = validObjects(state.locations);
    const allLabels = validObjects(state.labels);
    const list = validObjects(state.lastItems);
    const curIdx = list.findIndex((x) => x.id === it.id);
    const prevId = curIdx > 0 ? list[curIdx - 1].id : '';
    const nextId = curIdx >= 0 && curIdx + 1 < list.length ? list[curIdx + 1].id : '';
    const coverSrc = coverImgUrl(it);
    const rating = safeRating(it.rating);
    const stCls = statusBadgeClass(it.reading_status);
    const demo = isDemoMode();

    body.innerHTML = `
      <div class="modal-header">
        <div class="modal-title-row">
          <h2 id="item-modal-title">${esc(it.title)}</h2>
          ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : ''}
        </div>
        <div class="row-actions">
          ${curIdx >= 0 ? `
            <button type="button" class="btn btn-sm" id="btn-prev-item" ${!prevId ? 'disabled' : ''}>${esc(t('item.prev'))}</button>
            <button type="button" class="btn btn-sm" id="btn-next-item" ${!nextId ? 'disabled' : ''}>${esc(t('item.next'))}</button>
          ` : ''}
          <button type="button" class="btn btn-sm" id="btn-close-item-modal" autofocus>${esc(t('item.close'))}</button>
        </div>
      </div>
      <div class="modal-content">
        <div class="detail-layout">
          <div>
            ${coverSrc
              ? `<img src="${esc(coverSrc)}" alt="${esc(it.title)}" class="detail-cover" decoding="async">`
              : `<div class="detail-cover cover-placeholder cover-placeholder-center"><strong>${esc(it.title)}</strong></div>`
            }
            ${demo ? '' : `<div class="detail-cover-actions">
              <button type="button" class="btn btn-sm btn-blue" id="btn-reenrich-item">${esc(t('item.autoFetch'))}</button>
              <button type="button" class="btn btn-sm" id="btn-pick-cover-online">${esc(t('item.chooseCoverOnline'))}</button>
              <label class="btn btn-sm file-btn-label">
                ${esc(t('item.takeCoverPhoto'))}
                <input type="file" id="input-camera-cover" class="sr-only" accept="image/*" capture="environment">
              </label>
              <label class="btn btn-sm file-btn-label">
                ${esc(t('item.uploadCustomCover'))}
                <input type="file" id="input-custom-cover" class="sr-only" accept="image/*">
              </label>
              ${it.cover_url ? `<button type="button" class="btn btn-sm btn-danger" id="btn-remove-cover">${esc(t('item.removeCover'))}</button>` : ''}
            </div>`}
          </div>

          <div>
            <div class="detail-badges-row">
              <span class="badge">${esc(tItemType(it.item_type))}</span>
              ${it.series_name ? (it.series_id
                ? `<a href="#/series/${esc(encodeURIComponent(it.series_id))}" class="badge badge-series-link" id="link-item-series">${esc(it.series_name)}${it.volume_number ? ' #' + esc(it.volume_number) : ''} ↗</a>`
                : `<span class="badge">${esc(it.series_name)}${it.volume_number ? ' #' + esc(it.volume_number) : ''}</span>`)
                : ''}
              <span class="badge ${stCls}">${esc(tReadingStatus(it.reading_status))}</span>
              ${it.location_path ? `<span class="badge">${esc(it.location_path)}</span>` : ''}
              ${it.isbn13 ? `<span class="badge">ISBN ${esc(it.isbn13)}</span>` : ''}
              ${it.loaned_to ? `<span class="badge badge-loaned">${esc(t('item.lentToBadge', { name: it.loaned_to }))}</span>` : ''}
            </div>

            <div class="star-picker" role="group" aria-label="${esc(t('item.ratingAria'))}">
              <span class="muted star-picker-label">${esc(t('item.ratingLabel'))}</span>
              ${[1, 2, 3, 4, 5].map((n) => `<button type="button" class="star-btn ${rating >= n ? 'on' : ''}" data-star="${n}" aria-pressed="${rating === n ? 'true' : 'false'}" aria-label="${esc(t('item.rateTitle', { n }))}" title="${esc(t('item.rateTitle', { n }))}" ${demo ? 'disabled' : ''}>★</button>`).join('')}
              ${rating > 0 && !demo ? `<button type="button" class="btn btn-sm star-clear-btn" data-star="0">${esc(t('item.clearRating'))}</button>` : ''}
            </div>

            <div id="online-cover-picker" aria-live="polite" class="online-cover-picker" hidden></div>

            ${it.summary ? `<p class="detail-summary">${esc(it.summary)}</p>` : `<p class="muted">${esc(t('item.noSummary'))}</p>`}

            <div class="loan-box">
              ${it.loaned_to ? `
                <div class="loan-status-row">
                  <span>${tHtml('item.loanedToHtml', { name: it.loaned_to })}${it.loan_due_at ? esc(t('item.loanDue', { date: it.loan_due_at })) : ''}</span>
                  ${demo ? '' : `<button type="button" class="btn btn-sm btn-primary" id="btn-return-item">${esc(t('item.markReturned'))}</button>`}
                </div>
              ` : (demo ? `<div class="muted demo-ro-sub">${esc(t('demo.readOnlyError'))}</div>` : `
                <form id="loan-form" class="loan-form">
                  <input type="text" name="loaned_to" aria-label="${esc(t('item.loanPlaceholder'))}" placeholder="${esc(t('item.loanPlaceholder'))}" class="loan-input-name" required>
                  <input type="date" name="loan_due_at" aria-label="${esc(t('item.loanDueAria'))}" class="loan-input-date">
                  <button type="submit" class="btn btn-sm">${esc(t('item.loanOut'))}</button>
                </form>
              `)}
            </div>

            <form id="edit-item-form" class="form-grid">
              <fieldset ${demo ? 'disabled' : ''} class="fieldset-contents">
              <label class="field full">${esc(t('item.fieldTitle'))}
                <input type="text" name="title" value="${esc(it.title)}" required>
              </label>
              <label class="field">${esc(t('item.fieldSeries'))}
                <input type="text" name="series_name" value="${esc(it.series_name)}">
              </label>
              <label class="field">${esc(t('item.fieldVolume'))}
                <input type="text" name="volume_number" value="${esc(it.volume_number)}">
              </label>
              <label class="field">${esc(t('item.fieldAuthors'))}
                <input type="text" name="authors" value="${esc(it.authors)}">
              </label>
              <label class="field">${esc(t('item.fieldIllustrators'))}
                <input type="text" name="illustrators" value="${esc(it.illustrators)}">
              </label>
              <label class="field">${esc(t('item.fieldPublisher'))}
                <input type="text" name="publisher" value="${esc(it.publisher)}">
              </label>
              <label class="field">${esc(t('item.fieldYear'))}
                <input type="number" name="published_year" value="${esc(it.published_year || '')}">
              </label>
              <label class="field">${esc(t('item.fieldIsbn13'))}
                <input type="text" name="isbn13" value="${esc(it.isbn13)}">
              </label>
              <label class="field">${esc(t('item.fieldLanguage'))}
                <input type="text" name="language" value="${esc(it.language)}">
              </label>
              <label class="field">${esc(t('item.fieldType'))}
                <select name="item_type">
                  ${['book', 'comic', 'manga', 'graphic_novel', 'magazine'].map((tp) => `<option value="${tp}" ${it.item_type === tp ? 'selected' : ''}>${esc(tItemType(tp))}</option>`).join('')}
                </select>
              </label>
              <label class="field">${esc(t('item.fieldReadingStatus'))}
                <select name="reading_status">
                  ${['unread', 'reading', 'read', 'abandoned', 'wishlist'].map((rs) => `<option value="${rs}" ${it.reading_status === rs ? 'selected' : ''}>${esc(tReadingStatus(rs))}</option>`).join('')}
                </select>
              </label>
              <label class="field">${esc(t('item.fieldRating'))}
                <input type="number" name="rating" min="0" max="5" value="${esc(it.rating || 0)}">
              </label>
              <label class="field">${esc(t('item.fieldLocation'))}
                <select name="location_id">
                  <option value="">${esc(t('item.noneOption'))}</option>
                  ${locations.map((l) => `<option value="${esc(l.id)}" ${it.location_id === l.id ? 'selected' : ''}>${esc(l.path)}</option>`).join('')}
                </select>
              </label>
              ${allLabels.length ? `
                <div class="full">
                  <span class="labels-group-heading">${esc(t('item.labelsHeading'))}</span>
                  <div class="labels-pill-list">
                    ${allLabels.map((lb) => `
                      <label class="label-check-pill">
                        <input type="checkbox" name="label_ids" value="${esc(lb.id)}" ${labelSet.has(lb.id) ? 'checked' : ''}>
                        <span class="label-dot label-dot-pill" data-bg-color="${esc(safeColor(lb.color))}"></span>${esc(lb.name)}
                      </label>
                    `).join('')}
                  </div>
                </div>
              ` : ''}
              <label class="field full">${esc(t('item.fieldSummary'))}
                <textarea name="summary">${esc(it.summary)}</textarea>
              </label>
              <label class="field full">${esc(t('item.fieldPersonalNotes'))}
                <textarea name="notes">${esc(it.notes)}</textarea>
              </label>
              <div class="full detail-form-actions">
                ${demo
                  ? `<span class="muted detail-ro-tag">${esc(t('demo.readOnlyBadge'))}</span>`
                  : `<button type="button" class="btn btn-danger" id="btn-delete-item">${esc(t('item.deleteItem'))}</button>
                <button type="submit" class="btn btn-primary">${esc(t('item.saveChanges'))}</button>`}
              </div>
              </fieldset>
            </form>
          </div>
        </div>
      </div>
    `;
    applyDynamicVisuals(body);

    const detailImg = body.querySelector('img.detail-cover');
    detailImg?.addEventListener('error', () => {
      const ph = document.createElement('div');
      ph.className = 'detail-cover cover-placeholder cover-placeholder-center';
      const strong = document.createElement('strong');
      strong.textContent = it.title || '';
      ph.appendChild(strong);
      detailImg.replaceWith(ph);
    }, { once: true });

    document.getElementById('btn-close-item-modal').addEventListener('click', () => modal.close());

    document.getElementById('link-item-series')?.addEventListener('click', () => modal.close());

    const stepPrev = async () => {
      if (!prevId || modalClosed) return;
      try {
        const prev = await api('/api/items/' + encodeURIComponent(prevId));
        if (!prev || typeof prev !== 'object' || !prev.id) throw new Error(t('app.requestFailed'));
        if (modalClosed || !modal.open) return;
        renderItemDetail(prev, 'btn-prev-item');
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
      }
    };
    const stepNext = async () => {
      if (!nextId || modalClosed) return;
      try {
        const nxt = await api('/api/items/' + encodeURIComponent(nextId));
        if (!nxt || typeof nxt !== 'object' || !nxt.id) throw new Error(t('app.requestFailed'));
        if (modalClosed || !modal.open) return;
        renderItemDetail(nxt, 'btn-next-item');
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
      }
    };
    document.getElementById('btn-prev-item')?.addEventListener('click', stepPrev);
    document.getElementById('btn-next-item')?.addEventListener('click', stepNext);

    modalKeyHandler = (e) => {
      if (!modal.open || document.querySelector('#confirm-modal[open]')) return;
      const tag = (e.target && e.target.tagName) || '';
      const inField = tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || Boolean(e.target?.isContentEditable);
      if (inField) return;
      if (e.key === 'ArrowLeft' && prevId) {
        e.preventDefault();
        stepPrev();
      } else if (e.key === 'ArrowRight' && nextId) {
        e.preventDefault();
        stepNext();
      }
    };
    document.addEventListener('keydown', modalKeyHandler);

    const focusBtn = document.getElementById(focusTargetId);
    if (focusBtn && !focusBtn.disabled) {
      focusBtn.focus();
    } else {
      document.getElementById('btn-close-item-modal')?.focus();
    }

    body.querySelectorAll('[data-star]').forEach((btn) => {
      btn.addEventListener('click', () => withSubmitLock(btn, async () => {
        const newRating = safeRating(btn.dataset.star);
        try {
          const updated = await api(`/api/items/${encodeURIComponent(it.id)}`, {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              title: it.title,
              subtitle: it.subtitle,
              item_type: it.item_type,
              series_name: it.series_name,
              volume_number: it.volume_number,
              authors: it.authors,
              illustrators: it.illustrators,
              publisher: it.publisher,
              published_year: it.published_year,
              isbn10: it.isbn10,
              isbn13: it.isbn13,
              language: it.language,
              page_count: it.page_count,
              summary: it.summary,
              notes: it.notes,
              location_id: it.location_id,
              reading_status: it.reading_status,
              rating: newRating,
              loaned_to: it.loaned_to,
              loaned_at: it.loaned_at,
              loan_due_at: it.loan_due_at,
              cover_source_url: it.cover_source_url,
              enrich_status: it.enrich_status,
              label_ids: itemLabels.filter((l) => l.id).map((l) => l.id),
            }),
          });
          if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
          toast(newRating > 0 ? t('item.ratedToast', { n: newRating }) : t('item.ratingClearedToast'));
          if (!modalClosed && modal.open) renderItemDetail(updated);
          if (onChanged) onChanged();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      }));
    });

    document.getElementById('btn-pick-cover-online')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      const box = document.getElementById('online-cover-picker');
      if (!box) return;
      btn.disabled = true;
      box.hidden = false;
      box.innerHTML = `<div class="muted picker-status-note">${esc(t('item.searchingCovers'))}</div>`;
      try {
        const qs = new URLSearchParams({
          isbn: it.isbn13 || it.isbn10 || '',
          title: it.title || '',
          series: it.series_name || '',
          volume: it.volume_number || '',
          author: it.authors || '',
          lang: it.language || 'fr',
        });
        const res = await api('/api/lookup?' + qs.toString());
        if (modalClosed || !modal.open) return;
        const withCovers = (Array.isArray(res?.matches) ? res.matches : []).filter((m) => m && typeof m === 'object' && safeHttpUrl(m.cover_url));
        if (!withCovers.length) {
          box.innerHTML = `<div class="muted picker-status-note">${esc(t('item.noCoversOnline'))}</div>`;
          btn.disabled = false;
          return;
        }
        box.innerHTML = `
          <div class="picker-heading">${esc(t('item.clickCoverApply'))}</div>
          <div class="cover-picker-grid">
            ${withCovers.map((m, idx) => `
              <button type="button" class="cover-pick-opt" data-pick-idx="${idx}" title="${esc(m.title)} (${esc(m.source)})">
                <img src="${esc(safeHttpUrl(m.cover_url))}" alt="${esc(m.title)}" loading="lazy" decoding="async" referrerpolicy="no-referrer">
                <span class="badge">${esc(m.source)}</span>
              </button>
            `).join('')}
          </div>
        `;
        box.querySelectorAll('img').forEach((img) => {
          img.addEventListener('error', () => { img.hidden = true; }, { once: true });
        });
        box.querySelectorAll('[data-pick-idx]').forEach((pickBtn) => {
          pickBtn.addEventListener('click', async () => {
            const chosen = withCovers[Number(pickBtn.dataset.pickIdx)];
            const safeChosenCover = chosen ? safeHttpUrl(chosen.cover_url) : '';
            if (!chosen || !safeChosenCover) return;
            pickBtn.disabled = true;
            try {
              const updated = await api(`/api/items/${encodeURIComponent(it.id)}/enrich`, {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ cover_source_url: safeChosenCover }),
              });
              if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
              toast(t('item.appliedCoverToast', { source: chosen.source }));
              if (!modalClosed && modal.open) renderItemDetail(updated);
              if (onChanged) onChanged();
            } catch (err) {
              toast(err?.message || t('app.requestFailed'), true);
              pickBtn.disabled = false;
            }
          });
        });
      } catch (err) {
        if (!modalClosed && modal.open) {
          box.innerHTML = `<div class="muted picker-status-note">${esc(t('item.lookupFailed', { error: err?.message || t('app.requestFailed') }))}</div>`;
        }
      }
      btn.disabled = false;
    });

    document.getElementById('btn-remove-cover')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      const ok = await confirmDialog({
        title: t('item.confirmRemoveCoverTitle'),
        message: t('item.confirmRemoveCoverBody', { title: it.title }),
        confirmLabel: t('item.removeCover'),
      });
      if (!ok) return;
      await withSubmitLock(btn, async () => {
        try {
          const updated = await api(`/api/items/${encodeURIComponent(it.id)}/cover`, { method: 'DELETE' });
          if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
          toast(t('item.coverRemovedToast'));
          if (!modalClosed && modal.open) renderItemDetail(updated);
          if (onChanged) onChanged();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });

    document.getElementById('btn-reenrich-item')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      btn.disabled = true;
      try {
        const updated = await api(`/api/items/${encodeURIComponent(it.id)}/enrich`, { method: 'POST' });
        if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
        toast(t('item.enrichmentUpdatedToast'));
        if (!modalClosed && modal.open) renderItemDetail(updated);
        if (onChanged) onChanged();
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
        btn.disabled = false;
      }
    });

    const uploadCoverFile = async (file) => {
      if (!file) return;
      try {
        const scanCfg = await getScanConfig().catch(() => null);
        const { blob } = await resizeImageForUpload(file, Number(scanCfg?.cover_max_dim || 0));
        const fd = new FormData();
        fd.append('cover', blob, 'cover.jpg');
        const updated = await api(`/api/items/${encodeURIComponent(it.id)}/cover`, { method: 'POST', body: fd });
        if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
        toast(t('item.coverUpdatedToast'));
        if (!modalClosed && modal.open) renderItemDetail(updated);
        if (onChanged) onChanged();
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
      }
    };
    document.getElementById('input-camera-cover')?.addEventListener('change', (e) => {
      uploadCoverFile(e.target.files?.[0]);
      e.target.value = '';
    });
    document.getElementById('input-custom-cover')?.addEventListener('change', (e) => {
      uploadCoverFile(e.target.files?.[0]);
      e.target.value = '';
    });

    const loanForm = document.getElementById('loan-form');
    if (loanForm) {
      loanForm.addEventListener('submit', (e) => {
        e.preventDefault();
        withSubmitLock(loanForm, async () => {
          const fd = new FormData(loanForm);
          try {
            const updated = await api(`/api/items/${encodeURIComponent(it.id)}/loan`, {
              method: 'POST',
              headers: { 'Content-Type': 'application/json' },
              body: JSON.stringify({ loaned_to: fd.get('loaned_to'), loan_due_at: fd.get('loan_due_at') }),
            });
            if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
            toast(t('item.loanedToast'));
            if (!modalClosed && modal.open) renderItemDetail(updated);
            if (onChanged) onChanged();
          } catch (err) {
            toast(err?.message || t('app.requestFailed'), true);
          }
        });
      });
    }

    const retBtn = document.getElementById('btn-return-item');
    if (retBtn) {
      retBtn.addEventListener('click', () => withSubmitLock(retBtn, async () => {
        try {
          const updated = await api(`/api/items/${encodeURIComponent(it.id)}/return`, { method: 'POST' });
          if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
          toast(t('item.returnedToast'));
          if (!modalClosed && modal.open) renderItemDetail(updated);
          if (onChanged) onChanged();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      }));
    }

    document.getElementById('btn-delete-item')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      const ok = await confirmDialog({
        title: t('item.confirmDeleteTitle'),
        message: t('item.confirmDeleteBody', { title: it.title }),
        confirmLabel: t('item.deleteItem'),
      });
      if (!ok) return;
      await withSubmitLock(btn, async () => {
        try {
          await api(`/api/items/${encodeURIComponent(it.id)}`, { method: 'DELETE' });
          toast(t('item.deletedToast'));
          modal.close();
          if (onChanged) onChanged();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });

    document.getElementById('edit-item-form').addEventListener('submit', (e) => {
      e.preventDefault();
      const form = e.currentTarget;
      withSubmitLock(form, async () => {
        const fd = new FormData(form);
        const yr = fd.get('published_year');
        const payload = {
          title: fd.get('title'),
          series_name: fd.get('series_name'),
          volume_number: fd.get('volume_number'),
          authors: fd.get('authors'),
          illustrators: fd.get('illustrators'),
          publisher: fd.get('publisher'),
          published_year: yr ? Number(yr) : null,
          isbn13: fd.get('isbn13'),
          language: fd.get('language'),
          item_type: fd.get('item_type'),
          reading_status: fd.get('reading_status'),
          rating: safeRating(fd.get('rating')),
          location_id: fd.get('location_id'),
          summary: fd.get('summary'),
          notes: fd.get('notes'),
          label_ids: fd.getAll('label_ids'),
          loaned_to: it.loaned_to,
          loaned_at: it.loaned_at,
          loan_due_at: it.loan_due_at,
        };
        try {
          const updated = await api(`/api/items/${encodeURIComponent(it.id)}`, {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(payload),
          });
          if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));
          toast(t('item.savedChangesToast'));
          if (!modalClosed && modal.open) renderItemDetail(updated);
          if (onChanged) onChanged();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });
  }
}

export function openAddItemModal(defaults = {}, onCreated) {
  const modal = document.getElementById('add-modal');
  const body = document.getElementById('add-modal-body');
  if (!modal || !body) return;
  if (typeof activeAddModalCleanup === 'function') {
    activeAddModalCleanup();
    activeAddModalCleanup = null;
  }
  const openerEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  const dflt = defaults && typeof defaults === 'object' ? defaults : {};
  const locations = validObjects(state.locations);

  if (!modal.dataset.backdropBound) {
    modal.dataset.backdropBound = '1';
    modal.addEventListener('click', (e) => {
      if (e.target === modal) modal.close();
    });
    modal.addEventListener('keydown', (e) => trapDialogTab(e, modal));
  }

  const supportsBarcode = typeof window !== 'undefined' && 'BarcodeDetector' in window && typeof navigator !== 'undefined' && navigator.mediaDevices && typeof navigator.mediaDevices.getUserMedia === 'function';

  body.innerHTML = `
    <div class="modal-header">
      <h2 id="add-modal-title">${esc(t('item.addModalTitle'))}</h2>
      <button type="button" class="btn btn-sm" id="btn-close-add-modal">${esc(t('item.close'))}</button>
    </div>
    <div class="modal-content">
      <div class="quick-search-bar">
        <input type="text" id="quick-isbn-input" aria-label="${esc(t('item.quickSearchPlaceholder'))}" placeholder="${esc(t('item.quickSearchPlaceholder'))}" class="quick-search-input">
        <button type="button" class="btn btn-blue" id="btn-isbn-lookup">${esc(t('item.searchCatalogBtn'))}</button>
        ${supportsBarcode ? `<button type="button" class="btn" id="btn-live-barcode">${esc(t('item.liveBarcodeBtn'))}</button>` : ''}
        <label class="btn file-btn-label">
          ${esc(t('item.photoBarcodeBtn'))}
          <input type="file" id="input-quick-photo" class="sr-only" accept="image/*" capture="environment">
        </label>
      </div>

      <div id="barcode-scanner-box" class="barcode-scanner-box" hidden>
        <video id="barcode-video" class="barcode-video" autoplay playsinline muted></video>
        <button type="button" class="btn btn-sm" id="btn-stop-barcode">${esc(t('item.stopCameraBtn'))}</button>
      </div>

      <div id="quick-matches" class="match-list" aria-live="polite"></div>

      <form id="add-item-form" class="form-grid">
        <label class="field full">${esc(t('item.fieldTitleReq'))}
          <input type="text" name="title" value="${esc(dflt.title || '')}" required autofocus>
        </label>
        <label class="field">${esc(t('item.fieldSeries'))}
          <input type="text" name="series_name" value="${esc(dflt.series_name || '')}">
        </label>
        <label class="field">${esc(t('item.fieldVolume'))}
          <input type="text" name="volume_number" value="${esc(dflt.volume_number || '')}">
        </label>
        <label class="field">${esc(t('item.fieldAuthors'))}
          <input type="text" name="authors" value="${esc(dflt.authors || '')}">
        </label>
        <label class="field">${esc(t('item.fieldIllustrators'))}
          <input type="text" name="illustrators">
        </label>
        <label class="field">${esc(t('item.fieldPublisher'))}
          <input type="text" name="publisher">
        </label>
        <label class="field">${esc(t('item.fieldIsbn13'))}
          <input type="text" name="isbn13">
        </label>
        <label class="field">${esc(t('item.fieldType'))}
          <select name="item_type">
            ${['book', 'comic', 'manga', 'graphic_novel', 'magazine'].map((tp) => `<option value="${tp}">${esc(tItemType(tp))}</option>`).join('')}
          </select>
        </label>
        <label class="field">${esc(t('item.fieldLanguage'))}
          <input type="text" name="language" placeholder="${esc(t('scan.languagePlaceholder'))}">
        </label>
        <label class="field full">${esc(t('item.fieldLocation'))}
          <select name="location_id">
            <option value="">${esc(t('item.noneOption'))}</option>
            ${locations.map((l) => `<option value="${esc(l.id)}">${esc(l.path)}</option>`).join('')}
          </select>
        </label>
        <label class="field full">${esc(t('item.fieldSummary'))}
          <textarea name="summary" rows="2"></textarea>
        </label>
        <div class="full custom-cover-field">
          <span class="custom-cover-label">${esc(t('item.customCoverLabel'))}</span>
          <div class="custom-cover-row">
            <img id="add-cover-preview" class="add-cover-preview" alt="" hidden>
            <div class="row-actions">
              <label class="btn btn-sm file-btn-label">
                ${esc(t('item.takeCoverPhoto'))}
                <input type="file" id="input-add-camera-cover" class="sr-only" accept="image/*" capture="environment">
              </label>
              <label class="btn btn-sm file-btn-label">
                ${esc(t('item.uploadCustomCover'))}
                <input type="file" id="input-add-upload-cover" class="sr-only" accept="image/*">
              </label>
              <button type="button" class="btn btn-sm btn-danger" id="btn-clear-add-cover" hidden>${esc(t('item.clearCoverPhoto'))}</button>
            </div>
          </div>
          <div id="add-cover-status" class="muted add-cover-status" hidden></div>
        </div>
        <input type="hidden" name="cover_source_url" value="">
        <input type="hidden" name="published_year" value="">
        <div class="full row-actions-end">
          <button type="submit" class="btn btn-primary">${esc(t('item.addSubmitBtn'))}</button>
        </div>
      </form>
    </div>
  `;

  if (!modal.open) modal.showModal();
  let addModalClosed = false;
  let barcodeStream = null;
  let barcodeTimer = null;
  let pendingCoverBlob = null;
  let pendingCoverPreviewUrl = '';

  const updatePendingCoverUI = () => {
    const img = document.getElementById('add-cover-preview');
    const clearBtn = document.getElementById('btn-clear-add-cover');
    const status = document.getElementById('add-cover-status');
    if (pendingCoverBlob && pendingCoverPreviewUrl) {
      if (img) {
        img.src = pendingCoverPreviewUrl;
        img.alt = t('item.customCoverLabel');
        img.hidden = false;
      }
      if (clearBtn) clearBtn.hidden = false;
      if (status) {
        status.textContent = t('item.coverPhotoAttached');
        status.hidden = false;
      }
    } else {
      if (img) {
        img.removeAttribute('src');
        img.alt = '';
        img.hidden = true;
      }
      if (clearBtn) clearBtn.hidden = true;
      if (status) {
        status.textContent = '';
        status.hidden = true;
      }
    }
  };

  const clearPendingCover = () => {
    if (pendingCoverPreviewUrl) {
      URL.revokeObjectURL(pendingCoverPreviewUrl);
      pendingCoverPreviewUrl = '';
    }
    pendingCoverBlob = null;
    updatePendingCoverUI();
  };

  const setPendingCover = async (fileOrBlob, showToast = false) => {
    if (!fileOrBlob || addModalClosed) return;
    try {
      const scanCfg = await getScanConfig().catch(() => null);
      const { blob } = await resizeImageForUpload(fileOrBlob, Number(scanCfg?.cover_max_dim || 0));
      if (addModalClosed || !modal.open) return;
      if (pendingCoverPreviewUrl) URL.revokeObjectURL(pendingCoverPreviewUrl);
      pendingCoverBlob = blob;
      pendingCoverPreviewUrl = URL.createObjectURL(blob);
      updatePendingCoverUI();
      if (showToast) toast(t('item.coverPhotoAttached'));
    } catch (err) {
      toast(err?.message || t('app.requestFailed'), true);
    }
  };

  const stopBarcodeScanner = () => {
    if (barcodeTimer) {
      clearTimeout(barcodeTimer);
      barcodeTimer = null;
    }
    if (barcodeStream) {
      barcodeStream.getTracks().forEach((tr) => tr.stop());
      barcodeStream = null;
    }
    const box = document.getElementById('barcode-scanner-box');
    const video = document.getElementById('barcode-video');
    if (video) video.srcObject = null;
    if (box) box.hidden = true;
  };

  const cleanupAddModal = () => {
    addModalClosed = true;
    stopBarcodeScanner();
    clearPendingCover();
    modal.removeEventListener('close', onAddModalClose);
    if (activeAddModalCleanup === cleanupAddModal) {
      activeAddModalCleanup = null;
    }
  };

  const onAddModalClose = () => {
    cleanupAddModal();
    if (openerEl && openerEl.isConnected) openerEl.focus();
  };

  activeAddModalCleanup = cleanupAddModal;
  modal.addEventListener('close', onAddModalClose, { once: true });
  document.getElementById('btn-close-add-modal').addEventListener('click', () => {
    cleanupAddModal();
    modal.close();
  });
  document.getElementById('btn-clear-add-cover').addEventListener('click', clearPendingCover);
  document.getElementById('input-add-camera-cover').addEventListener('change', (e) => {
    setPendingCover(e.target.files?.[0], true);
    e.target.value = '';
  });
  document.getElementById('input-add-upload-cover').addEventListener('change', (e) => {
    setPendingCover(e.target.files?.[0], true);
    e.target.value = '';
  });

  if (supportsBarcode) {
    document.getElementById('btn-stop-barcode').addEventListener('click', stopBarcodeScanner);
    document.getElementById('btn-live-barcode').addEventListener('click', async () => {
      stopBarcodeScanner();
      const box = document.getElementById('barcode-scanner-box');
      const video = document.getElementById('barcode-video');
      try {
        const stream = await navigator.mediaDevices.getUserMedia({ video: { facingMode: 'environment' } });
        if (addModalClosed || !modal.open) {
          stream.getTracks().forEach((tr) => tr.stop());
          return;
        }
        barcodeStream = stream;
        video.srcObject = barcodeStream;
        box.hidden = false;
        const detector = new window.BarcodeDetector({ formats: ['ean_13', 'ean_8', 'upc_a'] });
        const scanTick = async () => {
          if (!barcodeStream || addModalClosed || !modal.open) return;
          if (video.readyState >= 2) {
            try {
              const codes = await detector.detect(video);
              if (codes && codes.length > 0 && codes[0].rawValue) {
                const isbn = codes[0].rawValue.trim();
                const input = document.getElementById('quick-isbn-input');
                if (input) input.value = isbn;
                stopBarcodeScanner();
                toast(t('item.scannedIsbnToast', { isbn }));
                document.getElementById('btn-isbn-lookup')?.click();
                return;
              }
            } catch {
              // ignore frame decode error and retry
            }
          }
          if (barcodeStream && !addModalClosed && modal.open) {
            barcodeTimer = setTimeout(scanTick, 250);
          }
        };
        barcodeTimer = setTimeout(scanTick, 250);
      } catch (err) {
        stopBarcodeScanner();
        toast(t('item.cameraUnavailable', { error: err?.message || t('app.requestFailed') }), true);
      }
    });
  }

  const applyMatches = (matches) => {
    const box = document.getElementById('quick-matches');
    if (!box) return;
    const validMatches = validObjects(matches);
    if (!validMatches.length) {
      box.innerHTML = `<div class="muted picker-status-note">${esc(t('item.noCatalogMatches'))}</div>`;
      return;
    }
    box.innerHTML = validMatches.map((m, idx) => {
      const safeCover = safeHttpUrl(m.cover_url);
      return `
      <button type="button" class="match-card" data-qm-idx="${idx}">
        ${safeCover ? `<img src="${esc(safeCover)}" alt="" loading="lazy" decoding="async" referrerpolicy="no-referrer">` : ''}
        <div class="match-card-info">
          <strong>${esc(m.title)}</strong>
          <small>${esc(m.authors || '')} ${m.publisher ? '· ' + esc(m.publisher) : ''} · <span class="badge">${esc(m.source)}</span></small>
        </div>
      </button>
    `;
    }).join('');
    box.querySelectorAll('img').forEach((img) => {
      img.addEventListener('error', () => { img.hidden = true; }, { once: true });
    });
    box.querySelectorAll('.match-card').forEach((btn) => {
      btn.addEventListener('click', () => {
        const m = validMatches[Number(btn.dataset.qmIdx)];
        const f = document.getElementById('add-item-form');
        if (!m || !f) return;
        if (m.title) f.title.value = m.title;
        if (m.authors) f.authors.value = m.authors;
        if (m.publisher) f.publisher.value = m.publisher;
        if (m.isbn13) f.isbn13.value = m.isbn13;
        else if (m.isbn10) f.isbn13.value = m.isbn10;
        if (m.language) f.language.value = m.language;
        if (m.summary) f.summary.value = m.summary;
        const safeMatchCover = safeHttpUrl(m.cover_url);
        if (safeMatchCover) f.cover_source_url.value = safeMatchCover;
        if (m.published_year) f.published_year.value = String(m.published_year);
        toast(t('item.populatedFromToast', { source: m.source }));
      });
    });
  };

  document.getElementById('quick-isbn-input')?.addEventListener('keydown', (e) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      document.getElementById('btn-isbn-lookup')?.click();
    }
  });

  document.getElementById('btn-isbn-lookup').addEventListener('click', (e) => withSubmitLock(e.currentTarget, async () => {
    const input = document.getElementById('quick-isbn-input');
    const q = input ? input.value.trim() : '';
    if (!q) return;
    const isISBN = /^[0-9Xx-\s]{10,17}$/.test(q);
    const qs = new URLSearchParams(isISBN ? { isbn: q } : { title: q });
    try {
      const data = await api('/api/lookup?' + qs.toString());
      if (addModalClosed || !modal.open) return;
      applyMatches(Array.isArray(data?.matches) ? data.matches : []);
    } catch (err) {
      toast(err?.message || t('app.requestFailed'), true);
    }
  }));

  const identifyQuickPhoto = async (file) => {
    if (!file || addModalClosed) return;
    try {
      const scanCfg = await getScanConfig().catch(() => null);
      const { blob } = await resizeImageForUpload(file, Number(scanCfg?.quick_identify_max_dim || 0));
      if (addModalClosed || !modal.open) return;
      const fd = new FormData();
      fd.append('image', blob, 'item.jpg');
      const res = await api('/api/quick-identify', { method: 'POST', body: fd });
      if (addModalClosed || !modal.open) return;
      const d = res && typeof res.detected === 'object' && res.detected ? res.detected : {};
      const matches = Array.isArray(res?.matches) ? res.matches : [];
      const f = document.getElementById('add-item-form');
      if (!f) return;
      if (d.title) f.title.value = d.title;
      if (d.series_name) f.series_name.value = d.series_name;
      if (d.volume_number) f.volume_number.value = d.volume_number;
      if (d.authors) f.authors.value = d.authors;
      if (d.illustrators) f.illustrators.value = d.illustrators;
      if (d.publisher) f.publisher.value = d.publisher;
      if (d.isbn) f.isbn13.value = d.isbn;
      if (d.item_type) f.item_type.value = d.item_type;
      if (d.language) f.language.value = d.language;
      applyMatches(matches);
      if (!pendingCoverBlob && !matches.some((m) => m && typeof m === 'object' && safeHttpUrl(m.cover_url))) {
        await setPendingCover(file, false);
      }
      toast(t('item.identifiedPhotoToast'));
    } catch (err) {
      handleAIError(err, () => identifyQuickPhoto(file));
    }
  };

  document.getElementById('input-quick-photo').addEventListener('change', async (e) => {
    const file = e.target.files?.[0];
    e.target.value = '';
    if (!file) return;
    await identifyQuickPhoto(file);
  });

  document.getElementById('add-item-form').addEventListener('submit', (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    withSubmitLock(form, async () => {
      const fd = new FormData(form);
      const yr = fd.get('published_year');
      try {
        const item = await api('/api/items', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            title: fd.get('title'),
            series_name: fd.get('series_name'),
            volume_number: fd.get('volume_number'),
            authors: fd.get('authors'),
            illustrators: fd.get('illustrators'),
            publisher: fd.get('publisher'),
            isbn13: fd.get('isbn13'),
            item_type: fd.get('item_type'),
            language: fd.get('language'),
            location_id: fd.get('location_id'),
            summary: fd.get('summary'),
            cover_source_url: pendingCoverBlob ? '' : safeHttpUrl(fd.get('cover_source_url')),
            published_year: yr ? Number(yr) : null,
          }),
        });
        if (!item || typeof item !== 'object' || !item.id) {
          throw new Error(t('app.requestFailed'));
        }
        if (pendingCoverBlob) {
          try {
            const cfd = new FormData();
            cfd.append('cover', pendingCoverBlob, 'cover.jpg');
            await api(`/api/items/${encodeURIComponent(item.id)}/cover`, { method: 'POST', body: cfd });
          } catch (coverErr) {
            toast(t('item.coverUploadFailed', { error: coverErr?.message || t('app.requestFailed') }), true);
          }
        }
        clearPendingCover();
        toast(t('item.addedItemToast', { title: item.title }));
        modal.close();
        if (onCreated) onCreated();
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
      }
    });
  });
}
