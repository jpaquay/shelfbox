package web

import (
	"io/fs"
	"strings"
	"testing"
)

func TestWebA11yInvariants(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	indexHTML := read("index.html")
	for _, want := range []string{
		`id="offline-banner" class="offline-banner" role="status" aria-live="polite"`,
		`id="voice-status-text" role="status" aria-live="polite"`,
		`id="voice-transcripts" role="log" aria-live="polite"`,
		`id="toast-region" class="toast-region" aria-live="polite" aria-relevant="additions text"`,
		`id="voice-text-input"`,
		`data-i18n-aria-label="voice.inputAria"`,
		`id="voice-dock-close"`,
		`id="privacy-close-x"`,
		`id="import-modal" class="sheet-modal import-modal" aria-labelledby="import-modal-title"`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing required a11y markup %q", want)
		}
	}

	styles := read("styles.css")
	outlineNoneIdx := strings.Index(styles, "outline: none;")
	focusBlockIdx := strings.Index(styles, "input:focus-visible,")
	if outlineNoneIdx < 0 {
		t.Fatalf("styles.css expected input focus block with outline: none")
	}
	if focusBlockIdx <= outlineNoneIdx {
		t.Errorf("styles.css must define :focus-visible outline for input/select/textarea/button after outline: none rule")
	}
	for _, sel := range []string{
		"button:focus-visible,",
		"input:focus-visible,",
		"select:focus-visible,",
		"textarea:focus-visible,",
	} {
		if !strings.Contains(styles, sel) {
			t.Errorf("styles.css missing focus-visible selector %q", sel)
		}
	}

	appJS := read("app.js")
	if strings.Contains(appJS, "modal.addEventListener('click', onBackdropClick, { once: true })") {
		t.Errorf("app.js confirmDialog must not register backdrop click listener with { once: true }")
	}
	if !strings.Contains(appJS, "modal.removeEventListener('click', onBackdropClick)") ||
		!strings.Contains(appJS, "modal.removeEventListener('cancel', onCancel)") {
		t.Errorf("app.js confirmDialog must remove click and cancel listeners in finish()")
	}
	if !strings.Contains(appJS, "el.setAttribute('aria-live', isError ? 'assertive' : 'polite')") {
		t.Errorf("app.js toast() must set aria-live based on error severity")
	}

	byok := read("byok_wizard.js")
	if !strings.Contains(byok, `aria-current="step"`) {
		t.Errorf("byok_wizard.js must mark active step pill with aria-current=\"step\"")
	}
	if !strings.Contains(byok, "statusBox.setAttribute('role', kind === 'error' ? 'alert' : 'status')") {
		t.Errorf("byok_wizard.js must announce probe/validation errors with role=alert")
	}
	if !strings.Contains(byok, "statusBox.setAttribute('aria-live', kind === 'error' ? 'assertive' : 'polite')") {
		t.Errorf("byok_wizard.js must set aria-live based on status severity")
	}

	collection := read("views/collection.js")
	if !strings.Contains(collection, `<div class="active-filters-bar" role="region" aria-label=`) {
		t.Errorf("views/collection.js active-filters-bar must declare role=region for its aria-label")
	}
	if !strings.Contains(collection, `<span class="lbl-pip" role="img" aria-label=`) {
		t.Errorf("views/collection.js label pip must expose role=img and aria-label")
	}
	if !strings.Contains(collection, `<span class="card-stars" role="img"`) {
		t.Errorf("views/collection.js card-stars must expose role=img for its aria-label")
	}

	itemDetail := read("views/item_detail.js")
	if !strings.Contains(itemDetail, `id="quick-isbn-input" aria-label=`) {
		t.Errorf("views/item_detail.js #quick-isbn-input must have an explicit aria-label")
	}
	if !strings.Contains(itemDetail, `id="online-cover-picker" aria-live="polite"`) {
		t.Errorf("views/item_detail.js #online-cover-picker must declare aria-live=polite")
	}
	if !strings.Contains(itemDetail, `id="quick-matches" class="match-list" aria-live="polite"`) {
		t.Errorf("views/item_detail.js #quick-matches must declare aria-live=polite")
	}

	locs := read("views/locations.js")
	for _, want := range []string{
		`data-edit-loc="${esc(l.id)}" aria-label=`,
		`data-del-loc="${esc(l.id)}" data-del-loc-name="${esc(l.path)}" aria-label=`,
		`data-edit-lbl="${esc(lb.id)}" aria-label=`,
		`data-del-lbl="${esc(lb.id)}" data-del-lbl-name="${esc(lb.name)}" aria-label=`,
	} {
		if !strings.Contains(locs, want) {
			t.Errorf("views/locations.js missing accessible row button label matching %q", want)
		}
	}

	scan := read("views/scan.js")
	for _, want := range []string{
		`class="triage-strip" role="region" aria-label=`,
		`class="progress-track scan-workspace-progress" role="progressbar" aria-label=`,
		`class="shelf-overlay" viewBox="0 0 1000 1000" preserveAspectRatio="none" role="group" aria-label=`,
		`data-batch-check="${esc(c.id)}" aria-label="${esc(t('scan.batchSelectSpineAria'`,
		`data-edit-cand="${esc(c.id)}" aria-label=`,
		`id="cand-matches" class="match-list" aria-live="polite"`,
		`if (document.querySelector('dialog[open]')) return;`,
		`missedOpenerEl`,
	} {
		if !strings.Contains(scan, want) {
			t.Errorf("views/scan.js missing required a11y guard %q", want)
		}
	}
}

