package web

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestEmbedHardenR50_NoGoSourcesOrDotfilesLeaked(t *testing.T) {
	err := fs.WalkDir(Assets, ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == "." {
			return nil
		}
		base := filepath.Base(p)
		if strings.HasPrefix(base, ".") {
			t.Errorf("embedded asset must not include dotfile: %s", p)
		}
		if strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.js") {
			t.Errorf("embedded asset must not include source/test file: %s", p)
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				t.Errorf("stat embedded file %s: %v", p, err)
			} else if info.Size() == 0 {
				t.Errorf("embedded file must not be empty: %s", p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk web.Assets: %v", err)
	}
}

func TestEmbedHardenR50_DiskWebAssetsParity(t *testing.T) {
	checkDir := func(dir string, prefix string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if strings.HasSuffix(name, ".go") {
				continue
			}
			assetPath := prefix + name
			if _, err := fs.Stat(Assets, assetPath); err != nil {
				t.Errorf("disk asset %s is missing from web.Assets: %v", assetPath, err)
			}
		}
	}

	checkDir(".", "")
	checkDir("views", "views/")
	checkDir("locales", "locales/")
}

func TestEmbedHardenR50_ConcurrentReadsRace(t *testing.T) {
	paths := []string{
		"index.html",
		"styles.css",
		"app.js",
		"sw.js",
		"manifest.webmanifest",
		"favicon.svg",
		"locales/en.js",
		"locales/fr.js",
		"views/collection.js",
	}

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for iter := 0; iter < 10; iter++ {
				for _, p := range paths {
					b, err := fs.ReadFile(Assets, p)
					if err != nil || len(b) == 0 {
						t.Errorf("ReadFile(%s): len=%d err=%v", p, len(b), err)
					}
				}
				if _, err := fs.ReadFile(Assets, "embed.go"); err == nil {
					t.Errorf("embed.go must not be readable from web.Assets")
				}
				if _, err := fs.ReadFile(Assets, "../go.mod"); err == nil {
					t.Errorf("parent traversal must fail on web.Assets")
				}
			}
		}()
	}
	wg.Wait()
}
