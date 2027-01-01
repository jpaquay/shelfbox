package web

import (
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

func TestR44ViewsHardeningStaticInvariants(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	// 1. collection.js: prototype-safe filter chip clearing, status badge allowlist,
	// null/malformed array/object guards, safe rating/counts, abort safety, a11y labels.
	col := read("views/collection.js")
	for _, want := range []string{
		`const CLEARABLE_FILTER_KEYS = new Set([`,
		`if (!CLEARABLE_FILTER_KEYS.has(k)) return;`,
		`const READING_STATUS_CLASSES = new Set([`,
		`function statusBadgeClass(status)`,
		`function safeRating(v)`,
		`function validObjects(arr)`,
		`const pipAriaLabel = labelNames || t('collection.labelsHeading');`,
		`<table class="data-table" aria-label="${esc(t('nav.collection'))}">`,
		`const queued = safeCount(res?.queued);`,
		`String(f.location_id || '') === btn.dataset.loc`,
		`String(f.label_id || '') === btn.dataset.lbl`,
		`new Map(validItems.map((it) => [String(it.id), it]))`,
		`safeCount(st.total_items) - safeCount(st.wishlist_count)`,
		`err?.message || t('app.requestFailed')`,
	} {
		if !strings.Contains(col, want) {
			t.Errorf("views/collection.js missing R44 hardening invariant %q", want)
		}
	}
	if strings.Contains(col, `if (k in f)`) {
		t.Errorf("views/collection.js must not use prototype-walking `k in f` check for data-clear-chip")
	}

	// 2. item_detail.js: modal/body guards, modalClosed lifecycle guard, camera/blob leak guards,
	// status badge allowlist, normalized ratings, validated API responses, safe URL on submit.
	detail := read("views/item_detail.js")
	for _, want := range []string{
		`const READING_STATUS_CLASSES = new Set([`,
		`function statusBadgeClass(status)`,
		`function validObjects(arr)`,
		`function safeRating(v)`,
		`if (!modal || !body) return;`,
		`let modalClosed = false;`,
		`if (!modal.open) modal.showModal();`,
		`CSS.escape(String(openerItemId))`,
		`if (modalClosed || !it || typeof it !== 'object' || !it.id) return;`,
		`if (!updated || typeof updated !== 'object' || !updated.id) throw new Error(t('app.requestFailed'));`,
		`if (!modalClosed && modal.open) renderItemDetail(updated);`,
		`let addModalClosed = false;`,
		`if (addModalClosed || !modal.open) {`,
		`stream.getTracks().forEach((tr) => tr.stop());`,
		`img.alt = t('item.customCoverLabel');`,
		`cover_source_url: pendingCoverBlob ? '' : safeHttpUrl(fd.get('cover_source_url')),`,
		`const d = res && typeof res.detected === 'object' && res.detected ? res.detected : {};`,
		`const dflt = defaults && typeof defaults === 'object' ? defaults : {};`,
		`typeof navigator.mediaDevices.getUserMedia === 'function'`,
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("views/item_detail.js missing R44 hardening invariant %q", want)
		}
	}

	// 3. locations.js: container/array guards, null-safe aria-label, empty-id guards,
	// table aria-labels, and focus restoration after inline edit save.
	locs := read("views/locations.js")
	for _, want := range []string{
		`function validObjects(arr)`,
		`function getDescendantLocationIds(rootId, locations)`,
		`if (!container || signal?.aborted) return;`,
		`const locations = validObjects(state.locations);`,
		`const labels = validObjects(state.labels);`,
		`<table class="data-table" aria-label="${esc(t('locations.heading'))}">`,
		`<table class="data-table" aria-label="${esc(t('locations.labelsHeading'))}">`,
		`(l.path || '')`,
		`(lb.name || '')`,
		`container.querySelector(` + "`" + `[data-edit-loc="${CSS.escape(id)}"]` + "`" + `)?.focus();`,
		`container.querySelector(` + "`" + `[data-edit-lbl="${CSS.escape(id)}"]` + "`" + `)?.focus();`,
		`err?.message || t('app.requestFailed')`,
	} {
		if !strings.Contains(locs, want) {
			t.Errorf("views/locations.js missing R44 hardening invariant %q", want)
		}
	}
}

func TestR44LocalesParityAndSafetyWithNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}
	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import en from './locales/en.js';
import fr from './locales/fr.js';

const enKeys = Object.keys(en);
const frKeys = Object.keys(fr);
const enSet = new Set(enKeys);
const frSet = new Set(frKeys);

// Exact key parity between EN and FR dictionaries.
assert.deepEqual(enKeys.filter((k) => !frSet.has(k)), [], 'keys missing in fr.js');
assert.deepEqual(frKeys.filter((k) => !enSet.has(k)), [], 'keys missing in en.js');
assert.ok(enKeys.length > 0);

