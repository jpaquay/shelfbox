package crypto

import (
	"strings"
	"sync"
	"testing"
)

func TestCryptoEdgesR39_ConcurrentKeyVaultAndRedactStress(t *testing.T) {
	vaultSecret := "dummy-vault-secret-r39-at-least-32-bytes-long"
	v, err := NewKeyVault(vaultSecret, true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	const workers = 16
	const iterations = 40
	var wg sync.WaitGroup
	errCh := make(chan string, workers*2)

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			uid := "user-r39-" + string(rune('a'+(wid%26)))
			purpose := "purpose-r39"

			for i := 0; i < iterations; i++ {
				plaintext := "secret-api-key-r39-" + uid

				enc, err := v.Encrypt(uid, purpose, plaintext)
				if err != nil {
					errCh <- "Encrypt error: " + err.Error()
					return
				}

				_ = NeedsReencrypt(enc)

				got, err := v.Decrypt(uid, purpose, enc)
				if err != nil || got != plaintext {
					errCh <- "Decrypt error or mismatch"
					return
				}

				input := "Cookie: shelfbox_session=abc123.def456"
				redacted := RedactSecrets(input)
				if !strings.Contains(redacted, "shelfbox_session=") {
					errCh <- "RedactSecrets failed: input=" + input + " got=" + redacted
					return
				}
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for errMsg := range errCh {
		t.Fatalf("concurrent crypto race test error: %s", errMsg)
	}
}
