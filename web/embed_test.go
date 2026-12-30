package web

import (
	"encoding/json"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var relAssetRe = regexp.MustCompile(`(?:from\s+['"]|src=['"]|href=['"])(\./[^'"?#]+?\.(?:js|css|svg|webmanifest))['"]`)

func TestEmbeddedWebAssetsComplete(t *testing.T) {
	required := []string{
		"index.html",
		"styles.css",
		"favicon.svg",
		"manifest.webmanifest",
		"sw.js",
		"app.js",
		"auth.js",
		"byok_wizard.js",
		"import_queue.js",
		"voice.js",
		"voice-worklet.js",
		"i18n.js",
		"locales/en.js",
		"locales/fr.js",
		"views/collection.js",
		"views/item_detail.js",
		"views/locations.js",
		"views/scan.js",
		"views/series.js",
		"views/settings.js",
	}
	for _, name := range required {
		if _, err := fs.Stat(Assets, name); err != nil {
			t.Fatalf("required asset %q missing from web.Assets: %v", name, err)
		}
	}

	// Verify every local ./ relative script/module import inside embedded assets exists in web.Assets.
	err := fs.WalkDir(Assets, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, rErr := fs.ReadFile(Assets, p)
		if rErr != nil {
			return rErr
		}
		dir := path.Dir(p)
		for _, m := range relAssetRe.FindAllStringSubmatch(string(data), -1) {
			target := path.Clean(path.Join(dir, m[1]))
			if _, sErr := fs.Stat(Assets, target); sErr != nil {
				t.Errorf("%s references %q (resolved %q) which is missing from web.Assets: %v", p, m[1], target, sErr)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk web.Assets: %v", err)
	}
}

var (
	localeEntryRe     = regexp.MustCompile(`(?m)^\s*'([a-zA-Z0-9_.]+)'\s*:\s*'((?:\\'|[^'])*)'\s*,?\s*$`)
	placeholderRe     = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)
	htmlI18nAttrRe    = regexp.MustCompile(`data-i18n(?:-(?:html|placeholder|title|aria-label|voice-prompt))?="([^"]+)"`)
	jsTranslateCallRe = regexp.MustCompile(`\b(?:t|tHtml)\(\s*['"]([a-zA-Z0-9_.]+)['"]`)
)

func parseLocaleFile(t *testing.T, assetPath string) map[string]string {
	t.Helper()
	data, err := fs.ReadFile(Assets, assetPath)
	if err != nil {
		t.Fatalf("read %s: %v", assetPath, err)
	}
	out := make(map[string]string)
	for _, m := range localeEntryRe.FindAllStringSubmatch(string(data), -1) {
		k := m[1]
		v := strings.ReplaceAll(m[2], `\'`, `'`)
		if _, exists := out[k]; exists {
			t.Errorf("%s: duplicate key %q", assetPath, k)
		}
		out[k] = v
	}
	if len(out) == 0 {
		t.Fatalf("%s: parsed 0 translation keys", assetPath)
	}
	return out
}

func extractPlaceholders(s string) string {
	matches := placeholderRe.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(matches))
	var names []string
	for _, m := range matches {
		if _, ok := seen[m[1]]; !ok {
			seen[m[1]] = struct{}{}
			names = append(names, m[1])
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func TestWebI18nCatalogsComplete(t *testing.T) {
	en := parseLocaleFile(t, "locales/en.js")
	fr := parseLocaleFile(t, "locales/fr.js")

	for k, enVal := range en {
		frVal, ok := fr[k]
		if !ok {
			t.Errorf("locales/fr.js missing key %q present in locales/en.js", k)
			continue
		}
		if strings.TrimSpace(enVal) == "" {
			t.Errorf("locales/en.js key %q has empty value", k)
		}
		if strings.TrimSpace(frVal) == "" {
			t.Errorf("locales/fr.js key %q has empty value", k)
		}
		if pEn, pFr := extractPlaceholders(enVal), extractPlaceholders(frVal); pEn != pFr {
			t.Errorf("placeholder mismatch for key %q: en=[%s], fr=[%s]", k, pEn, pFr)
		}
	}
	for k := range fr {
		if _, ok := en[k]; !ok {
			t.Errorf("locales/fr.js has extra key %q missing from locales/en.js", k)
		}
	}

	// Verify all static HTML data-i18n* keys exist in both catalogs.
	htmlBytes, err := fs.ReadFile(Assets, "index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	for _, m := range htmlI18nAttrRe.FindAllStringSubmatch(string(htmlBytes), -1) {
		key := m[1]
		if _, ok := en[key]; !ok {
			t.Errorf("index.html references missing en key %q", key)
		}
		if _, ok := fr[key]; !ok {
			t.Errorf("index.html references missing fr key %q", key)
		}
	}

	// Verify all literal t('...') calls in JS assets exist in both catalogs.
	err = fs.WalkDir(Assets, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(p, ".js") || strings.HasPrefix(p, "locales/") {
			return walkErr
		}
		data, rErr := fs.ReadFile(Assets, p)
		if rErr != nil {
			return rErr
		}
		for _, m := range jsTranslateCallRe.FindAllStringSubmatch(string(data), -1) {
			key := m[1]
			if _, ok := en[key]; !ok {
				t.Errorf("%s calls t(%q) which is missing from locales/en.js", p, key)
			}
			if _, ok := fr[key]; !ok {
				t.Errorf("%s calls t(%q) which is missing from locales/fr.js", p, key)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk JS assets: %v", err)
	}
}

func TestPWAManifestAndServiceWorker(t *testing.T) {
	manifestBytes, err := fs.ReadFile(Assets, "manifest.webmanifest")
	if err != nil {
		t.Fatalf("read manifest.webmanifest: %v", err)
	}
	var manifest struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		StartURL  string `json:"start_url"`
		Display   string `json:"display"`
		Icons     []struct {
			Src string `json:"src"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("invalid manifest.webmanifest JSON: %v", err)
	}
	if manifest.Name == "" || manifest.ShortName == "" || manifest.StartURL == "" || manifest.Display == "" {
		t.Fatalf("manifest missing required PWA fields: %+v", manifest)
	}
	if len(manifest.Icons) == 0 {
		t.Fatalf("manifest must declare at least one icon")
	}
	for _, ic := range manifest.Icons {
		target := path.Clean(strings.TrimPrefix(ic.Src, "./"))
		if _, err := fs.Stat(Assets, target); err != nil {
			t.Errorf("manifest icon %q missing from web.Assets: %v", ic.Src, err)
		}
	}

	swBytes, err := fs.ReadFile(Assets, "sw.js")
	if err != nil {
		t.Fatalf("read sw.js: %v", err)
	}
	sw := string(swBytes)
	if !strings.Contains(sw, "request.method !== 'GET'") {
		t.Errorf("sw.js must ignore non-GET requests for read-only offline mode")
	}
	if !strings.Contains(sw, "CLEAR_USER_CACHE") {
		t.Errorf("sw.js must handle CLEAR_USER_CACHE on sign-out")
	}
	if !strings.Contains(sw, "cache: 'reload'") {
		t.Errorf("sw.js must bypass HTTP cache (cache: 'reload') when installing shell assets")
	}
	if !strings.Contains(sw, "dataCacheGeneration") {
		t.Errorf("sw.js must guard async cache writes against CLEAR_USER_CACHE race")
	}
	for _, sensitive := range []string{"/api/auth", "/api/settings", "/api/export", "/api/backup"} {
		if strings.Contains(sw, sensitive) {
			t.Errorf("sw.js must not reference sensitive endpoint %q in cache allowlist", sensitive)
		}
	}
}

func TestFrontendUXAndA11yInvariants(t *testing.T) {
	readAsset := func(p string) string {
		t.Helper()
		b, err := fs.ReadFile(Assets, p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	itemDetail := readAsset("views/item_detail.js")
	if !strings.Contains(itemDetail, "coverImgUrl(it)") {
		t.Errorf("views/item_detail.js must use coverImgUrl(it) for ETag caching")
	}
	if strings.Contains(itemDetail, "Date.now()") {
		t.Errorf("views/item_detail.js must not cache-bust cover URLs with Date.now()")
	}
	if !strings.Contains(itemDetail, "handleAIError") {
		t.Errorf("views/item_detail.js must wire handleAIError on /api/quick-identify")
	}

	byok := readAsset("byok_wizard.js")
	if !strings.Contains(byok, "/^AIza[A-Za-z0-9_-]{26,60}$/") {
		t.Errorf("byok_wizard.js API key regex must align with server vault (^AIza[A-Za-z0-9_-]{26,60}$)")
	}

	scan := readAsset("views/scan.js")
	if strings.Contains(scan, "prompt(") {
		t.Errorf("views/scan.js must not use window.prompt()")
	}
	if strings.Count(scan, "model.includes('helium')") != 1 {
		t.Errorf("views/scan.js must have exactly one helium branch in formatModelShort, got %d", strings.Count(scan, "model.includes('helium')"))
	}
	if strings.Contains(scan, "selectedCoverUrl") {
		t.Errorf("views/scan.js should not contain dead selectedCoverUrl variable")
	}
	if !strings.Contains(scan, "import { api, applyDynamicVisuals, esc, url,") {
		t.Errorf("views/scan.js must import url from ../app.js")
	}
	if !strings.Contains(scan, `role="button"`) || !strings.Contains(scan, "missed-spine-modal") {
		t.Errorf("views/scan.js must include SVG role=button and inline missed-spine modal")
	}

	locs := readAsset("views/locations.js")
	if !strings.Contains(locs, "method: 'PUT'") || !strings.Contains(locs, "data-edit-loc") || !strings.Contains(locs, "data-edit-lbl") {
		t.Errorf("views/locations.js must support inline editing for locations and labels via PUT")
	}

	series := readAsset("views/series.js")
	if !strings.Contains(series, "volMoreLabel") || !strings.Contains(series, "MAX_VOLUME_PILLS") {
		t.Errorf("views/series.js must show a truncation indicator when volume pills exceed 80")
	}

	appJS := readAsset("app.js")
	if !strings.Contains(appJS, "new AbortController()") || !strings.Contains(appJS, "confirmDialog") || !strings.Contains(appJS, "safeColor") {
		t.Errorf("app.js must provide AbortController route cancellation, confirmDialog, and safeColor")
	}

	authJS := readAsset("auth.js")
	if !strings.Contains(authJS, "firebasejs/13.5.1/firebase-app.js") || !strings.Contains(authJS, "firebasejs/13.5.1/firebase-auth.js") {
		t.Errorf("auth.js must import Firebase JS SDK 13.5.1 (referrerPolicy fix for HTTP referrer-restricted API keys)")
	}
	if strings.Contains(authJS, "firebasejs/11.10.0/") {
		t.Errorf("auth.js must not import Firebase JS SDK 11.10.0")
	}

	styles := readAsset("styles.css")
	if !strings.Contains(styles, "@media (forced-colors: active)") {
		t.Errorf("styles.css must include @media (forced-colors: active) accessibility rules")
	}
	if strings.Contains(styles, "var(--muted)") {
		t.Errorf("styles.css must not reference undefined var(--muted) (use var(--text-muted))")
	}

	voiceJS := readAsset("voice.js")
	if !strings.Contains(voiceJS, "getAuthState()") || !strings.Contains(voiceJS, "!auth.authenticated") {
		t.Errorf("voice.js refreshVoiceStatus() must guard against unauthenticated requests in firebase mode")
	}
	initIdx := strings.Index(voiceJS, "export function initVoice(")
	if initIdx >= 0 && strings.Contains(voiceJS[initIdx:], "refreshVoiceStatus()") {
		t.Errorf("voice.js initVoice() must not call refreshVoiceStatus() before initAuth() completes")
	}

	// Sample shelf consistency: 14 sample items (13 owned + 1 wishlist) across demo_data.js, index.html, en.js, and fr.js.
	demoJS := readAsset("demo_data.js")
	itemsStart := strings.Index(demoJS, "const DEMO_ITEMS = [")
	itemsEnd := strings.Index(demoJS, "function escapeXml")
	if itemsStart < 0 || itemsEnd <= itemsStart {
		t.Fatalf("demo_data.js missing DEMO_ITEMS section")
	}
	demoItemsSection := demoJS[itemsStart:itemsEnd]
	demoItemIDRe := regexp.MustCompile(`(?m)^\s*id:\s*'demo-`)
	if got := len(demoItemIDRe.FindAllString(demoItemsSection, -1)); got != 14 {
		t.Errorf("demo_data.js DEMO_ITEMS count = %d, want 14", got)
	}
	if got := strings.Count(demoItemsSection, "reading_status: 'wishlist'"); got != 1 {
		t.Errorf("demo_data.js wishlist item count = %d, want 1", got)
	}
	en := parseLocaleFile(t, "locales/en.js")
	fr := parseLocaleFile(t, "locales/fr.js")
	if !strings.Contains(en["demo.bannerHtml"], "14 sample items: 13 owned + 1 wishlist") ||
		!strings.Contains(en["privacy.p1Html"], "14 sample items: 13 owned + 1 wishlist") {
		t.Errorf("locales/en.js sample shelf counts must state 14 sample items: 13 owned + 1 wishlist")
	}
	if !strings.Contains(fr["demo.bannerHtml"], "14 ouvrages d’exemple : 13 possédés + 1 liste d’envies") ||
		!strings.Contains(fr["privacy.p1Html"], "14 ouvrages d’exemple : 13 possédés + 1 liste d’envies") {
		t.Errorf("locales/fr.js sample shelf counts must state 14 ouvrages d’exemple : 13 possédés + 1 liste d’envies")
	}
	html := readAsset("index.html")
	if !strings.Contains(html, "14 sample items: 13 owned + 1 wishlist") {
		t.Errorf("index.html privacy fallback must state 14 sample items: 13 owned + 1 wishlist")
	}
	if strings.Contains(html, `<h1 class="brand-title">`) {
		t.Errorf("index.html header brand-title must not be <h1>")
	}
	if !strings.Contains(html, `id="voice-text-input"`) || !strings.Contains(html, `data-i18n-aria-label="voice.inputAria"`) {
		t.Errorf("index.html #voice-text-input must declare an accessible label")
	}

	// Verify Phase 2 CSP & security hardening invariants across all embedded web assets.
	if err := fs.WalkDir(Assets, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		if strings.HasSuffix(p, ".go") {
			return nil
		}
		b, rErr := fs.ReadFile(Assets, p)
		if rErr != nil {
			return rErr
		}
		content := string(b)
		if strings.Contains(content, "style=") {
			t.Errorf("%s must not contain inline style= attributes (required for style-src-attr 'none')", p)
		}
		if strings.Contains(content, "cssText") {
			t.Errorf("%s must not assign style.cssText (required for style-src-attr 'none')", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("walk web.Assets for CSP invariants: %v", err)
	}

	if !strings.Contains(appJS, "__shelfboxBooted") || !strings.Contains(appJS, "SAFE_HASH_ROUTE_RE") {
		t.Errorf("app.js must guard against duplicate boot and validate voice navigation hashes")
	}
	if !strings.Contains(appJS, "isDemoMode() && /^data:image") {
		t.Errorf("app.js must restrict data:image/svg+xml URLs strictly to demo mode")
	}
	i18nJS := readAsset("i18n.js")
	if !strings.Contains(i18nJS, "localeBound") {
		t.Errorf("i18n.js must guard #btn-locale-toggle against duplicate listener registration")
	}
	swJS := readAsset("sw.js")
	if !strings.Contains(swJS, "'shelfbox-shell-v10'") || !strings.Contains(swJS, "'./voice-worklet.js'") {
		t.Errorf("sw.js must bump SHELL_CACHE to v10 and precache ./voice-worklet.js")
	}
	if strings.Contains(swJS, "'./import_queue.js'") {
		t.Errorf("sw.js must not eagerly precache lazy ./import_queue.js in SHELL_ASSETS")
	}
	if !strings.Contains(swJS, "shellCache.match(request, { ignoreSearch: true })") {
		t.Errorf("sw.js must fall back with ignoreSearch: true strictly on SHELL_CACHE")
	}
	if dataIdx := strings.Index(swJS, "DATA_CACHE"); dataIdx >= 0 {
		shellIdx := strings.Index(swJS, "const shellCache = await caches.open(SHELL_CACHE);")
		if shellIdx > dataIdx && strings.Contains(swJS[dataIdx:shellIdx], "ignoreSearch") {
			t.Errorf("sw.js must NEVER use ignoreSearch on DATA_CACHE responses")
		}
	}
	if !strings.Contains(styles, "background: var(--accent-solid);") || !strings.Contains(styles, "--danger: #b91c1c;") {
		t.Errorf("styles.css must preserve WCAG 1.4.3 fixes (--accent-solid skip-link and #b91c1c light --danger)")
	}
	if strings.Contains(voiceJS, "new Blob([workletCode]") {
		t.Errorf("voice.js must load ./voice-worklet.js instead of inline Blob URL")
	}
	ndJS := readAsset("nd-analytics.js")
	if !strings.Contains(ndJS, "stripQuery: true") {
		t.Errorf("nd-analytics.js must set stripQuery: true")
	}
}

func readWebAsset(t *testing.T, p string) string {
	t.Helper()
	b, err := fs.ReadFile(Assets, p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func TestSampleDataReconciliationInvariants(t *testing.T) {
	demoJS := readWebAsset(t, "demo_data.js")
	itemsStart := strings.Index(demoJS, "const DEMO_ITEMS = [")
	itemsEnd := strings.Index(demoJS, "function escapeXml")
	if itemsStart < 0 || itemsEnd <= itemsStart {
		t.Fatalf("demo_data.js missing DEMO_ITEMS array definition")
	}
	demoSection := demoJS[itemsStart:itemsEnd]

	// 1. Reconcile total items: exactly 14 items
	demoIDRe := regexp.MustCompile(`(?m)^\s*id:\s*'([^']+)'`)
	ids := demoIDRe.FindAllStringSubmatch(demoSection, -1)
	if len(ids) != 14 {
		t.Fatalf("expected 14 sample items, found %d", len(ids))
	}

	// Verify all demo item IDs are unique and start with 'demo-'
	seenIDs := make(map[string]bool)
	for _, m := range ids {
		id := m[1]
		if !strings.HasPrefix(id, "demo-") {
			t.Errorf("demo item id %q must start with 'demo-'", id)
		}
		if seenIDs[id] {
			t.Errorf("duplicate demo item id %q", id)
		}
		seenIDs[id] = true
	}

	// 2. Reconcile reading statuses: exactly 13 owned + 1 wishlist
	statusRe := regexp.MustCompile(`(?m)^\s*reading_status:\s*'([^']+)'`)
	statuses := statusRe.FindAllStringSubmatch(demoSection, -1)
	wishlistCount := 0
	ownedCount := 0
	for _, m := range statuses {
		st := m[1]
		if st == "wishlist" {
			wishlistCount++
		} else {
			ownedCount++
		}
	}
	if wishlistCount != 1 {
		t.Errorf("wishlist items = %d, want 1", wishlistCount)
	}
	if ownedCount != 13 {
		t.Errorf("owned items = %d, want 13", ownedCount)
	}
	if ownedCount+wishlistCount != 14 {
		t.Errorf("total owned (%d) + wishlist (%d) != 14", ownedCount, wishlistCount)
	}

	// 3. Verify reconciliation string parity across catalogs
	en := parseLocaleFile(t, "locales/en.js")
	fr := parseLocaleFile(t, "locales/fr.js")
	const enExpected = "14 sample items: 13 owned + 1 wishlist"
	const frExpected = "14 ouvrages d’exemple : 13 possédés + 1 liste d’envies"

	for _, key := range []string{"demo.bannerHtml", "privacy.p1Html"} {
		if !strings.Contains(en[key], enExpected) {
			t.Errorf("locales/en.js %s must contain %q", key, enExpected)
		}
		if !strings.Contains(fr[key], frExpected) {
			t.Errorf("locales/fr.js %s must contain %q", key, frExpected)
		}
	}
}
