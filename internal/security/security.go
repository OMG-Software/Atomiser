// Package security holds token, password and identifier primitives.
package security

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters for new hashes. Stored hashes carry their own, so
// changing these never invalidates an existing password.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 1
	argonKeyLen  = 32
	argonSaltLen = 16
)

// argonSlots bounds concurrent hashing: each hash costs 64 MiB, so an unbounded
// burst of logins could exhaust memory.
var argonSlots = make(chan struct{}, max(2, runtime.NumCPU()))

// Token returns a URL-safe random token carrying n bytes of entropy.
func Token(n int) string {
	return base64.RawURLEncoding.EncodeToString(randomBytes(n))
}

// NewToken returns a token suitable for sessions, invites and resets.
func NewToken() string { return Token(32) }

// HashToken is the SHA-256 hex digest under which a token is stored.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Equal compares two secrets in constant time. Empty values never match.
func Equal(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// HashPassword returns an Argon2id PHC string.
func HashPassword(ctx context.Context, plain string) (string, error) {
	salt := randomBytes(argonSaltLen)
	key, err := deriveKey(ctx, plain, salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version,
		argonMemory, argonTime, argonThreads, enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

// VerifyPassword checks plain against a PHC string. A malformed hash is a failed
// login, not an error.
func VerifyPassword(ctx context.Context, plain, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	var memory, time uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) == 0 || time == 0 || threads == 0 {
		return false
	}
	got, err := deriveKey(ctx, plain, salt, time, memory, threads, uint32(len(want)))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// burnHash is a valid hash of a random password, made on first use.
var burnHash = sync.OnceValue(func() string {
	h, err := HashPassword(context.Background(), Token(16))
	if err != nil {
		panic(err)
	}
	return h
})

// BurnPasswordCheck costs the same as VerifyPassword and always fails. Call it
// when the account does not exist, so response time does not reveal that.
func BurnPasswordCheck(ctx context.Context, plain string) {
	VerifyPassword(ctx, plain, burnHash())
}

func deriveKey(ctx context.Context, plain string, salt []byte, time, memory uint32, threads uint8, keyLen uint32) ([]byte, error) {
	select {
	case argonSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-argonSlots }()
	return argon2.IDKey([]byte(plain), salt, time, memory, threads, keyLen), nil
}

// PasswordPolicyError returns a human-readable policy violation, or "". It is for
// new passwords only: an old one may be longer than the maximum.
func PasswordPolicyError(password string) string {
	password = strings.TrimSpace(password)
	if utf8.RuneCountInString(password) > 128 {
		return "Password must be at most 128 characters"
	}
	if utf8.RuneCountInString(password) < 12 ||
		!strings.ContainsFunc(password, unicode.IsLetter) || !strings.ContainsFunc(password, unicode.IsDigit) {
		return "Password must be at least 12 characters with letters and digits"
	}
	return ""
}

const (
	letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	digits  = "0123456789"
)

// GeneratePassword returns a 16-character password that satisfies the policy.
func GeneratePassword() string {
	for {
		out := make([]byte, 16)
		for i := range out {
			out[i] = pick(letters + digits)
		}
		if PasswordPolicyError(string(out)) == "" {
			return string(out)
		}
	}
}

func pick(alphabet string) byte {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
	if err != nil {
		panic(err)
	}
	return alphabet[n.Int64()]
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b) // never fails; crypto/rand aborts the process instead
	return b
}
