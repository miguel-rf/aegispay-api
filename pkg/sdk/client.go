package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInsecureTransport  = errors.New("insecure http:// URLs are only allowed for localhost/loopback; use https://")
	ErrRedirectBlocked    = errors.New("HTTP redirects are disabled by default to protect bearer tokens and payment semantics")
	ErrIncompleteResponse = errors.New("incomplete or truncated payment response from server; outcome is uncertain")
)

// APIError represents a structured error response returned by AegisPay.
type APIError struct {
	StatusCode int
	Code       string `json:"error"`
	Message    string `json:"message"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("aegispay api error (status %d, code %s): %s", e.StatusCode, e.Code, e.Message)
}

// IsDefinitiveRejection reports whether the server returned a 4xx client/business rejection
// where the payment was definitively not posted (except 408/429 which may warrant careful retry).
func (e *APIError) IsDefinitiveRejection() bool {
	return e.StatusCode >= 400 && e.StatusCode < 500 &&
		e.StatusCode != http.StatusRequestTimeout &&
		e.StatusCode != http.StatusTooManyRequests
}

// Account represents a merchant account returned by GET /v1/accounts.
type Account struct {
	ID           uuid.UUID `json:"id"`
	MerchantID   string    `json:"merchant_id"`
	AccountType  string    `json:"account_type"`
	Currency     string    `json:"currency"`
	BalanceCents int64     `json:"balance_cents"`
	CreatedAt    time.Time `json:"created_at"`
}

// CreatePaymentRequest holds the parameters required to post a payment.
type CreatePaymentRequest struct {
	SourceAccountID      uuid.UUID `json:"source_account_id"`
	DestinationAccountID uuid.UUID `json:"destination_account_id"`
	AmountCents          int64     `json:"amount_cents"`
	Currency             string    `json:"currency"`
	Reference            string    `json:"reference,omitempty"`
}

// Payment represents a posted payment resource.
type Payment struct {
	ID                   uuid.UUID `json:"id"`
	MerchantID           string    `json:"merchant_id"`
	IdempotencyKey       string    `json:"idempotency_key"`
	SourceAccountID      uuid.UUID `json:"source_account_id"`
	DestinationAccountID uuid.UUID `json:"destination_account_id"`
	AmountCents          int64     `json:"amount_cents"`
	Currency             string    `json:"currency"`
	Status               string    `json:"status"`
	Reference            string    `json:"reference,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
}

// PaymentResponse wraps a Payment along with whether the API served an idempotent replay.
type PaymentResponse struct {
	Payment  Payment
	Replayed bool
}

// Client is the official merchant Go SDK for interacting with AegisPay.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// NewClient creates an authenticated SDK client enforcing HTTPS outside loopback and blocking redirects.
func NewClient(baseURL, bearerToken string, httpClient *http.Client) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("baseURL is required")
	}

	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" {
		return nil, errors.New("baseURL must be a valid absolute URL")
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("baseURL must not include userinfo, query parameters, or fragments")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		// Always permitted.
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return nil, ErrInsecureTransport
		}
	default:
		return nil, fmt.Errorf("unsupported URL scheme %q: use https", parsed.Scheme)
	}

	// Clone client so we enforce CheckRedirect without mutating a caller-supplied *http.Client.
	var cloned http.Client
	if httpClient == nil {
		cloned = http.Client{Timeout: 10 * time.Second}
	} else {
		cloned = *httpClient
	}
	cloned.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return ErrRedirectBlocked
	}

	return &Client{
		baseURL:    baseURL,
		token:      strings.TrimSpace(bearerToken),
		httpClient: &cloned,
	}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Health calls GET /healthz.
func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp)
	}
	return nil
}

// Ready calls GET /readyz.
func (c *Client) Ready(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp)
	}
	return nil
}

// ListAccounts calls GET /v1/accounts for the authenticated merchant.
func (c *Client) ListAccounts(ctx context.Context) ([]Account, error) {
	req, err := c.newAuthRequest(ctx, http.MethodGet, "/v1/accounts", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}

	var body struct {
		Accounts []Account `json:"accounts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	return body.Accounts, nil
}

// CreatePayment calls POST /v1/payments with a mandatory Idempotency-Key header.
func (c *Client) CreatePayment(ctx context.Context, idempotencyKey string, payload CreatePaymentRequest) (*PaymentResponse, error) {
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if idempotencyKey == "" {
		return nil, errors.New("idempotencyKey is required")
	}

	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := c.newAuthRequest(ctx, http.MethodPost, "/v1/payments", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}

	var payment Payment
	if err := json.NewDecoder(resp.Body).Decode(&payment); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrIncompleteResponse, err)
	}
	if payment.ID == uuid.Nil || payment.Status == "" || payment.AmountCents <= 0 {
		return nil, ErrIncompleteResponse
	}
	return &PaymentResponse{
		Payment:  payment,
		Replayed: resp.Header.Get("Idempotent-Replayed") == "true",
	}, nil
}

// GetPayment calls GET /v1/payments/{id} for the authenticated merchant.
func (c *Client) GetPayment(ctx context.Context, paymentID uuid.UUID) (*Payment, error) {
	req, err := c.newAuthRequest(ctx, http.MethodGet, "/v1/payments/"+paymentID.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}

	var payment Payment
	if err := json.NewDecoder(resp.Body).Decode(&payment); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrIncompleteResponse, err)
	}
	if payment.ID == uuid.Nil || payment.Status == "" {
		return nil, ErrIncompleteResponse
	}
	return &payment, nil
}

func (c *Client) newAuthRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func decodeAPIError(resp *http.Response) error {
	apiErr := &APIError{StatusCode: resp.StatusCode}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(apiErr)
	if apiErr.Code == "" {
		apiErr.Code = http.StatusText(resp.StatusCode)
	}
	return apiErr
}
