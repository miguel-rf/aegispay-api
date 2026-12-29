package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/miguel-rf/aegispay-api/pkg/sdk"
	"github.com/google/uuid"
)

// Version is overridden at build time via -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	subcmd := os.Args[1]
	switch subcmd {
	case "version":
		fmt.Printf("aegispay-cli %s\n", Version)
		return
	case "health":
		runHealth(os.Args[2:])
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

Usage:
  aegispay-cli version
  aegispay-cli health   [--url http://localhost:8080]
  aegispay-cli accounts [--url http://localhost:8080] [--token $AEGISPAY_TOKEN]
  aegispay-cli pay      --from <uuid> --to <uuid> --amount <cents> [--currency EUR] [--ref "..."] [--idempotency-key <key>]
  aegispay-cli payment  --id <uuid> [--url http://localhost:8080] [--token $AEGISPAY_TOKEN]`)
}

func newClient(baseURL, token string) *sdk.Client {
	if baseURL == "" {
		baseURL = os.Getenv("AEGISPAY_URL")
	}
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	if token == "" {
		token = os.Getenv("AEGISPAY_TOKEN")
	}
	c, err := sdk.NewClient(baseURL, token, nil)
	if err != nil {
		fatalf("client configuration error: %v", err)
	}
	return c
}

func runHealth(args []string) {
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := newClient(*url, "")
	if err := client.Health(ctx); err != nil {
		fatalf("health check failed: %v", err)
	}
	fmt.Println("status: ok")
}

func runAccounts(args []string) {
	fs := flag.NewFlagSet("accounts", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	token := fs.String("token", "", "Merchant Bearer JWT (or AEGISPAY_TOKEN)")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	accounts, err := newClient(*url, *token).ListAccounts(ctx)
	if err != nil {
		fatalf("list accounts failed: %v", err)
	}
	printJSON(accounts)
}

func runPay(args []string) {
	fs := flag.NewFlagSet("pay", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	token := fs.String("token", "", "Merchant Bearer JWT (or AEGISPAY_TOKEN)")
	fromStr := fs.String("from", "", "Source account UUID")
	toStr := fs.String("to", "", "Destination account UUID")
	amount := fs.Int64("amount", 0, "Amount in integer minor units (cents)")
	currency := fs.String("currency", "EUR", "3-letter ISO currency code")
	ref := fs.String("ref", "", "Optional payment reference")
	idemKey := fs.String("idempotency-key", "", "Idempotency-Key (auto-generated UUID if omitted)")
	_ = fs.Parse(args)

	fromID, err := uuid.Parse(*fromStr)
	if err != nil {
		fatalf("invalid --from UUID: %v", err)
	}
	toID, err := uuid.Parse(*toStr)
	if err != nil {
		fatalf("invalid --to UUID: %v", err)
	}
	key := *idemKey
	if key == "" {
		key = uuid.NewString()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := newClient(*url, *token).CreatePayment(ctx, key, sdk.CreatePaymentRequest{
		SourceAccountID:      fromID,
		DestinationAccountID: toID,
		AmountCents:          *amount,
		Currency:             *currency,
		Reference:            *ref,
	})
	if err != nil {
		fatalf("payment failed: %v", err)
	}
	printJSON(res)
}

func runGetPayment(args []string) {
	fs := flag.NewFlagSet("payment", flag.ExitOnError)
	url := fs.String("url", "", "AegisPay API base URL")
	token := fs.String("token", "", "Merchant Bearer JWT (or AEGISPAY_TOKEN)")
	idStr := fs.String("id", "", "Payment UUID")
	_ = fs.Parse(args)

	paymentID, err := uuid.Parse(*idStr)
	if err != nil {
		fatalf("invalid --id UUID: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	payment, err := newClient(*url, *token).GetPayment(ctx, paymentID)
	if err != nil {
		fatalf("get payment failed: %v", err)
	}
	printJSON(payment)
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
