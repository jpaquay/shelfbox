package web

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os/exec"
	"path"
	"strings"
	"testing"
)

func TestEmbedAndManifestParityR43(t *testing.T) {
	// Ensure critical classic scripts, demo data, and worklet are embedded and no .go source leaks into Assets.
	for _, want := range []string{"init.js", "demo_data.js", "nd-analytics.js", "manifest.webmanifest", "favicon.svg", "sw.js", "voice-worklet.js"} {
		if _, err := fs.Stat(Assets, want); err != nil {
			t.Fatalf("expected embedded asset %q missing: %v", want, err)
		}
	}
	if err := fs.WalkDir(Assets, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".go") {
			t.Errorf("web.Assets must not embed Go source file %q", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk web.Assets: %v", err)
	}

	manifestBytes, err := fs.ReadFile(Assets, "manifest.webmanifest")
	if err != nil {
		t.Fatalf("read manifest.webmanifest: %v", err)
	}
	var manifest struct {
		Name            string `json:"name"`
		ShortName       string `json:"short_name"`
		StartURL        string `json:"start_url"`
		Scope           string `json:"scope"`
		Display         string `json:"display"`
		BackgroundColor string `json:"background_color"`
		ThemeColor      string `json:"theme_color"`
		Icons           []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("unmarshal manifest.webmanifest: %v", err)
	}
	if manifest.StartURL != "./" || manifest.Scope != "./" {
		t.Fatalf("manifest start_url/scope must stay relative './', got start=%q scope=%q", manifest.StartURL, manifest.Scope)
	}
	if manifest.BackgroundColor != "#f7f6f2" || manifest.ThemeColor != "#f7f6f2" {
		t.Fatalf("manifest light colors mismatch: bg=%q theme=%q", manifest.BackgroundColor, manifest.ThemeColor)
	}
	for _, ic := range manifest.Icons {
		if !strings.HasPrefix(ic.Src, "./") {
			t.Errorf("manifest icon src %q must be relative './'", ic.Src)
		}
		target := path.Clean(strings.TrimPrefix(ic.Src, "./"))
		if _, err := fs.Stat(Assets, target); err != nil {
			t.Errorf("manifest icon target %q missing from web.Assets: %v", target, err)
		}
	}

	htmlBytes, err := fs.ReadFile(Assets, "index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	if !strings.Contains(string(htmlBytes), `meta name="theme-color" content="`+manifest.ThemeColor+`"`) {
		t.Errorf("index.html meta[name=theme-color] must match manifest theme_color %q", manifest.ThemeColor)
	}
	initBytes, err := fs.ReadFile(Assets, "init.js")
	if err != nil {
		t.Fatalf("read init.js: %v", err)
	}
	if !strings.Contains(string(initBytes), manifest.ThemeColor) || !strings.Contains(string(initBytes), "#0f1115") {
		t.Errorf("init.js must sync meta[name=theme-color] with light (%s) and dark (#0f1115) colors", manifest.ThemeColor)
	}
}

func TestInitJSRuntimeBehaviorR43(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const src = fs.readFileSync('init.js', 'utf8');

function runInit({ storage = {}, throwStorage = false, prefersDark = false, throwMatchMedia = false, languages = ['en-US'], language = 'en-US' } = {}) {
  const attrs = new Map();
  const docEl = {
    lang: 'en',
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.get(k); },
  };
  const metaCS = { content: 'light dark', setAttribute(k, v) { if (k === 'content') this.content = String(v); } };
  const metaTC = { content: '#f7f6f2', setAttribute(k, v) { if (k === 'content') this.content = String(v); } };
  const localStorage = {
    getItem(k) {
      if (throwStorage) throw new Error('SecurityError');
      return Object.prototype.hasOwnProperty.call(storage, k) ? storage[k] : null;
    },
  };
  const ctx = {
    localStorage,
    document: {
      documentElement: docEl,
      querySelector(sel) {
        if (sel === 'meta[name="color-scheme"]') return metaCS;
        if (sel === 'meta[name="theme-color"]') return metaTC;
        return null;
      },
    },
    window: {
      matchMedia() {
        if (throwMatchMedia) throw new Error('matchMedia unavailable');
        return { matches: prefersDark };
      },
    },
    navigator: { languages, language },
  };
  vm.runInNewContext(src, ctx, { filename: 'init.js' });
  return { docEl, metaCS, metaTC };
}

// 1. Explicit dark preference syncs data-theme, color-scheme, and theme-color.
{
  const r = runInit({ storage: { 'shelfbox-theme': 'dark', 'shelfbox-locale': ' fr-FR ' }, prefersDark: false });
  assert.equal(r.docEl.getAttribute('data-theme'), 'dark');
  assert.equal(r.metaCS.content, 'dark');
  assert.equal(r.metaTC.content, '#0f1115');
  assert.equal(r.docEl.lang, 'fr');
}

// 2. Explicit light preference overrides dark OS preference.
{
  const r = runInit({ storage: { 'shelfbox-theme': 'light' }, prefersDark: true });
  assert.equal(r.docEl.getAttribute('data-theme'), 'light');
  assert.equal(r.metaCS.content, 'light');
  assert.equal(r.metaTC.content, '#f7f6f2');
}

// 3. No explicit theme uses OS dark preference and keeps color-scheme 'light dark'.
{
  const r = runInit({ prefersDark: true });
  assert.equal(r.docEl.getAttribute('data-theme'), 'dark');
  assert.equal(r.metaCS.content, 'light dark');
  assert.equal(r.metaTC.content, '#0f1115');
}

// 4. Throwing localStorage still applies prefers-color-scheme and navigator.languages fallbacks.
{
  const r = runInit({ throwStorage: true, prefersDark: true, languages: ['de-DE', 'fr-BE'] });
  assert.equal(r.docEl.getAttribute('data-theme'), 'dark');
  assert.equal(r.metaCS.content, 'light dark');
  assert.equal(r.metaTC.content, '#0f1115');
  assert.equal(r.docEl.lang, 'fr');
}

// 5. Throwing matchMedia does not crash and falls back safely to light mode.
{
  const r = runInit({ throwMatchMedia: true, languages: ['es-ES'] });
  assert.equal(r.docEl.getAttribute('data-theme'), 'light');
  assert.equal(r.metaTC.content, '#f7f6f2');
  assert.equal(r.docEl.lang, 'en');
}
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("init.js behavior test failed: %v\n%s", err, out.String())
	}
}