// No prototype keys in either dictionary.
for (const bad of ['__proto__', 'constructor', 'prototype', 'toString', 'valueOf', 'hasOwnProperty']) {
  assert.equal(Object.prototype.hasOwnProperty.call(en, bad), false, 'prototype key in en.js: ' + bad);
  assert.equal(Object.prototype.hasOwnProperty.call(fr, bad), false, 'prototype key in fr.js: ' + bad);
}

// Placeholder multiset, tag balance, control chars, and safe link checks.
const countPlaceholders = (s) => {
  const counts = {};
  for (const m of s.matchAll(/\{([a-zA-Z0-9_]+)\}/g)) {
    counts[m[1]] = (counts[m[1]] || 0) + 1;
  }
  return Object.keys(counts).sort().map((k) => [k, counts[k]]);
};
const checkBalance = (s) => {
  const stack = [];
  const voidTags = new Set(['br', 'hr', 'img', 'input']);
  for (const m of s.matchAll(/<(\/)?([a-z][a-z0-9]*)\b[^>]*>/gi)) {
    const tag = m[2].toLowerCase();
    if (voidTags.has(tag)) continue;
    if (!m[1]) stack.push(tag);
    else assert.equal(stack.pop(), tag, 'unbalanced tag in: ' + s);
  }
  assert.equal(stack.length, 0, 'unclosed tag(s) in: ' + s);
};

for (const k of enKeys) {
  const ev = en[k];
  const fv = fr[k];
  assert.equal(typeof ev, 'string', 'non-string en value for ' + k);
  assert.equal(typeof fv, 'string', 'non-string fr value for ' + k);
  assert.ok(ev.trim().length > 0, 'empty en value for ' + k);
  assert.ok(fv.trim().length > 0, 'empty fr value for ' + k);
  assert.equal(/[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/.test(ev), false, 'ctrl char in en ' + k);
  assert.equal(/[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/.test(fv), false, 'ctrl char in fr ' + k);
  assert.deepEqual(countPlaceholders(ev), countPlaceholders(fv), 'placeholder mismatch for ' + k);
  assert.equal(/<script|javascript:|onerror=|onload=/i.test(ev), false, 'unsafe markup in en ' + k);
  assert.equal(/<script|javascript:|onerror=|onload=/i.test(fv), false, 'unsafe markup in fr ' + k);
  if (k.endsWith('Html')) {
    checkBalance(ev);
    checkBalance(fv);
  }
  for (const a of [...ev.matchAll(/<a\b[^>]*>/gi), ...fv.matchAll(/<a\b[^>]*>/gi)]) {
    const hm = a[0].match(/href="([^"]+)"/i);
    if (hm) assert.ok(hm[1].startsWith('https://'), 'non-https href in ' + k);
    if (/target=/i.test(a[0])) {
      assert.ok(/rel="noopener noreferrer"/i.test(a[0]), 'missing rel=noopener noreferrer in ' + k);
    }
  }
}

// No duplicate keys in raw locale sources.
for (const file of ['locales/en.js', 'locales/fr.js']) {
  const src = fs.readFileSync(file, 'utf8');
  const seen = new Set();
  for (const line of src.split('\n')) {
    const m = line.match(/^\s*'([^']+)'\s*:/);
    if (!m) continue;
    assert.equal(seen.has(m[1]), false, 'duplicate key in ' + file + ': ' + m[1]);
    seen.add(m[1]);
  }
}

// Every static t()/tHtml() reference in target views exists in both locales.
for (const file of ['views/collection.js', 'views/item_detail.js', 'views/locations.js']) {
  const src = fs.readFileSync(file, 'utf8');
  for (const m of src.matchAll(/\b(?:t|tHtml)\(\s*'([a-zA-Z0-9_.]+)'/g)) {
    const key = m[1];
    assert.equal(Object.prototype.hasOwnProperty.call(en, key), true, file + ' missing EN key ' + key);
    assert.equal(Object.prototype.hasOwnProperty.call(fr, key), true, file + ' missing FR key ' + key);
  }
}
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node locales parity test failed: %v\n%s", err, out)
	}
}

func TestR44ViewsHelpersBehaviorWithNode(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available in PATH")
	}

	// Syntax check modified ES modules.
	for _, f := range []string{"views/collection.js", "views/item_detail.js", "views/locations.js"} {
		cmd := exec.Command("node", "--check", f)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("node --check %s failed: %v\n%s", f, err, out)
		}
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

