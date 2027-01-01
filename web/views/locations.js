import { api, applyDynamicVisuals, esc, safeColor, state, toast, refreshRefs, confirmDialog, withSubmitLock } from '../app.js';
import { isDemoMode } from '../auth.js';
import { t } from '../i18n.js';

let editingLocId = '';
let editingLblId = '';

function validObjects(arr) {
  return Array.isArray(arr) ? arr.filter((x) => x && typeof x === 'object') : [];
}

function getDescendantLocationIds(rootId, locations) {
  const blocked = new Set([rootId]);
  let added = true;
  while (added) {
    added = false;
    for (const loc of locations) {
      if (loc.parent_id && blocked.has(loc.parent_id) && !blocked.has(loc.id)) {
        blocked.add(loc.id);
        added = true;
      }
    }
  }
  return blocked;
}

export async function renderLocations(container, signal) {
  if (!container || signal?.aborted) return;

  const locations = validObjects(state.locations);
  const labels = validObjects(state.labels);

  if (editingLocId && !locations.some((l) => l.id === editingLocId)) {
    editingLocId = '';
  }
  if (editingLblId && !labels.some((lb) => lb.id === editingLblId)) {
    editingLblId = '';
  }
  const demo = isDemoMode();

  container.innerHTML = `
    <h1 class="sr-only">${esc(t('locations.heading'))}</h1>
    <div class="two-col-grid">
      <section class="panel">
        <div class="panel-title-row">
          <h2 class="panel-heading-top">${esc(t('locations.heading'))}</h2>
          ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : ''}
        </div>
        <p class="muted">${esc(t('locations.subtitle'))}</p>

        ${demo ? `<p class="muted demo-ro-note">${esc(t('demo.readOnlyError'))}</p>` : `<form id="loc-form" class="form-grid form-mb">
          <label class="field">${esc(t('locations.fieldName'))}
            <input type="text" name="name" placeholder="${esc(t('locations.namePlaceholder'))}" required>
          </label>
          <label class="field">${esc(t('locations.fieldParent'))}
            <select name="parent_id">
              <option value="">${esc(t('locations.topLevel'))}</option>
              ${locations.map((l) => `<option value="${esc(l.id)}">${esc(l.path)}</option>`).join('')}
            </select>
          </label>
          <label class="field full">${esc(t('locations.fieldDesc'))}
            <input type="text" name="description" placeholder="${esc(t('locations.descPlaceholder'))}">
          </label>
          <div class="full">
            <button type="submit" class="btn btn-primary">${esc(t('locations.addBtn'))}</button>
          </div>
        </form>`}

        <div class="table-wrap">
          <table class="data-table" aria-label="${esc(t('locations.heading'))}">
            <thead><tr><th scope="col">${esc(t('locations.thPath'))}</th><th scope="col">${esc(t('locations.thItems'))}</th><th scope="col"><span class="sr-only">${esc(t('locations.editBtn'))}</span></th></tr></thead>
            <tbody>
              ${locations.length === 0 ? `<tr><td colspan="3" class="muted">${esc(t('locations.emptyLocs'))}</td></tr>` : ''}
              ${locations.map((l) => {
                if (editingLocId === l.id) {
                  const disallowedParents = getDescendantLocationIds(l.id, locations);
                  return `
                    <tr class="inline-edit-row">
                      <td colspan="3">
                        <form class="form-grid inline-edit-form" data-save-loc-form="${esc(l.id)}">
                          <label class="field">${esc(t('locations.fieldName'))}
                            <input type="text" name="name" value="${esc(l.name)}" required>
                          </label>
                          <label class="field">${esc(t('locations.fieldParent'))}
                            <select name="parent_id">
                              <option value="">${esc(t('locations.topLevel'))}</option>
                              ${locations
                                .filter((p) => !disallowedParents.has(p.id))
                                .map((p) => `<option value="${esc(p.id)}" ${l.parent_id === p.id ? 'selected' : ''}>${esc(p.path)}</option>`)
                                .join('')}
                            </select>
                          </label>
                          <label class="field full">${esc(t('locations.fieldDesc'))}
                            <input type="text" name="description" value="${esc(l.description || '')}">
                          </label>
                          <div class="full row-actions row-actions-end">
                            <button type="button" class="btn btn-sm" data-cancel-edit-loc>${esc(t('locations.cancelBtn'))}</button>
                            <button type="submit" class="btn btn-sm btn-primary">${esc(t('locations.saveBtn'))}</button>
                          </div>
                        </form>
                      </td>
                    </tr>
                  `;
                }
                return `
                  <tr>
                    <td>
                      <strong>${esc(l.path)}</strong>
                      ${l.description ? `<div class="muted loc-desc-note">${esc(l.description)}</div>` : ''}
                    </td>
                    <td>${esc(l.total_count)}</td>
                    <td class="table-actions-cell">
                      ${demo ? '' : `<div class="row-actions row-actions-end">
                        <button type="button" class="btn btn-sm" data-edit-loc="${esc(l.id)}" aria-label="${esc(t('locations.editBtn') + ': ' + (l.path || ''))}">${esc(t('locations.editBtn'))}</button>
                        <button type="button" class="btn btn-sm btn-danger" data-del-loc="${esc(l.id)}" data-del-loc-name="${esc(l.path)}" aria-label="${esc(t('locations.deleteBtn') + ': ' + (l.path || ''))}">${esc(t('locations.deleteBtn'))}</button>
                      </div>`}
                    </td>
                  </tr>
                `;
              }).join('')}
            </tbody>
          </table>
        </div>
      </section>

      <section class="panel">
        <div class="panel-title-row">
          <h2 class="panel-heading-top">${esc(t('locations.labelsHeading'))}</h2>
          ${demo ? `<span class="badge">${esc(t('demo.readOnlyBadge'))}</span>` : ''}
        </div>
        <p class="muted">${esc(t('locations.labelsSubtitle'))}</p>

        ${demo ? '' : `<form id="lbl-form" class="form-grid form-mb">
          <label class="field">${esc(t('locations.fieldLabelName'))}
            <input type="text" name="name" placeholder="${esc(t('locations.labelPlaceholder'))}" required>
          </label>
          <label class="field">${esc(t('locations.fieldColor'))}
            <input type="color" name="color" value="#b45309" class="color-swatch-input">
          </label>
          <div class="full">
            <button type="submit" class="btn btn-primary">${esc(t('locations.addLabelBtn'))}</button>
          </div>
        </form>`}

        <div class="table-wrap">
          <table class="data-table" aria-label="${esc(t('locations.labelsHeading'))}">
            <thead><tr><th scope="col">${esc(t('locations.thLabel'))}</th><th scope="col">${esc(t('locations.thItems'))}</th><th scope="col"><span class="sr-only">${esc(t('locations.editBtn'))}</span></th></tr></thead>
            <tbody>
              ${labels.length === 0 ? `<tr><td colspan="3" class="muted">${esc(t('locations.emptyLabels'))}</td></tr>` : ''}
              ${labels.map((lb) => {
                if (editingLblId === lb.id) {
                  return `
                    <tr class="inline-edit-row">
                      <td colspan="3">
                        <form class="form-grid inline-edit-form" data-save-lbl-form="${esc(lb.id)}">
                          <label class="field">${esc(t('locations.fieldLabelName'))}
                            <input type="text" name="name" value="${esc(lb.name)}" required>
                          </label>
                          <label class="field">${esc(t('locations.fieldColor'))}
                            <input type="color" name="color" value="${esc(safeColor(lb.color, '#b45309'))}" class="color-swatch-input">
                          </label>
                          <div class="full row-actions row-actions-end">
                            <button type="button" class="btn btn-sm" data-cancel-edit-lbl>${esc(t('locations.cancelBtn'))}</button>
                            <button type="submit" class="btn btn-sm btn-primary">${esc(t('locations.saveBtn'))}</button>
                          </div>
                        </form>
                      </td>
                    </tr>
                  `;
                }
                return `
                  <tr>
                    <td><span class="label-dot" data-bg-color="${esc(safeColor(lb.color))}"></span><strong>${esc(lb.name)}</strong></td>
                    <td>${esc(lb.item_count)}</td>
                    <td class="table-actions-cell">
                      ${demo ? '' : `<div class="row-actions row-actions-end">
                        <button type="button" class="btn btn-sm" data-edit-lbl="${esc(lb.id)}" aria-label="${esc(t('locations.editBtn') + ': ' + (lb.name || ''))}">${esc(t('locations.editBtn'))}</button>
                        <button type="button" class="btn btn-sm btn-danger" data-del-lbl="${esc(lb.id)}" data-del-lbl-name="${esc(lb.name)}" aria-label="${esc(t('locations.deleteBtn') + ': ' + (lb.name || ''))}">${esc(t('locations.deleteBtn'))}</button>
                      </div>`}
                    </td>
                  </tr>
                `;
              }).join('')}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  `;
  applyDynamicVisuals(container);

  const reloadView = async () => {
    await refreshRefs({ signal });
    await renderLocations(container, signal);
  };

  document.getElementById('loc-form')?.addEventListener('submit', (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    withSubmitLock(form, async () => {
      const fd = new FormData(form);
      try {
        await api('/api/locations', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            name: fd.get('name'),
            parent_id: fd.get('parent_id'),
            description: fd.get('description'),
          }),
        });
        toast(t('locations.addedLocToast'));
        await reloadView();
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
      }
    });
  });

  document.getElementById('lbl-form')?.addEventListener('submit', (e) => {
    e.preventDefault();
    const form = e.currentTarget;
    withSubmitLock(form, async () => {
      const fd = new FormData(form);
      try {
        await api('/api/labels', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ name: fd.get('name'), color: fd.get('color') }),
        });
        toast(t('locations.addedLabelToast'));
        await reloadView();
      } catch (err) {
        toast(err?.message || t('app.requestFailed'), true);
      }
    });
  });

  container.querySelectorAll('[data-edit-loc]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (signal?.aborted) return;
      editingLocId = btn.dataset.editLoc;
      renderLocations(container, signal);
      container.querySelector(`[data-save-loc-form="${CSS.escape(editingLocId)}"] input[name="name"]`)?.focus();
    });
  });

  container.querySelectorAll('[data-cancel-edit-loc]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (signal?.aborted) return;
      const restoreId = editingLocId;
      editingLocId = '';
      renderLocations(container, signal);
      if (restoreId) {
        container.querySelector(`[data-edit-loc="${CSS.escape(restoreId)}"]`)?.focus();
      }
    });
  });

  container.querySelectorAll('[data-save-loc-form]').forEach((form) => {
    form.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        form.querySelector('[data-cancel-edit-loc]')?.click();
      }
    });
    form.addEventListener('submit', (e) => {
      e.preventDefault();
      withSubmitLock(form, async () => {
        const id = form.dataset.saveLocForm;
        if (!id) return;
        const fd = new FormData(form);
        try {
          await api('/api/locations/' + encodeURIComponent(id), {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
              name: fd.get('name'),
              parent_id: fd.get('parent_id'),
              description: fd.get('description'),
            }),
          });
          editingLocId = '';
          toast(t('locations.updatedLocToast'));
          await reloadView();
          if (!signal?.aborted) {
            container.querySelector(`[data-edit-loc="${CSS.escape(id)}"]`)?.focus();
          }
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });
  });

  container.querySelectorAll('[data-edit-lbl]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (signal?.aborted) return;
      editingLblId = btn.dataset.editLbl;
      renderLocations(container, signal);
      container.querySelector(`[data-save-lbl-form="${CSS.escape(editingLblId)}"] input[name="name"]`)?.focus();
    });
  });

  container.querySelectorAll('[data-cancel-edit-lbl]').forEach((btn) => {
    btn.addEventListener('click', () => {
      if (signal?.aborted) return;
      const restoreId = editingLblId;
      editingLblId = '';
      renderLocations(container, signal);
      if (restoreId) {
        container.querySelector(`[data-edit-lbl="${CSS.escape(restoreId)}"]`)?.focus();
      }
    });
  });

  container.querySelectorAll('[data-save-lbl-form]').forEach((form) => {
    form.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        form.querySelector('[data-cancel-edit-lbl]')?.click();
      }
    });
    form.addEventListener('submit', (e) => {
      e.preventDefault();
      withSubmitLock(form, async () => {
        const id = form.dataset.saveLblForm;
        if (!id) return;
        const fd = new FormData(form);
        try {
          await api('/api/labels/' + encodeURIComponent(id), {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ name: fd.get('name'), color: fd.get('color') }),
          });
          editingLblId = '';
          toast(t('locations.updatedLabelToast'));
          await reloadView();
          if (!signal?.aborted) {
            container.querySelector(`[data-edit-lbl="${CSS.escape(id)}"]`)?.focus();
          }
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });
  });

  container.querySelectorAll('[data-del-loc]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const id = btn.dataset.delLoc;
      if (!id) return;
      const ok = await confirmDialog({
        title: t('locations.confirmDeleteLocTitle'),
        message: t('locations.confirmDeleteLocBody', { name: btn.dataset.delLocName || '' }),
        confirmLabel: t('locations.deleteBtn'),
      });
      if (!ok || signal?.aborted) return;
      await withSubmitLock(btn, async () => {
        try {
          await api('/api/locations/' + encodeURIComponent(id), { method: 'DELETE' });
          toast(t('locations.deletedLocToast'));
          await reloadView();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });
  });

  container.querySelectorAll('[data-del-lbl]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      const id = btn.dataset.delLbl;
      if (!id) return;
      const ok = await confirmDialog({
        title: t('locations.confirmDeleteLblTitle'),
        message: t('locations.confirmDeleteLblBody', { name: btn.dataset.delLblName || '' }),
        confirmLabel: t('locations.deleteBtn'),
      });
      if (!ok || signal?.aborted) return;
      await withSubmitLock(btn, async () => {
        try {
          await api('/api/labels/' + encodeURIComponent(id), { method: 'DELETE' });
          toast(t('locations.deletedLabelToast'));
          await reloadView();
        } catch (err) {
          toast(err?.message || t('app.requestFailed'), true);
        }
      });
    });
  });
}
