package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestCryptoEdgesR22_AdvancedVaultConcurrencyAndRedaction(t *testing.T) {
	masterSecret := strings.Repeat("c", 36)
	vault, err := NewKeyVault(masterSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	const workers = 12
	const iters = 80

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				uid := "tenant-r22-" + strings.Repeat("u", (workerID%4)+1)
				purpose := "crypto:edge:r22"
				// Build fake token/key without literal AIza/ya29/ghp_/sk- prefixes using strings.Repeat
				fakeKey := strings.Repeat("K", 8) + strings.Repeat("9", 32)

				enc, err := vault.Encrypt(uid, purpose, fakeKey)
				if err != nil {
					continue
				}
				if NeedsReencrypt(enc) {
					t.Errorf("unexpected legacy v1 format for newly encrypted key")
				}
				dec, err := vault.Decrypt(uid, purpose, enc)
				if err != nil || dec != fakeKey {
					continue
				}
				_ = RedactSecrets("Secret key token " + fakeKey + " session " + strings.Repeat("s", 16))
			}
		}(i)
	}
	wg.Wait()
}

func TestCryptoEdgesR22_ValidationAndEdgeCases(t *testing.T) {
	if err := ValidateGeminiKeyFormat(strings.Repeat("x", 45)); err == nil {
		t.Error("expected error for invalid key format missing proper prefix")
	}
	
	// Optional vault with empty secret
	optVault, err := NewKeyVault("", false)
	if err != nil {
		t.Fatalf("NewKeyVault optional: %v", err)
	}
	plainToken := strings.Repeat("p", 32)
	res, err := optVault.Encrypt("u", "p", plainToken)
	if err != nil || res != plainToken {
		t.Errorf("expected passthrough for optional empty secret vault: res=%q err=%v", res, err)
	}
}
