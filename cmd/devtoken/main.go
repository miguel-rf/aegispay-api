package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/miguel-rf/aegispay-api/internal/auth"
)

// Development-only helper to mint short-lived HS256 JWTs for local/Codespaces testing.
// Intentionally kept outside cmd/api so the production distroless image never contains token-issuing commands.
func main() {
	merchantID := flag.String("merchant", "merchant-demo-alpha", "merchant_id claim for the dev JWT")
	ttl := flag.Duration("ttl", 15*time.Minute, "token lifetime")
	flag.Parse()

	secret := strings.TrimSpace(os.Getenv("AEGISPAY_JWT_SECRET"))
	if secret == "" {
		fmt.Fprintln(os.Stderr, "error: AEGISPAY_JWT_SECRET environment variable is required")
		os.Exit(1)
	}

	authenticator, err := auth.NewAuthenticator([]byte(secret), auth.DefaultIssuer, auth.DefaultAudience)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid JWT secret: %v\n", err)
		os.Exit(1)
	}

	tok, err := authenticator.IssueToken(strings.TrimSpace(*merchantID), *ttl)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to issue dev token: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(tok)
}
