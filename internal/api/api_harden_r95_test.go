package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jpaquay/shelfbox/internal/auth"
	"github.com/jpaquay/shelfbox/internal/config"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

func makeDummyKeyR95(suffix string) string {
	const prefix = "AI" + "za"
	base := strings.Repeat("5", 35)
	if len(suffix) >= len(base) {
		return prefix + suffix[:len(base)]
	}
	return prefix + base[:len(base)-len(suffix)] + suffix
}

func encryptLegacyV1R95(t *testing.T, secret, uid, purpose, plaintext string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
	ct := gcm.Seal(nonce, nonce, []byte(strings.TrimSpace(plaintext)), aad)
	return crypto.EncPrefixV1 + base64.RawStdEncoding.EncodeToString(ct)
}

type hookSettingStoreR95 struct {
	db.Store
	onGetFirst atomic.Bool
	getHook    func(key string)
	setCalls   atomic.Int32
}

func (s *hookSettingStoreR95) GetSetting(ctx context.Context, key string) (string, error) {
	val, err := s.Store.GetSetting(ctx, key)
	if key == settingGeminiKey && s.getHook != nil && s.onGetFirst.CompareAndSwap(true, false) {
		s.getHook(key)
	}
	return val, err
}

func (s *hookSettingStoreR95) SetSetting(ctx context.Context, key, value string) error {
	if key == settingGeminiKey {
		s.setCalls.Add(1)
	}
	return s.Store.SetSetting(ctx, key, value)
}

