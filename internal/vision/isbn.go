package vision

import "strings"

// SanitizeISBN strips formatting characters and returns a checksum-validated
// ISBN-13 or ISBN-10 string, or "" if the input is empty or fails checksum validation.
func SanitizeISBN(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if (r >= '0' && r <= '9') || r == 'X' {
			b.WriteRune(r)
		}
	}
	digits := b.String()
	switch len(digits) {
	case 13:
		if IsValidISBN13(digits) {
			return digits
		}
	case 10:
		if IsValidISBN10(digits) {
			return digits
		}
	}
	return ""
}

// IsValidISBN13 verifies the standard modulo-10 check digit of a 13-digit ISBN.
func IsValidISBN13(digits string) bool {
	if len(digits) != 13 {
		return false
	}
	if !strings.HasPrefix(digits, "978") && !strings.HasPrefix(digits, "979") {
		return false
	}
	sum := 0
	for i := 0; i < 12; i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return false
		}
		weight := 1
		if i%2 == 1 {
			weight = 3
		}
		sum += int(c-'0') * weight
	}
	last := digits[12]
	if last < '0' || last > '9' {
		return false
	}
	check := (10 - (sum % 10)) % 10
	return check == int(last-'0')
}

// IsValidISBN10 verifies the standard modulo-11 check digit (0-9 or 'X') of a 10-digit ISBN.
func IsValidISBN10(digits string) bool {
	if len(digits) != 10 {
		return false
	}
	sum := 0
	for i := 0; i < 9; i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return false
		}
		sum += int(c-'0') * (10 - i)
	}
	var lastVal int
	switch c := digits[9]; {
	case c == 'X' || c == 'x':
		lastVal = 10
	case c >= '0' && c <= '9':
		lastVal = int(c - '0')
	default:
		return false
	}
	sum += lastVal
	return sum%11 == 0
}
