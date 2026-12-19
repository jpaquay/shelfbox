package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const encPrefix = "enc:v1:"

var (
	geminiKeyFormatRe = regexp.MustCompile(`^AIza[A-Za-z0-9_-]{26,60}$`)
	geminiKeyRedactRe = regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`)
)

// KeyVault encrypts and decrypts per-user secrets (e.g. Gemini API keys) using
// AES-256-GCM with tenant-bound Associated Authenticated Data (uid:purpose).
type KeyVault struct {
	key      [32]byte
	hasKey   bool
	Required bool
}

// NewKeyVault derives a 256-bit AES key from secret.
// When required is true (multi-tenant / Firestore mode), an empty secret or
// unencrypted stored secret is rejected.
func NewKeyVault(secret string, required bool) (*KeyVault, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		if required {
			return nil, errors.New("KEY_ENCRYPTION_SECRET is required in firestore/firebase mode")
		}
		return &KeyVault{Required: false}, nil
	}
	sum := sha256.Sum256([]byte(secret))
	return &KeyVault{
		key:      sum,
		hasKey:   true,
		Required: required,
	}, nil
}

// Encrypt encrypts plaintext bound to uid and purpose. If !Required and no secret
// is configured (local single-user SQLite), it returns plaintext unchanged.
func (v *KeyVault) Encrypt(uid, purpose, plaintext string) (string, error) {
	plaintext = strings.TrimSpace(plaintext)
	if plaintext == "" {
		return "", nil
	}
	if v == nil || !v.hasKey {
		if v != nil && v.Required {
			return "", errors.New("encryption vault not configured")
		}
		return plaintext, nil
	}

	block, err := aes.NewCipher(v.key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), aad)
	return encPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Decrypt decrypts a vault ciphertext bound to uid and purpose.
func (v *KeyVault) Decrypt(uid, purpose, stored string) (string, error) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, encPrefix) {
		if v != nil && v.Required {
			return "", errors.New("stored secret is not encrypted")
		}
		return stored, nil
	}
	if v == nil || !v.hasKey {
		return "", errors.New("cannot decrypt secret without KEY_ENCRYPTION_SECRET")
	}

	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, encPrefix))
	if err != nil {
		return "", errors.New("corrupt encrypted secret")
	}
	block, err := aes.NewCipher(v.key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(raw) <= ns {
		return "", errors.New("corrupt encrypted secret length")
	}
	aad := []byte(strings.TrimSpace(uid) + ":" + strings.TrimSpace(purpose))
	plain, err := gcm.Open(nil, raw[:ns], raw[ns:], aad)
	if err != nil {
		return "", errors.New("failed to authenticate encrypted secret")
	}
	return string(plain), nil
}

// ValidateGeminiKeyFormat validates basic Google AI Studio API key syntax before probing or storing.
func ValidateGeminiKeyFormat(apiKey string) error {
	apiKey = strings.TrimSpace(apiKey)
	if !geminiKeyFormatRe.MatchString(apiKey) {
		return fmt.Errorf("API key must start with 'AIza' and contain 30-64 URL-safe characters")
	}
	return nil
}

// Fingerprint returns a masked non-secret identifier such as "AIza…9xQ2".
func Fingerprint(apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if len(apiKey) < 8 {
		return ""
	}
	return apiKey[:4] + "…" + apiKey[len(apiKey)-4:]
}

// RedactSecrets strips any Google API key substrings from error messages and logs.
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	return geminiKeyRedactRe.ReplaceAllString(s, "[REDACTED_API_KEY]")
}