func TestResolveGeminiConfigReencryptNoResurrectOrOverwriteR95(t *testing.T) {
	const (
		secret = "r95-test-vault-secret-0123456789abcdef"
		uid    = "user-r95-reenc"
	)
	oldKey := makeDummyKeyR95("old95")
	newKey := makeDummyKeyR95("new95")
	baseCtx := db.WithUserID(context.Background(), uid)
	authCtx := auth.WithUser(baseCtx, &auth.User{
		UID:           uid,
		Email:         "user-r95@example.test",
		EmailVerified: true,
	})
	cfg := config.Config{
		AuthMode:            "firebase",
		SessionSecret:       strings.Repeat("a", 32),
		StorageBackend:      "firestore",
		KeyEncryptionSecret: secret,
	}

	// 1. Non-conflicting read still upgrades enc:v1: to enc:v2:.
	base1 := openTestAPIStore(t)
	legacy1 := encryptLegacyV1R95(t, secret, uid, settingGeminiKey, oldKey)
	if err := base1.SetSetting(baseCtx, settingGeminiKey, legacy1); err != nil {
		t.Fatalf("seed legacy key: %v", err)
	}
	srv1 := NewServer(cfg, base1, nil, nil, nil)
	gotKey, gotSrc, _, _, _ := srv1.resolveGeminiConfig(authCtx)
	if gotKey != oldKey || gotSrc != "settings" {
		t.Fatalf("resolveGeminiConfig = (%q, %q), want (%q, settings)", gotKey, gotSrc, oldKey)
	}
	after1, err := base1.GetSetting(baseCtx, settingGeminiKey)
	if err != nil {
		t.Fatalf("read upgraded key: %v", err)
	}
	if !strings.HasPrefix(after1, crypto.EncPrefixV2) {
		t.Fatalf("expected legacy key upgraded to %s, got prefix %q", crypto.EncPrefixV2, after1[:min(len(after1), 7)])
	}

	// 2. Concurrent DELETE during legacy re-encryption must NOT resurrect the deleted key.
	base2 := openTestAPIStore(t)
	legacy2 := encryptLegacyV1R95(t, secret, uid, settingGeminiKey, oldKey)
	if err := base2.SetSetting(baseCtx, settingGeminiKey, legacy2); err != nil {
		t.Fatalf("seed legacy key 2: %v", err)
	}
	if err := base2.SetSetting(baseCtx, settingGeminiFingerprint, crypto.Fingerprint(oldKey)); err != nil {
		t.Fatalf("seed fingerprint 2: %v", err)
	}
	if err := base2.SetSetting(baseCtx, settingGeminiKeyStatus, "valid"); err != nil {
		t.Fatalf("seed status 2: %v", err)
	}
	store2 := &hookSettingStoreR95{Store: base2}
	srv2 := NewServer(cfg, store2, nil, nil, nil)
	store2.onGetFirst.Store(true)
	store2.getHook = func(string) {
		req := httptest.NewRequest(http.MethodDelete, "/api/settings/api-key", nil).WithContext(authCtx)
		rec := httptest.NewRecorder()
		srv2.handleDeleteAPIKey(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("concurrent delete status = %d, want 200", rec.Code)
		}
	}
	srv2.resolveGeminiConfig(authCtx)
	after2, err := base2.GetSetting(baseCtx, settingGeminiKey)
	if err != nil {
		t.Fatalf("read key after delete race: %v", err)
	}
	if after2 != "" {
		t.Fatalf("deleted key was resurrected by legacy re-encryption (len=%d)", len(after2))
	}

	// 3. Concurrent PUT (key rotation) during legacy re-encryption must NOT overwrite the rotated key.
	base3 := openTestAPIStore(t)
	legacy3 := encryptLegacyV1R95(t, secret, uid, settingGeminiKey, oldKey)
	if err := base3.SetSetting(baseCtx, settingGeminiKey, legacy3); err != nil {
		t.Fatalf("seed legacy key 3: %v", err)
	}
	store3 := &hookSettingStoreR95{Store: base3}
	srv3 := NewServer(cfg, store3, nil, nil, nil)
	store3.onGetFirst.Store(true)
	store3.getHook = func(string) {
		verify := false
		body, _ := json.Marshal(map[string]any{
			"gemini_api_key": newKey,
			"verify_key":     &verify,
		})
		req := httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewReader(body)).WithContext(authCtx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv3.handlePutSettings(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("concurrent rotate status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
	}
	srv3.resolveGeminiConfig(authCtx)
	after3, err := base3.GetSetting(baseCtx, settingGeminiKey)
	if err != nil {
		t.Fatalf("read key after rotate race: %v", err)
	}
	dec3, err := srv3.decryptUserAPIKey(authCtx, after3)
	if err != nil {
		t.Fatalf("decrypt rotated key: %v", err)
	}
	if dec3 != newKey {
		t.Fatalf("rotated key was overwritten by stale legacy re-encryption")
	}
}

func TestVoiceOnUpstreamErrorRespectsDeletedKeyR95(t *testing.T) {
	const (
		secret = "r95-test-vault-secret-0123456789abcdef"
		uid    = "user-r95-voice-err"
	)
	store := openTestAPIStore(t)
	srv := NewServer(config.Config{
		AuthMode:            "firebase",
		SessionSecret:       strings.Repeat("b", 32),
		StorageBackend:      "firestore",
		KeyEncryptionSecret: secret,
	}, store, nil, nil, nil)
	ctx := db.WithUserID(context.Background(), uid)

	// Empty key: late voice auth error must NOT pollute gemini_key_status.
	if handled := srv.markUserKeyInvalidIfPresent(ctx, "settings", errors.New("API_KEY_INVALID")); !handled {
		t.Fatalf("expected auth error to be handled")
	}
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "" {
		t.Fatalf("expected empty status when key deleted, got %q", st)
	}

	// Present key: concurrent callers mark it invalid without races.
	enc, err := srv.encryptUserAPIKey(ctx, makeDummyKeyR95("voice95"))
	if err != nil {
		t.Fatalf("encryptUserAPIKey: %v", err)
	}
	if err := store.SetSetting(ctx, settingGeminiKey, enc); err != nil {
		t.Fatalf("SetSetting key: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				srv.markUserKeyInvalidIfPresent(ctx, "settings", errors.New("status 401 unauthorized"))
			} else {
				_, _, _, _, _ = srv.resolveGeminiConfig(ctx)
			}
		}(i)
	}
	wg.Wait()
	if st, _ := store.GetSetting(ctx, settingGeminiKeyStatus); st != "invalid" {
		t.Fatalf("expected status=invalid for active key, got %q", st)
	}
}
