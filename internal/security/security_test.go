package security

import (
	"strings"
	"testing"
)

func TestPasswordRoundTrip(t *testing.T) {
	hash, err := HashPassword(t.Context(), "correct horse 1")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(t.Context(), "correct horse 1", hash) || VerifyPassword(t.Context(), "wrong", hash) {
		t.Error("verification is wrong")
	}
}

// Hash produced by argon2-cffi in the Python release.
func TestVerifiesPythonHash(t *testing.T) {
	const hash = "$argon2id$v=19$m=65536,t=3,p=1$45xkRygrss2yWXVwKM2OgQ$nyobAT5gLZG+T2tYS6zWUUtbuvlkiuRanD/o1AhzvNM"
	if !VerifyPassword(t.Context(), "LegacyPass12345", hash) {
		t.Error("a password set before the Go port no longer works")
	}
}

func TestMalformedHashesFail(t *testing.T) {
	for _, hash := range []string{"", "plain", "$argon2id$", "$argon2id$v=19$m=1,t=0,p=0$AAAA$AAAA", "$argon2id$v=19$m=64,t=1,p=1$!!$AAAA", "$argon2i$v=19$m=64,t=1,p=1$AAAA$AAAA"} {
		if VerifyPassword(t.Context(), "x", hash) {
			t.Errorf("%q verified", hash)
		}
	}
}

func TestPolicyAndGenerator(t *testing.T) {
	for password, ok := range map[string]bool{
		"short1": false, "alllettersonly": false, "123456789012": false, "   abc123   ": false, "longenough123": true,
		strings.Repeat("é1", 64): true, strings.Repeat("é1", 64) + "x": false,
	} {
		if got := PasswordPolicyError(password) == ""; got != ok {
			t.Errorf("%q accepted = %v", password, got)
		}
	}
	for range 200 {
		if p := GeneratePassword(); PasswordPolicyError(p) != "" {
			t.Fatalf("generated password %q violates the policy", p)
		}
	}
}

func TestEqualRejectsEmpty(t *testing.T) {
	if Equal("", "") || Equal("a", "") || Equal("a", "b") || !Equal("a", "a") {
		t.Error("Equal is wrong")
	}
}
