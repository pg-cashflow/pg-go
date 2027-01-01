package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 TOTP default HMAC-SHA1 for authenticator app compatibility
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpPeriodSeconds = 30
	totpDigits        = 6
	totpSkewSteps     = 1
	totpIssuer        = "PG Cashflow"
)

var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateTOTPSecret creates a cryptographically random 20-byte base32 TOTP secret.
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("totp: generate secret: %w", err)
	}
	return base32NoPad.EncodeToString(raw), nil
}

// BuildTOTPURI formats a standard otpauth:// URI for authenticator apps.
func BuildTOTPURI(account, secret string) string {
	acct := strings.TrimSpace(account)
	if acct == "" {
		acct = "account"
	}
	label := url.PathEscape(totpIssuer + ":" + acct)
	q := url.Values{}
	q.Set("secret", strings.TrimSpace(secret))
	q.Set("issuer", totpIssuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", "30")
	return fmt.Sprintf("otpauth://totp/%s?%s", label, q.Encode())
}

// ComputeTOTPCode computes the 6-digit RFC 6238 TOTP code for a given time step.
func ComputeTOTPCode(secret string, step int64) (string, error) {
	normalized := strings.ToUpper(strings.TrimSpace(strings.ReplaceAll(secret, " ", "")))
	key, err := base32NoPad.DecodeString(normalized)
	if err != nil {
		return "", fmt.Errorf("totp: invalid base32 secret: %w", err)
	}
	if step < 0 {
		return "", fmt.Errorf("totp: negative time step %d", step)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step)) // #nosec G115 -- step >= 0 verified above

	mac := hmac.New(sha1.New, key) // #nosec G505
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)

	offset := sum[len(sum)-1] & 0x0f
	codeInt := (int(sum[offset]&0x7f) << 24) |
		(int(sum[offset+1]&0xff) << 16) |
		(int(sum[offset+2]&0xff) << 8) |
		int(sum[offset+3]&0xff)
	otp := codeInt % 1000000
	return fmt.Sprintf("%06d", otp), nil
}

// VerifyTOTPCode verifies a 6-digit TOTP code at now (±totpSkewSteps) using constant-time comparison.
// On success it returns the matched 30s time step so callers can enforce monotonic replay protection.
func VerifyTOTPCode(secret, code string, now time.Time) (int64, bool) {
	cleanCode := strings.TrimSpace(code)
	if len(cleanCode) != totpDigits {
		return 0, false
	}
	for i := 0; i < len(cleanCode); i++ {
		if cleanCode[i] < '0' || cleanCode[i] > '9' {
			return 0, false
		}
	}

	currentStep := now.UTC().Unix() / totpPeriodSeconds
	for offset := int64(-totpSkewSteps); offset <= int64(totpSkewSteps); offset++ {
		step := currentStep + offset
		if step <= 0 {
			continue
		}
		expected, err := ComputeTOTPCode(secret, step)
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(cleanCode), []byte(expected)) == 1 {
			return step, true
		}
	}
	return 0, false
}

const recoveryAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// GenerateRecoveryCodes creates count single-use 16-character recovery codes
// (e.g. "ABCD-EFGH-JKLM-NPQR", 80 bits of entropy) and their SHA-256 hashes.
func GenerateRecoveryCodes(count int) (plain []string, hashes []string, err error) {
	if count <= 0 {
		return nil, nil, fmt.Errorf("totp: recovery code count must be positive")
	}
	plain = make([]string, 0, count)
	hashes = make([]string, 0, count)
	const codeLen = 16
	buf := make([]byte, codeLen)
	for i := 0; i < count; i++ {
		if _, err := rand.Read(buf); err != nil {
			return nil, nil, fmt.Errorf("totp: generate recovery code: %w", err)
		}
		var b strings.Builder
		b.Grow(codeLen + 3)
		for j := 0; j < codeLen; j++ {
			if j > 0 && j%4 == 0 {
				b.WriteByte('-')
			}
			b.WriteByte(recoveryAlphabet[int(buf[j])%len(recoveryAlphabet)])
		}
		code := b.String()
		plain = append(plain, code)
		hashes = append(hashes, HashRecoveryCode(code))
	}
	return plain, hashes, nil
}

// HashRecoveryCode normalizes a recovery code (uppercase, strips dashes/spaces) and returns its SHA-256 hex digest.
func HashRecoveryCode(code string) string {
	norm := strings.ToUpper(strings.TrimSpace(code))
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, " ", "")
	sum := sha256.Sum256([]byte("pg-cashflow-mfa-recovery:" + norm))
	return hex.EncodeToString(sum[:])
}

// GenerateBootstrapToken generates a 256-bit cryptographically random URL-safe bootstrap token and its SHA-256 hash.
func GenerateBootstrapToken() (plain string, hash string, err error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("totp: generate bootstrap token: %w", err)
	}
	plain = base64.RawURLEncoding.EncodeToString(raw)
	return plain, HashBootstrapToken(plain), nil
}

// HashBootstrapToken returns the SHA-256 hex digest of a bootstrap token.
func HashBootstrapToken(token string) string {
	sum := sha256.Sum256([]byte("pg-cashflow-mfa-bootstrap:" + strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}
