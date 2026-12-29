package auth

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func newTestAuthenticator(t *testing.T) (*Authenticator, []byte) {
	t.Helper()
	secret := []byte("0123456789abcdef0123456789abcdef-test-key")
	a, err := NewAuthenticator(secret, DefaultIssuer, DefaultAudience)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return a, secret
}

func TestAuthenticatorRejectsWeakSecret(t *testing.T) {
	_, err := NewAuthenticator([]byte("too-short"), DefaultIssuer, DefaultAudience)
	if !errors.Is(err, ErrWeakSecret) {
		t.Fatalf("expected ErrWeakSecret, got %v", err)
	}
}

func TestIssueAndVerifyToken(t *testing.T) {
	a, _ := newTestAuthenticator(t)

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

func TestRejectsReservedSystemMerchant(t *testing.T) {
	a, secret := newTestAuthenticator(t)

	for _, id := range []string{"SYSTEM", "system", "System"} {
		if _, err := a.IssueToken(id, time.Hour); !errors.Is(err, ErrReservedMerchant) {
			t.Fatalf("expected ErrReservedMerchant for %q, got %v", id, err)
		}

		forged := jwt.NewWithClaims(jwt.SigningMethodHS256, Claims{
			MerchantID: id,
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    DefaultIssuer,
				Subject:   id,
				Audience:  jwt.ClaimStrings{DefaultAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		})
		raw, err := forged.SignedString(secret)
		if err != nil {
			t.Fatalf("sign forged token failed: %v", err)
		}
		if _, err := a.VerifyToken(raw); err == nil {
			t.Fatalf("expected VerifyToken to reject reserved merchant %q", id)
		}
	}
}

func TestVerifyRejectsInvalidAlgorithmsAndClaims(t *testing.T) {
	a, secret := newTestAuthenticator(t)
	now := time.Now().UTC()

	cases := []struct {
		name   string
		method jwt.SigningMethod
		key    any
		claims Claims
	}{
		{
			name:   "alg=none",
			method: jwt.SigningMethodNone,
			key:    jwt.UnsafeAllowNoneSignatureType,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    DefaultIssuer,
					Subject:   "merchant-alpha",
					Audience:  jwt.ClaimStrings{DefaultAudience},
					ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				},
			},
		},
		{
			name:   "alg=HS512",
			method: jwt.SigningMethodHS512,
			key:    secret,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    DefaultIssuer,
					Subject:   "merchant-alpha",
					Audience:  jwt.ClaimStrings{DefaultAudience},
					ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				},
			},
		},
		{
			name:   "wrong-secret",
			method: jwt.SigningMethodHS256,
			key:    []byte("fedcba9876543210fedcba9876543210-other-key"),
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    DefaultIssuer,
					Subject:   "merchant-alpha",
					Audience:  jwt.ClaimStrings{DefaultAudience},
					ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				},
			},
		},
		{
			name:   "expired-token",
			method: jwt.SigningMethodHS256,
			key:    secret,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    DefaultIssuer,
					Subject:   "merchant-alpha",
					Audience:  jwt.ClaimStrings{DefaultAudience},
					ExpiresAt: jwt.NewNumericDate(now.Add(-time.Minute)),
				},
			},
		},
		{
			name:   "missing-exp",
			method: jwt.SigningMethodHS256,
			key:    secret,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:   DefaultIssuer,
					Subject:  "merchant-alpha",
					Audience: jwt.ClaimStrings{DefaultAudience},
				},
			},
		},
		{
			name:   "wrong-issuer",
			method: jwt.SigningMethodHS256,
			key:    secret,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    "attacker-issuer",
					Subject:   "merchant-alpha",
					Audience:  jwt.ClaimStrings{DefaultAudience},
					ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				},
			},
		},
		{
			name:   "wrong-audience",
			method: jwt.SigningMethodHS256,
			key:    secret,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    DefaultIssuer,
					Subject:   "merchant-alpha",
					Audience:  jwt.ClaimStrings{"other-api"},
					ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				},
			},
		},
		{
			name:   "subject-merchant-mismatch",
			method: jwt.SigningMethodHS256,
			key:    secret,
			claims: Claims{
				MerchantID: "merchant-alpha",
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    DefaultIssuer,
					Subject:   "merchant-beta",
					Audience:  jwt.ClaimStrings{DefaultAudience},
					ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tok := jwt.NewWithClaims(tc.method, tc.claims)
			raw, err := tok.SignedString(tc.key)
			if err != nil {
				t.Fatalf("failed to build test token: %v", err)
			}
			if _, err := a.VerifyToken(raw); err == nil {
				t.Fatalf("expected token %q to be rejected", tc.name)
			}
		})
	}
}
