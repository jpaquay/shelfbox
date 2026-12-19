import { api, esc, state, toast } from '../app.js';
import { t } from '../i18n.js';

export async function renderLocations(container) {
  container.innerHTML = `
    <div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(min(340px,100%),1fr));gap:1rem;align-items:start;">
      <section class="panel">
        <h2 style="margin-top:0;">${esc(t('locations.heading'))}</h2>
        <p class="muted">${esc(t('locations.subtitle'))}</p>

        <form id="loc-form" class="form-grid" style="margin-bottom:1rem;">
          <label class="field">${esc(t('locations.fieldName'))}
            <input type="text" name="name" placeholder="${esc(t('locations.namePlaceholder'))}" required>
          </label>
          <label class="field">${esc(t('locations.fieldParent'))}
            <select name="parent_id">
              <option value="">${esc(t('locations.topLevel'))}</option>
              ${state.locations.map((l) => `<option value="${esc(l.id)}">${esc(l.path)}</option>`).join('')}
            </select>
          </label>
          <label class="field full">${esc(t('locations.fieldDesc'))}
            <input type="text" name="description" placeholder="${esc(t('locations.descPlaceholder'))}">
          </label>
          <div class="full">
            <button type="submit" class="btn btn-primary">${esc(t('locations.addBtn'))}</button>
          </div>
        </form>

        <div class="table-wrap">
          <table class="data-table">
            <thead><tr><th>${esc(t('locations.thPath'))}</th><th>${esc(t('locations.thItems'))}</th><th></th></tr></thead>
            <tbody>
              ${state.locations.length === 0 ? `<tr><td colspan="3" class="muted">${esc(t('locations.emptyLocs'))}</td></tr>` : ''}
              ${state.locations.map((l) => `
                <tr>
                  <td>
                    <strong>${esc(l.path)}</strong>
                    ${l.description ? `<div class="muted" style="font-size:0.76rem;">${esc(l.description)}</div>` : ''}
                  </td>
                  <td>${l.total_count}</td>
                  <td style="text-align:right;">
                    <button type="button" class="btn btn-sm btn-danger" data-del-loc="${esc(l.id)}">${esc(t('locations.deleteBtn'))}</button>
                  </td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      </section>

      <section class="panel">
        <h2 style="margin-top:0;">${esc(t('locations.labelsHeading'))}</h2>
        <p class="muted">${esc(t('locations.labelsSubtitle'))}</p>

        <form id="lbl-form" class="form-grid" style="margin-bottom:1rem;">
          <label class="field">${esc(t('locations.fieldLabelName'))}
            <input type="text" name="name" placeholder="${esc(t('locations.labelPlaceholder'))}" required>
          </label>
          <label class="field">${esc(t('locations.fieldColor'))}
            <input type="color" name="color" value="#b45309" style="height:36px;padding:2px;">
          </label>
          <div class="full">
            <button type="submit" class="btn btn-primary">${esc(t('locations.addLabelBtn'))}</button>
          </div>
        </form>

        <div class="table-wrap">
          <table class="data-table">
            <thead><tr><th>${esc(t('locations.thLabel'))}</th><th>${esc(t('locations.thItems'))}</th><th></th></tr></thead>
            <tbody>
              ${state.labels.length === 0 ? `<tr><td colspan="3" class="muted">${esc(t('locations.emptyLabels'))}</td></tr>` : ''}
              ${state.labels.map((lb) => `
                <tr>
                  <td><span class="label-dot" style="background:${esc(lb.color)};"></span><strong>${esc(lb.name)}</strong></td>
                  <td>${lb.item_count}</td>
                  <td style="text-align:right;">
                    <button type="button" class="btn btn-sm btn-danger" data-del-lbl="${esc(lb.id)}">${esc(t('locations.deleteBtn'))}</button>
                  </td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      </section>
    </div>
  `;

  document.getElementById('loc-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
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
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    } catch (err) {
      toast(err.message, true);
    }
  });

  document.getElementById('lbl-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    try {
      await api('/api/labels', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: fd.get('name'), color: fd.get('color') }),
      });
      toast(t('locations.addedLabelToast'));
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    } catch (err) {
      toast(err.message, true);
    }
  });

  container.querySelectorAll('[data-del-loc]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      try {
        await api('/api/locations/' + encodeURIComponent(btn.dataset.delLoc), { method: 'DELETE' });
        toast(t('locations.deletedLocToast'));
        window.dispatchEvent(new HashChangeEvent('hashchange'));
      } catch (err) {
        toast(err.message, true);
      }
    });
  });

  container.querySelectorAll('[data-del-lbl]').forEach((btn) => {
    btn.addEventListener('click', async () => {
      try {
        await api('/api/labels/' + encodeURIComponent(btn.dataset.delLbl), { method: 'DELETE' });
        toast(t('locations.deletedLabelToast'));
        window.dispatchEvent(new HashChangeEvent('hashchange'));
      } catch (err) {
        toast(err.message, true);
      }
    });
  });
}