// 1. collection.js helpers
const colSrc = fs.readFileSync('views/collection.js', 'utf8');
const colStart = colSrc.indexOf('const CLEARABLE_FILTER_KEYS =');
const colEnd = colSrc.indexOf('let enrichPollTimer =');
assert.ok(colStart > 0 && colEnd > colStart);
const colMod = vm.runInNewContext(
  colSrc.slice(colStart, colEnd) + '\n({ CLEARABLE_FILTER_KEYS, safeCount, safeRating, statusBadgeClass, validObjects })',
  { Set, Number, Math, Array }
);

// Prototype keys and non-filter keys must be rejected.
for (const bad of ['__proto__', 'constructor', 'prototype', 'toString', 'hasOwnProperty', 'sort', 'limit', 'offset', 'viewMode']) {
  assert.equal(colMod.CLEARABLE_FILTER_KEYS.has(bad), false, 'unexpected clearable key: ' + bad);
}
for (const good of ['q', 'item_type', 'location_id', 'label_id', 'series_id', 'reading_status', 'cover_status', 'loaned']) {
  assert.equal(colMod.CLEARABLE_FILTER_KEYS.has(good), true, 'missing clearable key: ' + good);
}

// safeCount handles malformed inputs.
assert.equal(colMod.safeCount(-5), 0);
assert.equal(colMod.safeCount(NaN), 0);
assert.equal(colMod.safeCount(Infinity), 0);
assert.equal(colMod.safeCount('abc'), 0);
assert.equal(colMod.safeCount(null), 0);
assert.equal(colMod.safeCount(12.9), 12);

// safeRating clamps and rounds to integer 0..5.
assert.equal(colMod.safeRating(-2), 0);
assert.equal(colMod.safeRating(99), 5);
assert.equal(colMod.safeRating(NaN), 0);
assert.equal(colMod.safeRating('3.6'), 4);
assert.equal(colMod.safeRating(null), 0);

// statusBadgeClass prevents CSS class token injection.
assert.equal(colMod.statusBadgeClass('read'), 'badge-read');
assert.equal(colMod.statusBadgeClass('wishlist'), 'badge-wishlist');
assert.equal(colMod.statusBadgeClass('read badge-loaned'), '');
assert.equal(colMod.statusBadgeClass('constructor'), '');
assert.equal(colMod.statusBadgeClass(null), '');

// validObjects drops null/undefined/primitives.
assert.deepEqual(Array.from(colMod.validObjects(null)), []);
assert.deepEqual(Array.from(colMod.validObjects('bad')), []);
assert.deepEqual(Array.from(colMod.validObjects([null, undefined, 42, 'x', { id: 'item-1' }]).map((x) => x.id)), ['item-1']);

// 2. item_detail.js helpers
const detSrc = fs.readFileSync('views/item_detail.js', 'utf8');
const detStart = detSrc.indexOf('const READING_STATUS_CLASSES =');
const detEnd = detSrc.indexOf('export async function openItemModal(');
assert.ok(detStart > 0 && detEnd > detStart);
const detMod = vm.runInNewContext(
  detSrc.slice(detStart, detEnd) + '\n({ statusBadgeClass, validObjects, safeRating })',
  { Set, Number, Math, Array }
);
assert.equal(detMod.statusBadgeClass('reading'), 'badge-reading');
assert.equal(detMod.statusBadgeClass('x" onclick="alert(1)'), '');
assert.equal(detMod.safeRating('4.4'), 4);
assert.equal(detMod.safeRating(Infinity), 0);
assert.deepEqual(Array.from(detMod.validObjects([null, { id: 'item-2' }]).map((x) => x.id)), ['item-2']);

// 3. locations.js helpers (descendant calculation resists malformed entries & cycles)
const locSrc = fs.readFileSync('views/locations.js', 'utf8');
const locStart = locSrc.indexOf('function validObjects(');
const locEnd = locSrc.indexOf('export async function renderLocations(');
assert.ok(locStart > 0 && locEnd > locStart);
const locMod = vm.runInNewContext(
  locSrc.slice(locStart, locEnd) + '\n({ validObjects, getDescendantLocationIds })',
  { Set, Array }
);
const locs = locMod.validObjects([
  null,
  { id: 'loc-a', parent_id: 'loc-c' },
  { id: 'loc-b', parent_id: 'loc-a' },
  { id: 'loc-c', parent_id: 'loc-b' },
  { id: 'loc-d', parent_id: '' },
]);
const blocked = locMod.getDescendantLocationIds('loc-a', locs);
assert.equal(blocked.has('loc-a'), true);
assert.equal(blocked.has('loc-b'), true);
assert.equal(blocked.has('loc-c'), true);
assert.equal(blocked.has('loc-d'), false);
`
	cmd := exec.Command("node", "--input-type=module", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node views helpers test failed: %v\n%s", err, out)
	}
}
