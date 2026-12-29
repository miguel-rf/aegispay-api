package auth

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestAuthenticatorRejectsWeakSecret(t *testing.T) {
	_, err := NewAuthenticator([]byte("too-short"), DefaultIssuer, DefaultAudience)
	if err != ErrWeakSecret {
		t.Fatalf("expected ErrWeakSecret, got %v", err)
	}
}

func TestIssueAndVerifyToken(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef-test-key")
	a, err := NewAuthenticator(secret, DefaultIssuer, DefaultAudience)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	tok, err := a.IssueToken("merchant-alpha", 10*time.Minute)
	if err != nil {
		t.Fatalf("issue token failed: %v", err)
	}

	claims, err := a.VerifyToken(tok)
	if err != nil {
		t.Fatalf("verify token failed: %v", err)
	}
	if claims.MerchantID != "merchant-alpha" {
		t.Fatalf("expected merchant-alpha, got %q", claims.MerchantID)
	}
}

func TestVerifyRejectsAlgNoneAndWrongSecret(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef-test-key")
	a, err := NewAuthenticator(secret, DefaultIssuer, DefaultAudience)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Attempt alg=none bypass (STRIDE T-02).
	unsigned := jwt.NewWithClaims(jwt.SigningMethodNone, Claims{
		MerchantID: "merchant-alpha",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    DefaultIssuer,
			Subject:   "merchant-alpha",
			Audience:  jwt.ClaimStrings{DefaultAudience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	noneToken, err := unsigned.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("failed to create alg=none token: %v", err)
	}
	if _, err := a.VerifyToken(noneToken); err == nil {
		t.Fatal("expected alg=none token to be rejected")
	}

	// Attempt wrong signing key.
	other, _ := NewAuthenticator([]byte("fedcba9876543210fedcba9876543210-other-key"), DefaultIssuer, DefaultAudience)
	wrongTok, _ := other.IssueToken("merchant-alpha", time.Hour)
	if _, err := a.VerifyToken(wrongTok); err == nil {
		t.Fatal("expected token signed with wrong key to be rejected")
	}
}
