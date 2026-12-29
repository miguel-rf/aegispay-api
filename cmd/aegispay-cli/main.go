package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/miguel-rf/aegispay-api/pkg/sdk"
)

const (
	exitOK        = 0
	exitRejected  = 1
	exitUsage     = 2
	exitUncertain = 3
)

// Version is overridden at build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) < 1 {
		usage()
		return exitUsage
	}

	switch args[0] {
	case "version":
		fmt.Printf("aegispay-cli %s\n", Version)
		return exitOK
	case "health":
		return runHealth(args[1:])
	case "ready":
		return runReady(args[1:])
	case "accounts":
		return runAccounts(args[1:])
	case "pay":
		return runPay(args[1:])
	case "payment":
		return runGetPayment(args[1:])
	default:
		usage()
		return exitUsage
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `AegisPay Merchant CLI (distributable CRA product component)

Authentication:
  Set AEGISPAY_TOKEN in the environment or pass --token-file <path>.
  (Passing raw tokens as CLI arguments is intentionally unsupported to avoid ps/history leaks.)

Exit codes:
  0  Success
  1  Definitive 4xx API rejection (payment was NOT posted; check 409 conflicts before changing key)
  2  CLI usage / flag error
  3  UNCERTAIN outcome (5xx, timeout, network error, or truncated response) — retry safely with the SAME --idempotency-key

Usage:
  aegispay-cli version
  aegispay-cli health   [--url http://127.0.0.1:8080]
  aegispay-cli ready    [--url http://127.0.0.1:8080]
  aegispay-cli accounts [--url http://127.0.0.1:8080] [--token-file <path>]
  aegispay-cli pay      --from <uuid> --to <uuid> --amount <cents> --idempotency-key <key> [--currency EUR] [--ref "..."]
  aegispay-cli payment  --id <uuid> [--url http://127.0.0.1:8080] [--token-file <path>]`)
}

func loadToken(tokenFile string) (string, error) {
	if path := strings.TrimSpace(tokenFile); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("failed to read --token-file %s: %w", path, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	return strings.TrimSpace(os.Getenv("AEGISPAY_TOKEN")), nil
}

func newClient(baseURL, tokenFile string, requireToken bool) (*sdk.Client, error) {
	if baseURL == "" {
		baseURL = os.Getenv("AEGISPAY_URL")
	}
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8080"
	}
	token := ""
	if requireToken {
		var err error
		token, err = loadToken(tokenFile)
		if err != nil {
			return nil, err
		}
		if token == "" {
			return nil, errors.New("missing authentication token: set AEGISPAY_TOKEN or pass --token-file")
		}
	}
	return sdk.NewClient(baseURL, token, nil)
}

func runHealth(args []string) int {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := newClient(*url, "", false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitUsage
	}
	if err := client.Health(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "error: health check failed: %v\n", err)
		return exitRejected
	}
	fmt.Println("status: ok")
	return exitOK
}

func runReady(args []string) int {
	fs := flag.NewFlagSet("ready", flag.ContinueOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := newClient(*url, "", false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitUsage
	}
	if err := client.Ready(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "error: readiness check failed: %v\n", err)
		return exitRejected
	}
	fmt.Println("status: ready")
	return exitOK
}

func runAccounts(args []string) int {
	fs := flag.NewFlagSet("accounts", flag.ContinueOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	tokenFile := fs.String("token-file", "", "Path to file containing Bearer JWT")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := newClient(*url, *tokenFile, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitUsage
	}
	accounts, err := client.ListAccounts(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: list accounts failed: %v\n", err)
		return exitRejected
	}
	printJSON(accounts)
	return exitOK
}

func runPay(args []string) int {
	fs := flag.NewFlagSet("pay", flag.ContinueOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	tokenFile := fs.String("token-file", "", "Path to file containing Bearer JWT")
	fromStr := fs.String("from", "", "Source account UUID (owned by merchant)")
	toStr := fs.String("to", "", "Destination account UUID (owned by merchant)")
	amount := fs.Int64("amount", 0, "Amount in integer minor units (cents)")
	currency := fs.String("currency", "EUR", "3-letter ISO currency code")
	ref := fs.String("ref", "", "Optional payment reference (max 128 chars)")
	idemKey := fs.String("idempotency-key", "", "REQUIRED Idempotency-Key reused safely on retries")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	key := strings.TrimSpace(*idemKey)
	if key == "" {
		fmt.Fprintln(os.Stderr, "error: --idempotency-key is required so retries after uncertain failures never double-charge")
		return exitUsage
	}

	fromID, err := uuid.Parse(*fromStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid --from UUID: %v\n", err)
		return exitUsage
	}
	toID, err := uuid.Parse(*toStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid --to UUID: %v\n", err)
		return exitUsage
	}

	client, err := newClient(*url, *tokenFile, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := client.CreatePayment(ctx, key, sdk.CreatePaymentRequest{
		SourceAccountID:      fromID,
		DestinationAccountID: toID,
		AmountCents:          *amount,
		Currency:             *currency,
		Reference:            *ref,
	})
	if err != nil {
		return classifyPaymentError(err, key)
	}
	printJSON(res)
	return exitOK
}

// classifyPaymentError separates definitive 4xx rejections (exit 1) from uncertain 5xx/408/429/network/truncated outcomes (exit 3).
func classifyPaymentError(err error, idempotencyKey string) int {
	var apiErr *sdk.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusConflict {
			fmt.Fprintf(os.Stderr, "error: idempotency conflict (409): key %q was already used with different payment parameters — inspect the original payment before issuing a new key (%v)\n", idempotencyKey, apiErr)
			return exitRejected
		}
		if apiErr.IsDefinitiveRejection() {
			fmt.Fprintf(os.Stderr, "error: payment rejected by API (%d %s): %s\n", apiErr.StatusCode, apiErr.Code, apiErr.Message)
			return exitRejected
		}
		fmt.Fprintf(os.Stderr, "error: payment outcome UNKNOWN (HTTP %d: %v) — keep and retry with the EXACT same --idempotency-key %q\n", apiErr.StatusCode, apiErr, idempotencyKey)
		return exitUncertain
	}

	fmt.Fprintf(os.Stderr, "error: payment outcome UNKNOWN (%v) — keep and retry with the EXACT same --idempotency-key %q\n", err, idempotencyKey)
	return exitUncertain
}

func runGetPayment(args []string) int {
	fs := flag.NewFlagSet("payment", flag.ContinueOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	tokenFile := fs.String("token-file", "", "Path to file containing Bearer JWT")
	idStr := fs.String("id", "", "Payment UUID")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	paymentID, err := uuid.Parse(*idStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid --id UUID: %v\n", err)
		return exitUsage
	}

	client, err := newClient(*url, *tokenFile, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	payment, err := client.GetPayment(ctx, paymentID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: get payment failed: %v\n", err)
		return exitRejected
	}
	printJSON(payment)
	return exitOK
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
