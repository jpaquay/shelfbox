package crypto

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestVaultHardenR78_NewKeyVaultRejectsEmbeddedControlChars(t *testing.T) {
	badSecrets := []string{
		"dummy-vault-secret-r78-\x00-0123456789abcdef",
		"dummy-vault-secret-r78-\n-0123456789abcdef",
		"dummy-vault-secret-r78-\r-0123456789abcdef",
		"dummy-vault-secret-r78-\t-0123456789abcdef",
		"dummy-vault-secret-r78-\x7f-0123456789abcdef",
	}
	for _, s := range badSecrets {
		if _, err := NewKeyVault(s, true); err == nil {
			t.Fatalf("expected NewKeyVault to reject secret with control char %q", s)
		}
		if _, err := NewKeyVault(s, false); err == nil {
			t.Fatalf("expected optional NewKeyVault to reject secret with control char %q", s)
		}
	}

	// Leading/trailing whitespace/newline is still trimmed cleanly before key derivation.
	if _, err := NewKeyVault("dummy-vault-secret-r78-valid-0123456789\n", true); err != nil {
		t.Fatalf("expected trailing newline secret to succeed after trim: %v", err)
	}
	if _, err := NewKeyVault("\t dummy-vault-secret-r78-valid-0123456789 \r\n", true); err != nil {
		t.Fatalf("expected outer whitespace/CRLF secret to succeed after trim: %v", err)
	}
}

func TestVaultHardenR78_ConcurrentRace(t *testing.T) {
	v, err := NewKeyVault("dummy-vault-secret-r78-at-least-32-bytes!", true)
	if err != nil {
		t.Fatalf("NewKeyVault: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("tenant-r78:%d", id)
			plain := fmt.Sprintf("dummy-secret-r78-item-%02d", id)
			for j := 0; j < 20; j++ {
				if _, err := NewKeyVault("dummy-vault-secret-r78-\x00-0123456789abcdef", true); err == nil {
					errCh <- fmt.Errorf("expected control-char secret rejection")
					return
				}
				ct, err := v.Encrypt(uid, "vault-r78", plain)
				if err != nil {
					errCh <- err
					return
				}
				if got, err := v.Decrypt(uid, "vault-r78", ct); err != nil || got != plain {
					errCh <- fmt.Errorf("Decrypt = (%q, %v)", got, err)
					return
				}
				if _, err := v.Decrypt(uid+"x", "vault-r78", ct); err == nil {
					errCh <- fmt.Errorf("expected cross-tenant decrypt to fail")
					return
				}
				red := RedactSecrets("Bearer dummyTokR78_0123456789abcdef")
				if strings.Contains(red, "dummyTokR78") {
					errCh <- fmt.Errorf("RedactSecrets leaked token: %q", red)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}
