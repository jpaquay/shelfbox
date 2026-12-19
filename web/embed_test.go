package web

import (
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var relAssetRe = regexp.MustCompile(`(?:from\s+['"]|src=['"]|href=['"])(\./[^'"?#]+?\.(?:js|css|svg))['"]`)

func TestEmbeddedWebAssetsComplete(t *testing.T) {
	required := []string{
		"index.html",
		"styles.css",
		"favicon.svg",
		"app.js",
		"auth.js",
		"byok_wizard.js",
		"voice.js",
		"i18n.js",
		"locales/en.js",
		"locales/fr.js",
		"views/collection.js",
		"views/scan.js",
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
	jsTranslateCallRe = regexp.MustCompile(`\bt\(\s*['"]([a-zA-Z0-9_.]+)['"]`)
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