func TestWebSafeEscapingInvariants(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	targets := []string{
		"app.js",
		"byok_wizard.js",
		"import_queue.js",
		"views/collection.js",
		"views/item_detail.js",
		"views/locations.js",
		"views/scan.js",
	}
	forbidden := []string{
		"document.write(",
		"outerHTML",
		"insertAdjacentHTML(",
		"eval(",
		"new Function(",
	}
	for _, p := range targets {
		src := read(p)
		for _, bad := range forbidden {
			if strings.Contains(src, bad) {
				t.Errorf("%s must not contain unsafe DOM/JS sink %q", p, bad)
			}
		}
	}

	appJS := read("app.js")
	if !strings.Contains(appJS, `raw.replace(/[\x00-\x20\x7f]/g, '')`) {
		t.Errorf("app.js url() must strip ASCII control chars before scheme check")
	}

	collection := read("views/collection.js")
	for _, want := range []string{
		`tHtml(coversProgressKey,`,
		`tHtml('collection.showingRange',`,
		`tHtml('collection.showingRangeShort',`,
	} {
		if !strings.Contains(collection, want) {
			t.Errorf("views/collection.js must use %s for HTML-safe interpolation", want)
		}
	}

	itemDetail := read("views/item_detail.js")
	for _, want := range []string{
		`href="#/series/${esc(encodeURIComponent(it.series_id))}"`,
		`value="${esc(it.published_year || '')}"`,
		`value="${esc(it.rating || 0)}"`,
	} {
		if !strings.Contains(itemDetail, want) {
			t.Errorf("views/item_detail.js missing safe escaping %q", want)
		}
	}

	locs := read("views/locations.js")
	for _, want := range []string{
		`<td>${esc(l.total_count)}</td>`,
		`<td>${esc(lb.item_count)}</td>`,
		`value="${esc(safeColor(lb.color, '#b45309'))}"`,
	} {
		if !strings.Contains(locs, want) {
			t.Errorf("views/locations.js missing safe escaping %q", want)
		}
	}

	scan := read("views/scan.js")
	for _, want := range []string{
		`tHtml('scan.workspaceBatchCount',`,
		`tHtml('scan.workspaceBookOf',`,
		`const x = clampCoord(c.box_xmin);`,
		`const y = clampCoord(c.box_ymin);`,
		`spine-box ${st}`,
		`is-' + st`,
		`esc(m.published_year)`,
	} {
		if !strings.Contains(scan, want) {
			t.Errorf("views/scan.js missing safe escaping %q", want)
		}
	}

	importJS := read("import_queue.js")
	for _, bad := range []string{"innerHTML", "style="} {
		if strings.Contains(importJS, bad) {
			t.Errorf("import_queue.js must avoid %q to prevent XSS/CSP violations", bad)
		}
	}
	for _, want := range []string{
		"aria-live",
		"bindDialogA11y",
		"openerEl.focus()",
		"MAX_BULK_IMPORT_ROWS = 200",
		"MAX_IMPORT_BYTES = 512 * 1024",
		"queueGeneration",
		"ownerUid",
	} {
		if !strings.Contains(importJS, want) {
			t.Errorf("import_queue.js missing required a11y/safety guard %q", want)
		}
	}
}