func TestDemoDataRuntimeBehaviorR43(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH")
	}

	script := `
import assert from 'node:assert/strict';
import { handleDemoApi } from './demo_data.js';

// 1. /api/series/:id returns flat Series shape matching db.Series and views/series.js.
{
  const detail = await handleDemoApi('/api/series/ser-lanfeust');
  assert.equal(detail.id, 'ser-lanfeust');
  assert.equal(detail.name, 'Lanfeust de Troy');
  assert.equal(detail.owned_count, 3);
  assert.deepEqual(detail.missing_volumes, [5, 6, 7, 8]);
  assert.equal(Array.isArray(detail.items), true);
  assert.equal(detail.items.length, 4);
  assert.deepEqual(detail.items.map((i) => i.volume_number), [1, 2, 3, 4]);
  assert.equal('series' in detail, false, 'series detail must be flat, not nested under .series');
}

// 2. Malformed percent-encoding rejects cleanly with status 400 (no uncaught URIError).
for (const badPath of ['/api/items/%E0%A4%A', '/api/series/%ZZ', '/api/scans/%E0%A4%A']) {
  await assert.rejects(
    () => handleDemoApi(badPath),
    (err) => err && err.status === 400,
    'expected 400 error for ' + badPath,
  );
}

// 3. Cross-origin / protocol-relative path rejected with 400; null opts treated as GET.
await assert.rejects(
  () => handleDemoApi('//evil.example/api/items'),
  (err) => err && err.status === 400,
);
const statsNullOpts = await handleDemoApi('/api/stats', null);
assert.equal(statsNullOpts.total_items, 14);
assert.equal(statsNullOpts.books_count, 4);
assert.equal(statsNullOpts.comics_count, 9);
assert.equal(statsNullOpts.wishlist_count, 1);
assert.equal(statsNullOpts.loaned_count, 1);

// 4. Non-GET mutation rejected with 403 DEMO_READ_ONLY.
await assert.rejects(
  () => handleDemoApi('/api/items', { method: 'POST' }),
  (err) => err && err.status === 403 && err.code === 'DEMO_READ_ONLY',
);

// 5. limit/offset NaN, negative, and oversized values handled safely.
{
  const nanPage = await handleDemoApi('/api/items?limit=abc&offset=xyz');
  assert.equal(nanPage.limit, 120);
  assert.equal(nanPage.offset, 0);
  assert.equal(nanPage.items.length, 14);

  const negPage = await handleDemoApi('/api/items?limit=-5&offset=-3');
  assert.equal(negPage.limit, 120);
  assert.equal(negPage.offset, 0);
  assert.equal(negPage.items.length, 14);

  const hugePage = await handleDemoApi('/api/items?limit=999999');
  assert.equal(hugePage.limit, 500);
}

// 6. Hierarchical location_id filtering matches declared total_count (Living Room includes BD Wall).
{
  const locs = (await handleDemoApi('/api/locations')).locations;
  const allItems = (await handleDemoApi('/api/items')).items;
  for (const loc of locs) {
    const filtered = await handleDemoApi('/api/items?location_id=' + encodeURIComponent(loc.id));
    assert.equal(filtered.total, loc.total_count, 'location ' + loc.id + ' filtered total must match total_count');
  }
  const labels = (await handleDemoApi('/api/labels')).labels;
  for (const lbl of labels) {
    const actual = allItems.filter((it) => (it.labels || []).some((l) => l.id === lbl.id)).length;
    assert.equal(actual, lbl.item_count, 'label ' + lbl.id + ' item_count must match DEMO_ITEMS');
  }
}

// 7. Dummy key sanity: settings never expose real key.
{
  const settings = await handleDemoApi('/api/settings');
  assert.equal(settings.has_api_key, false);
  assert.equal(settings.storage_backend, 'sample-demo');
}
`
	cmd := exec.Command(nodeBin, "--input-type=module", "-e", script)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("demo_data.js behavior test failed: %v\n%s", err, out.String())
	}
}
