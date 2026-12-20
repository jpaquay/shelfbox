package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const (
	// EncPrefixV1 is the legacy SHA-256 derived AES-256-GCM ciphertext prefix (decrypt-only).
	EncPrefixV1 = "enc:v1:"
	// EncPrefixV2 is the HKDF-SHA256 derived AES-256-GCM ciphertext prefix (default for Encrypt).
	EncPrefixV2 = "enc:v2:"

	encPrefix = EncPrefixV2

	// MinVaultSecretBytes is the minimum required length for KEY_ENCRYPTION_SECRET.
	MinVaultSecretBytes = 32

	hkdfSaltV2 = "shelfbox-key-vault-v2-salt"
	hkdfInfoV2 = "shelfbox:key-vault:v2:aes-256-gcm"
)

var (
	geminiKeyFormatRe = regexp.MustCompile(`^AIza[A-Za-z0-9_-]{26,60}$`)
	geminiKeyRedactRe = regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`)
)

// KeyVault encrypts and decrypts per-user secrets (e.g. Gemini API keys) using
// AES-256-GCM with tenant-bound Associated Authenticated Data (uid:purpose).
// New ciphertexts use HKDF-SHA256 key derivation with the "enc:v2:" prefix;
// legacy "enc:v1:" ciphertexts remain decryptable for transparent migration.
type KeyVault struct {
	keyV2    [32]byte
	keyV1    [32]byte
	hasKey   bool
	Required bool
}

// NewKeyVault derives a 256-bit AES key from secret using HKDF-SHA256 (and retains
// the legacy SHA-256 key for backward-compatible decryption of enc:v1: ciphertexts).
// Non-empty secrets shorter than MinVaultSecretBytes are rejected.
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
	if len(secret) < MinVaultSecretBytes {
		return nil, fmt.Errorf("KEY_ENCRYPTION_SECRET must be at least %d bytes", MinVaultSecretBytes)
	}

	derived, err := hkdf.Key(sha256.New, []byte(secret), []byte(hkdfSaltV2), hkdfInfoV2, 32)
	if err != nil {
		return nil, fmt.Errorf("derive vault key: %w", err)
	}

	v := &KeyVault{
		keyV1:    sha256.Sum256([]byte(secret)),
		hasKey:   true,
		Required: required,
	}
	copy(v.keyV2[:], derived)
	return v, nil
}

// NeedsReencrypt reports whether stored uses the legacy enc:v1: format and should
// be re-encrypted under enc:v2: on write-back.
func NeedsReencrypt(stored string) bool {
	return strings.HasPrefix(strings.TrimSpace(stored), EncPrefixV1)
}

// Encrypt encrypts plaintext bound to uid and purpose using HKDF-SHA256 (enc:v2:).
// If !Required and no secret is configured (local single-user SQLite), it returns plaintext unchanged.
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

	block, err := aes.NewCipher(v.keyV2[:])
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
	return EncPrefixV2 + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Decrypt decrypts a vault ciphertext bound to uid and purpose.
// Supports both current "enc:v2:" (HKDF-SHA256) and legacy "enc:v1:" (SHA-256) envelopes.
func (v *KeyVault) Decrypt(uid, purpose, stored string) (string, error) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", nil
	}

	var (
		encoded string
		key     []byte
	)
	switch {
	case strings.HasPrefix(stored, EncPrefixV2):
		if v == nil || !v.hasKey {
			return "", errors.New("cannot decrypt secret without KEY_ENCRYPTION_SECRET")
		}
		encoded = strings.TrimPrefix(stored, EncPrefixV2)
		key = v.keyV2[:]
	case strings.HasPrefix(stored, EncPrefixV1):
		if v == nil || !v.hasKey {
			return "", errors.New("cannot decrypt secret without KEY_ENCRYPTION_SECRET")
		}
		encoded = strings.TrimPrefix(stored, EncPrefixV1)
		key = v.keyV1[:]
	default:
		if v != nil && v.Required {
			return "", errors.New("stored secret is not encrypted")
		}
		return stored, nil
	}

	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return "", errors.New("corrupt encrypted secret")
	}
	block, err := aes.NewCipher(key)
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
