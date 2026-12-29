package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	DefaultIssuer      = "aegispay"
	DefaultAudience    = "aegispay-api"
	ReservedMerchantID = "SYSTEM"
	MinSecretBytes     = 32
)

var (
	ErrWeakSecret       = errors.New("jwt signing secret must be at least 32 bytes")
	ErrInvalidToken     = errors.New("invalid or expired authentication token")
	ErrMissingAuthHdr   = errors.New("missing bearer authorization header")
	ErrReservedMerchant = errors.New("merchant_id SYSTEM is reserved")
)

type contextKey string

const merchantIDContextKey contextKey = "merchant_id"

// Claims represents the authenticated merchant identity inside a JWT.
type Claims struct {
	MerchantID string `json:"merchant_id"`
	jwt.RegisteredClaims
}

// Authenticator issues and validates HS256 JWTs with strict algorithm, claim, and reserved-identity checks.
type Authenticator struct {
	secret   []byte
	issuer   string
	audience string
}

// NewAuthenticator validates secret strength before constructing an Authenticator.
func NewAuthenticator(secret []byte, issuer, audience string) (*Authenticator, error) {
	if len(secret) < MinSecretBytes {
		return nil, ErrWeakSecret
	}
	if issuer == "" {
		issuer = DefaultIssuer
	}
	if audience == "" {
		audience = DefaultAudience
	}
	keyCopy := make([]byte, len(secret))
	copy(keyCopy, secret)

	return &Authenticator{
		secret:   keyCopy,
		issuer:   issuer,
		audience: audience,
	}, nil
}

// IssueToken creates a signed HS256 token bound to a non-reserved merchant ID.
func (a *Authenticator) IssueToken(merchantID string, ttl time.Duration) (string, error) {
	merchantID = strings.TrimSpace(merchantID)
	if merchantID == "" {
		return "", errors.New("merchant_id is required")
	}
	if strings.EqualFold(merchantID, ReservedMerchantID) {
		return "", ErrReservedMerchant
	}
	if ttl <= 0 {
		return "", errors.New("token ttl must be positive")
	}

	now := time.Now().UTC()
	claims := Claims{
		MerchantID: merchantID,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(),
			Issuer:    a.issuer,
			Subject:   merchantID,
			Audience:  jwt.ClaimStrings{a.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(a.secret)
}

// VerifyToken validates signature algorithm (HS256 only), issuer, audience, expiration, and merchant consistency.
func (a *Authenticator) VerifyToken(rawToken string) (*Claims, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return nil, ErrInvalidToken
	}

	claims := &Claims{}
	parsed, err := jwt.ParseWithClaims(
		rawToken,
		claims,
		func(t *jwt.Token) (any, error) {
			if t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
				return nil, ErrInvalidToken
			}
			return a.secret, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(a.issuer),
		jwt.WithAudience(a.audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil || !parsed.Valid {
		return nil, ErrInvalidToken
	}

	if claims.MerchantID == "" || claims.Subject == "" || claims.MerchantID != claims.Subject {
		return nil, ErrInvalidToken
	}
	if strings.EqualFold(claims.MerchantID, ReservedMerchantID) {
		return nil, ErrInvalidToken
	}
	return claims, nil
}

// ExtractBearerToken extracts a Bearer token from an Authorization header.
func ExtractBearerToken(headerValue string) (string, error) {
	parts := strings.SplitN(strings.TrimSpace(headerValue), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == "" {
		return "", ErrMissingAuthHdr
	}
	return strings.TrimSpace(parts[1]), nil
}

// ContextWithMerchantID attaches an authenticated merchant ID to the request context.
func ContextWithMerchantID(ctx context.Context, merchantID string) context.Context {
	return context.WithValue(ctx, merchantIDContextKey, merchantID)
}

// MerchantIDFromContext retrieves the authenticated merchant ID from the request context.
func MerchantIDFromContext(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(merchantIDContextKey).(string)
	return v, ok && v != ""
}
