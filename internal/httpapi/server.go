package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
	"github.com/google/uuid"
)

const (
	MaxRequestBodyBytes     = 1 << 20 // 1 MiB
	HeaderIdempotencyKey    = "Idempotency-Key"
	HeaderIdempotentReplay  = "Idempotent-Replayed"
)

// Server wires HTTP handlers, security headers, and JWT authentication over a ledger.Store.
type Server struct {
	store  ledger.Store
	auth   *auth.Authenticator
	logger *slog.Logger
	mux    *http.ServeMux
}

// NewServer constructs a hardened HTTP handler for the AegisPay API.
func NewServer(store ledger.Store, authenticator *auth.Authenticator, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		store:  store,
		auth:   authenticator,
		logger: logger,
		mux:    http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

// Handler returns the root http.Handler with defensive security headers applied.
func (s *Server) Handler() http.Handler {
	return s.securityHeaders(s.mux)
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)

	s.mux.Handle("GET /v1/accounts", s.requireAuth(http.HandlerFunc(s.handleListAccounts)))
	s.mux.Handle("POST /v1/payments", s.requireAuth(http.HandlerFunc(s.handleCreatePayment)))
	s.mux.Handle("GET /v1/payments/{id}", s.requireAuth(http.HandlerFunc(s.handleGetPayment)))
	s.mux.Handle("GET /v1/audit-events", s.requireAuth(http.HandlerFunc(s.handleListAuditEvents)))
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawToken, err := auth.ExtractBearerToken(r.Header.Get("Authorization"))
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "valid bearer token required")
			return
		}
		claims, err := s.auth.VerifyToken(rawToken)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}
		ctx := auth.ContextWithMerchantID(r.Context(), claims.MerchantID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		s.logger.Error("readiness check failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "not_ready", "database unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	merchantID, ok := auth.MerchantIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing merchant identity")
		return
	}
	accounts, err := s.store.ListAccounts(r.Context(), merchantID)
	if err != nil {
		s.logger.Error("list accounts failed", "merchant_id", merchantID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "unable to retrieve accounts")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

func (s *Server) handleCreatePayment(w http.ResponseWriter, r *http.Request) {
	merchantID, ok := auth.MerchantIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing merchant identity")
		return
	}

	idempotencyKey := strings.TrimSpace(r.Header.Get(HeaderIdempotencyKey))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req ledger.CreatePaymentRequest
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "malformed or unexpected JSON fields")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return
	}

	res, err := s.store.CreatePayment(r.Context(), merchantID, idempotencyKey, req)
	if err != nil {
		s.handleDomainError(w, merchantID, err)
		return
	}

	if res.Replayed {
		w.Header().Set(HeaderIdempotentReplay, "true")
		writeJSON(w, http.StatusOK, res.Payment)
		return
	}

	s.logger.Info("payment posted",
		"merchant_id", merchantID,
		"payment_id", res.Payment.ID.String(),
		"amount_cents", res.Payment.AmountCents,
		"currency", res.Payment.Currency,
	)
	writeJSON(w, http.StatusCreated, res.Payment)
}

func (s *Server) handleGetPayment(w http.ResponseWriter, r *http.Request) {
	merchantID, ok := auth.MerchantIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing merchant identity")
		return
	}

	paymentID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "payment id must be a valid UUID")
		return
	}

	payment, err := s.store.GetPayment(r.Context(), merchantID, paymentID)
	if err != nil {
		s.handleDomainError(w, merchantID, err)
		return
	}
	writeJSON(w, http.StatusOK, payment)
}

func (s *Server) handleListAuditEvents(w http.ResponseWriter, r *http.Request) {
	merchantID, ok := auth.MerchantIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing merchant identity")
		return
	}

	events, err := s.store.ListAuditEvents(r.Context(), merchantID)
	if err != nil {
		s.logger.Error("list audit events failed", "merchant_id", merchantID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "unable to retrieve audit events")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"audit_events": events})
}

func (s *Server) handleDomainError(w http.ResponseWriter, merchantID string, err error) {
	switch {
	case errors.Is(err, ledger.ErrMissingIdempotencyKey):
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", err.Error())
	case errors.Is(err, ledger.ErrInvalidAmount),
		errors.Is(err, ledger.ErrInvalidCurrency),
		errors.Is(err, ledger.ErrCurrencyMismatch),
		errors.Is(err, ledger.ErrSameAccount):
		writeError(w, http.StatusBadRequest, "invalid_payment_request", err.Error())
	case errors.Is(err, ledger.ErrIdempotencyConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, ledger.ErrInsufficientFunds):
		writeError(w, http.StatusUnprocessableEntity, "insufficient_funds", err.Error())
	case errors.Is(err, ledger.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "resource not found")
	default:
		s.logger.Error("unexpected ledger error", "merchant_id", merchantID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"message": message,
	})
}
