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
	"unicode"
	"unicode/utf8"
)

const (
	// EncPrefixV1 is the legacy SHA-256 derived AES-256-GCM ciphertext prefix (decrypt-only).
	EncPrefixV1 = "enc:v1:"
	// EncPrefixV2 is the HKDF-SHA256 derived AES-256-GCM ciphertext prefix (default for Encrypt).
	EncPrefixV2 = "enc:v2:"
	// EncPrefixV3 is the HKDF-SHA256 ciphertext prefix using length-prefixed AAD (for inputs containing ':').
	EncPrefixV3 = "enc:v3:"

	encPrefix = EncPrefixV2

	// MinVaultSecretBytes is the minimum required length for KEY_ENCRYPTION_SECRET.
	MinVaultSecretBytes = 32

	hkdfSaltV2 = "shelfbox-key-vault-v2-salt"
	hkdfInfoV2 = "shelfbox:key-vault:v2:aes-256-gcm"
)

var (
	geminiKeyFormatRe       = regexp.MustCompile(`^AIza[A-Za-z0-9_-]{26,60}$`)
	geminiKeyRedactRe       = regexp.MustCompile(`AIza(?:[A-Za-z0-9_-]|%2[dD]|%5[fF]){20,}`)
	oauthTokenRedactRe      = regexp.MustCompile(`ya29(?:\.|%2[eE])(?:[A-Za-z0-9_.-]|%2[dDeE]|%5[fF]){16,}`)
	refreshTokenRedactRe    = regexp.MustCompile(`(?i)1(?://|%2f%2f)(?:[A-Za-z0-9_-]|%2[dD]|%5[fF]){20,}`)
	redactDelimPrefix       = `(?:^|[^A-Za-z0-9_]|%(?:0[9ad]|2[0236789bcf]|3[abcdef]|5[bd]|7[bd]))`
	bearerRedactRe          = regexp.MustCompile("(?i)(" + redactDelimPrefix + `)Bearer(?:\s+|%20|%09|\+)+(?:[A-Za-z0-9._~+/-]|%2[bBdDeEfF]|%5[fF]|%7[eE]){16,}(?:=|%3[dD])*`)
	jwtRedactRe             = regexp.MustCompile(`eyJ(?:[A-Za-z0-9_-]|%2[dD]|%5[fF]){8,}(?:\.|%2[eE])(?:[A-Za-z0-9_-]|%2[dD]|%5[fF]){8,}(?:\.|%2[eE])(?:[A-Za-z0-9_-]|%2[dD]|%5[fF]){8,}`)
	sessionCookieRedactRe   = regexp.MustCompile("(?i)(" + redactDelimPrefix + `)shelfbox_session(?:=|%3d)(?:\\"(?:\\[^"\r\n;]|[^"\\\r\n;])+\\"|\\'(?:\\[^'\r\n;]|[^'\\\r\n;])+\\'|"(?:\\[^\r\n;]|[^"\\\r\n;])+"|'(?:\\[^\r\n;]|[^'\\\r\n;])+'|(?:\\["']|["'])?[A-Za-z0-9._~+/-][^;\s,"'&)#\]}>]*|[^;\s,"'&)#\]}>\\]+|\\[^"';\s,&)#\]}>][^;\s,"'&)#\]}>]*)`)
	pemKeyRedactRe          = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	pemKeyTruncatedRedactRe = regexp.MustCompile(`(?is)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*`)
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
	secret = strings.Trim(secret, " \t\r\n")
	if secret == "" {
		if required {
			return nil, errors.New("KEY_ENCRYPTION_SECRET is required in firestore/firebase mode")
		}
		return &KeyVault{Required: false}, nil
	}
	if hasControlChar(secret) {
		return nil, errors.New("KEY_ENCRYPTION_SECRET contains invalid control characters")
	}
	if !utf8.ValidString(secret) {
		return nil, errors.New("KEY_ENCRYPTION_SECRET contains invalid UTF-8")
	}
	if hasEdgeUnicodeSpace(secret) {
		return nil, errors.New("KEY_ENCRYPTION_SECRET contains invalid whitespace")
	}
	if len(secret) < MinVaultSecretBytes {
		return nil, fmt.Errorf("KEY_ENCRYPTION_SECRET must be at least %d bytes", MinVaultSecretBytes)
	}

	derived, err := hkdf.Key(sha256.New, []byte(secret), []byte(hkdfSaltV2), hkdfInfoV2, 32)
	if err != nil {
		return nil, fmt.Errorf("derive vault key: %w", err)
	}
	if len(derived) != 32 {
		return nil, errors.New("derive vault key: unexpected key length")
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

// Encrypt encrypts plaintext bound to uid and purpose using HKDF-SHA256 (enc:v2: by default,
// or enc:v3: with length-prefixed AAD when uid/purpose contains ':').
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
	var zeroKey [32]byte
	if v.keyV2 == zeroKey {
		return "", errors.New("encryption vault key not initialized")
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
	u := strings.TrimSpace(uid)
	p := strings.TrimSpace(purpose)
	prefix := EncPrefixV2
	aad := []byte(u + ":" + p)
	if strings.Contains(u, ":") || strings.Contains(p, ":") {
		prefix = EncPrefixV3
		aad = lengthPrefixedAAD(u, p)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), aad)
	return prefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

func lengthPrefixedAAD(uid, purpose string) []byte {
	return []byte(fmt.Sprintf("%d:%s:%d:%s", len(uid), uid, len(purpose), purpose))
}

// Decrypt decrypts a vault ciphertext bound to uid and purpose.
// Supports "enc:v3:" (HKDF-SHA256 + length-prefixed AAD), "enc:v2:" (HKDF-SHA256), and legacy "enc:v1:" (SHA-256).
func (v *KeyVault) Decrypt(uid, purpose, stored string) (string, error) {
	stored = strings.TrimSpace(stored)
	if stored == "" {
		return "", nil
	}

	u := strings.TrimSpace(uid)
	p := strings.TrimSpace(purpose)
	var (
		encoded string
		key     []byte
		aad     []byte
	)
	switch {
	case strings.HasPrefix(stored, EncPrefixV3):
		if v == nil || !v.hasKey {
			return "", errors.New("cannot decrypt secret without KEY_ENCRYPTION_SECRET")
		}
		encoded = strings.TrimPrefix(stored, EncPrefixV3)
		key = v.keyV2[:]
		aad = lengthPrefixedAAD(u, p)
	case strings.HasPrefix(stored, EncPrefixV2):
		if v == nil || !v.hasKey {
			return "", errors.New("cannot decrypt secret without KEY_ENCRYPTION_SECRET")
		}
		encoded = strings.TrimPrefix(stored, EncPrefixV2)
		key = v.keyV2[:]
		aad = []byte(u + ":" + p)
	case strings.HasPrefix(stored, EncPrefixV1):
		if v == nil || !v.hasKey {
			return "", errors.New("cannot decrypt secret without KEY_ENCRYPTION_SECRET")
		}
		encoded = strings.TrimPrefix(stored, EncPrefixV1)
		key = v.keyV1[:]
		aad = []byte(u + ":" + p)
	default:
		if v != nil && v.Required {
			return "", errors.New("stored secret is not encrypted")
		}
		return stored, nil
	}

	if len(key) != 32 {
		return "", errors.New("invalid vault key length")
	}
	var zeroKey [32]byte
	if [32]byte(key) == zeroKey {
		return "", errors.New("encryption vault key not initialized")
	}
	raw, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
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
	if len(raw) <= ns+gcm.Overhead() {
		return "", errors.New("corrupt encrypted secret length")
	}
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
	if !utf8.ValidString(apiKey) || hasControlChar(apiKey) {
		return ""
	}
	runes := []rune(apiKey)
	if len(runes) < 8 {
		return ""
	}
	return string(runes[:4]) + "…" + string(runes[len(runes)-4:])
}

func hasEdgeUnicodeSpace(s string) bool {
	if s == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(first) || unicode.IsSpace(last)
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// RedactSecrets strips Google API keys, OAuth/JWT tokens, session cookies, and PEM private keys from error messages and logs.
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	s = pemKeyRedactRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = pemKeyTruncatedRedactRe.ReplaceAllString(s, "[REDACTED_PRIVATE_KEY]")
	s = geminiKeyRedactRe.ReplaceAllString(s, "[REDACTED_API_KEY]")
	s = oauthTokenRedactRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = refreshTokenRedactRe.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = bearerRedactRe.ReplaceAllString(s, "${1}Bearer [REDACTED_TOKEN]")
	s = jwtRedactRe.ReplaceAllString(s, "[REDACTED_JWT]")
	s = sessionCookieRedactRe.ReplaceAllString(s, "${1}shelfbox_session=[REDACTED_SESSION]")
	return s
}