func TestWebHardeningWaveInvariants(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	appJS := read("app.js")
	for _, want := range []string{
		`raw.replace(/^[/\\]+/, '')`,
		`if (!trimmed || /[\x00-\x1f\x7f]/.test(trimmed)) return '';`,
		`export function trapDialogTab(e, dialog)`,
		`err.code = 'INVALID_JSON';`,
		`if (res.status === 204)`,
		`if (!region) return;`,
		`Array.isArray(locResp?.locations)`,
		`Array.isArray(lblResp?.labels)`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js missing hardening invariant %q", want)
		}
	}

	authJS := read("auth.js")
	for _, want := range []string{
		`Malformed /api/auth/me response`,
		`Number.isFinite(prevAt) && prevAt > 0 && prevAt <= now + 60000`,
	} {
		if !strings.Contains(authJS, want) {
			t.Errorf("auth.js missing recovery invariant %q", want)
		}
	}

	i18nJS := read("i18n.js")
	for _, want := range []string{
		`if (typeof key !== 'string' || !key) return '';`,
		`if (key && key.endsWith('Html'))`,
	} {
		if !strings.Contains(i18nJS, want) {
			t.Errorf("i18n.js missing safe i18n invariant %q", want)
		}
	}

	byok := read("byok_wizard.js")
	for _, want := range []string{
		`trapDialogTab(e, modal)`,
		`aria-describedby="byok-probe-status"`,
		`input.setAttribute('aria-invalid', 'true')`,
		`if (!probe || typeof probe !== 'object' || !probe.valid)`,
		`#byok-next-btn`,
		`#byok-done-btn`,
	} {
		if !strings.Contains(byok, want) {
			t.Errorf("byok_wizard.js missing hardening invariant %q", want)
		}
	}

	collection := read("views/collection.js")
	for _, want := range []string{
		`function safeCount(v)`,
		`esc(safeCount(loc.total_count))`,
		`esc(safeCount(lb.item_count))`,
		`Array.isArray(data?.items)`,
		`<aside class="sidebar" aria-label=`,
		`<th scope="col">${esc(t('collection.thCover'))}</th>`,
	} {
		if !strings.Contains(collection, want) {
			t.Errorf("views/collection.js missing hardening invariant %q", want)
		}
	}

	itemDetail := read("views/item_detail.js")
	for _, want := range []string{
		`trapDialogTab(e, modal)`,
		`if (!item || typeof item !== 'object' || !item.id)`,
		`Array.isArray(res?.matches)`,
		`quick-isbn-input`,
	} {
		if !strings.Contains(itemDetail, want) {
			t.Errorf("views/item_detail.js missing hardening invariant %q", want)
		}
	}

	locs := read("views/locations.js")
	for _, want := range []string{
		`<th scope="col">${esc(t('locations.thPath'))}</th>`,
		`<th scope="col">${esc(t('locations.thLabel'))}</th>`,
		`if (e.key === 'Escape')`,
		`data-edit-loc="${CSS.escape(restoreId)}"`,
		`data-edit-lbl="${CSS.escape(restoreId)}"`,
	} {
		if !strings.Contains(locs, want) {
			t.Errorf("views/locations.js missing hardening invariant %q", want)
		}
	}

	series := read("views/series.js")
	for _, want := range []string{
		`tHtml('series.summaryHtml',`,
		`Array.isArray(data?.series)`,
		`Array.isArray(sr.owned_volumes)`,
		`Array.isArray(sr.items)`,
		`const coverSrc = coverImgUrl(sr);`,
		`const itemCover = coverImgUrl(it);`,
	} {
		if !strings.Contains(series, want) {
			t.Errorf("views/series.js missing hardening invariant %q", want)
		}
	}

	settings := read("views/settings.js")
	for _, want := range []string{
		`tHtml('settings.vaultFingerprintHtml',`,
		`tHtml('settings.storageBackendHtml',`,
		`msgBox.setAttribute('role', valid ? 'status' : 'alert')`,
		`msgBox.setAttribute('aria-live', valid ? 'polite' : 'assertive')`,
	} {
		if !strings.Contains(settings, want) {
			t.Errorf("views/settings.js missing hardening invariant %q", want)
		}
	}

	scan := read("views/scan.js")
	for _, want := range []string{
		`trapDialogTab(e, missedModal)`,
		`Array.isArray(scansResp?.scans)`,
		`Array.isArray(sess?.candidates)`,
		`e.key === 'ArrowRight' || e.key === 'ArrowLeft'`,
		`if (!first || !first.id)`,
	} {
		if !strings.Contains(scan, want) {
			t.Errorf("views/scan.js missing hardening invariant %q", want)
		}
	}

	voice := read("voice.js")
	for _, want := range []string{
		`statusEl.setAttribute('role', isError ? 'alert' : 'status')`,
		`statusEl.setAttribute('aria-live', isError ? 'assertive' : 'polite')`,
		`const safeRole = l.role === 'user' ? 'user' : 'model'`,
		`Array.isArray(voiceStatus.available_voices)`,
		`if (!msg || typeof msg !== 'object') return;`,
	} {
		if !strings.Contains(voice, want) {
			t.Errorf("voice.js missing hardening invariant %q", want)
		}
	}
}
