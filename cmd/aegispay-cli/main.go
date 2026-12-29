package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/pkg/sdk"
)

// Version is overridden at build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	switch os.Args[1] {
	case "version":
		fmt.Printf("aegispay-cli %s\n", Version)
	case "health":
		runHealth(os.Args[2:])
	case "ready":
		runReady(os.Args[2:])
	case "accounts":
		runAccounts(os.Args[2:])
	case "pay":
		runPay(os.Args[2:])
	case "payment":
		runGetPayment(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `AegisPay Merchant CLI (distributable CRA product component)

Authentication:
  Set AEGISPAY_TOKEN in the environment or pass --token-file <path>.
  (Passing raw tokens as CLI arguments is intentionally unsupported to avoid ps/history leaks.)

Usage:
  aegispay-cli version
  aegispay-cli health   [--url http://127.0.0.1:8080]
  aegispay-cli ready    [--url http://127.0.0.1:8080]
  aegispay-cli accounts [--url http://127.0.0.1:8080] [--token-file <path>]
  aegispay-cli pay      --from <uuid> --to <uuid> --amount <cents> --idempotency-key <key> [--currency EUR] [--ref "..."]
  aegispay-cli payment  --id <uuid> [--url http://127.0.0.1:8080] [--token-file <path>]`)
}

func loadToken(tokenFile string) string {
	if path := strings.TrimSpace(tokenFile); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			fatalf(1, "failed to read --token-file %s: %v", path, err)
		}
		return strings.TrimSpace(string(raw))
	}
	return strings.TrimSpace(os.Getenv("AEGISPAY_TOKEN"))
}

func newClient(baseURL, tokenFile string, requireToken bool) *sdk.Client {
	if baseURL == "" {
		baseURL = os.Getenv("AEGISPAY_URL")
	}
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8080"
	}
	token := ""
	if requireToken {
		token = loadToken(tokenFile)
		if token == "" {
			fatalf(1, "missing authentication token: set AEGISPAY_TOKEN or pass --token-file")
		}
	}
	c, err := sdk.NewClient(baseURL, token, nil)
	if err != nil {
		fatalf(1, "client configuration error: %v", err)
	}
	return c
}

func runHealth(args []string) {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := newClient(*url, "", false).Health(ctx); err != nil {
		fatalf(1, "health check failed: %v", err)
	}
	fmt.Println("status: ok")
}

func runReady(args []string) {
	fs := flag.NewFlagSet("ready", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := newClient(*url, "", false).Ready(ctx); err != nil {
		fatalf(1, "readiness check failed: %v", err)
	}
	fmt.Println("status: ready")
}

func runAccounts(args []string) {
	fs := flag.NewFlagSet("accounts", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	tokenFile := fs.String("token-file", "", "Path to file containing Bearer JWT")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	accounts, err := newClient(*url, *tokenFile, true).ListAccounts(ctx)
	if err != nil {
		fatalf(1, "list accounts failed: %v", err)
	}
	printJSON(accounts)
}

func runPay(args []string) {
	fs := flag.NewFlagSet("pay", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	tokenFile := fs.String("token-file", "", "Path to file containing Bearer JWT")
	fromStr := fs.String("from", "", "Source account UUID (owned by merchant)")
	toStr := fs.String("to", "", "Destination account UUID (owned by merchant)")
	amount := fs.Int64("amount", 0, "Amount in integer minor units (cents)")
	currency := fs.String("currency", "EUR", "3-letter ISO currency code")
	ref := fs.String("ref", "", "Optional payment reference (max 128 chars)")
	idemKey := fs.String("idempotency-key", "", "REQUIRED Idempotency-Key reused safely on retries")
	_ = fs.Parse(args)

	key := strings.TrimSpace(*idemKey)
	if key == "" {
		fatalf(1, "--idempotency-key is required so retries after uncertain network failures never double-charge")
	}

	fromID, err := uuid.Parse(*fromStr)
	if err != nil {
		fatalf(1, "invalid --from UUID: %v", err)
	}
	toID, err := uuid.Parse(*toStr)
	if err != nil {
		fatalf(1, "invalid --to UUID: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := newClient(*url, *tokenFile, true).CreatePayment(ctx, key, sdk.CreatePaymentRequest{
		SourceAccountID:      fromID,
		DestinationAccountID: toID,
		AmountCents:          *amount,
		Currency:             *currency,
		Reference:            *ref,
	})
	if err != nil {
		var apiErr *sdk.APIError
		if errors.As(err, &apiErr) {
			fatalf(1, "payment rejected by API: %v", apiErr)
		}
		// Exit code 2 distinguishes uncertain transport/timeout outcome from an explicit rejection.
		fatalf(2, "payment outcome UNKNOWN (transport/timeout error: %v) — retry safely with the exact same --idempotency-key %q", err, key)
	}
	printJSON(res)
}

func runGetPayment(args []string) {
	fs := flag.NewFlagSet("payment", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	tokenFile := fs.String("token-file", "", "Path to file containing Bearer JWT")
	idStr := fs.String("id", "", "Payment UUID")
	_ = fs.Parse(args)

	paymentID, err := uuid.Parse(*idStr)
	if err != nil {
		fatalf(1, "invalid --id UUID: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	payment, err := newClient(*url, *tokenFile, true).GetPayment(ctx, paymentID)
	if err != nil {
		fatalf(1, "get payment failed: %v", err)
	}
	printJSON(payment)
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func fatalf(code int, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(code)
}
