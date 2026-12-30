package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/miguel-rf/aegispay-api/internal/auth"
	"github.com/miguel-rf/aegispay-api/internal/ledger"
)

const (
	MaxRequestBodyBytes                   = 1 << 20 // 1 MiB
	HeaderIdempotencyKey                  = "Idempotency-Key"
	HeaderIdempotentReplay                = "Idempotent-Replayed"
	DefaultMaxConcurrentWritesPerMerchant = 4
	DefaultMaxConcurrentReadsPerMerchant  = 4
	DefaultMaxConcurrentPerMerchant       = DefaultMaxConcurrentWritesPerMerchant

	readyzTimeout    = 3 * time.Second
	readQueryTimeout = 5 * time.Second
	paymentTimeout   = 8 * time.Second
)

// Server wires HTTP handlers, security headers, per-merchant fairness limiting, security logging, and JWT auth.
type Server struct {
	store               ledger.Store
	auth                *auth.Authenticator
	logger              *slog.Logger
	mux                 *http.ServeMux
	maxConcurrentWrites int
	maxConcurrentReads  int

	inFlightMu     sync.Mutex
	inFlightWrites map[string]int
	inFlightReads  map[string]int
}

// NewServer constructs a hardened HTTP handler for the AegisPay API.
func NewServer(store ledger.Store, authenticator *auth.Authenticator, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		store:               store,
		auth:                authenticator,
		logger:              logger,
		mux:                 http.NewServeMux(),
		maxConcurrentWrites: DefaultMaxConcurrentWritesPerMerchant,
		maxConcurrentReads:  DefaultMaxConcurrentReadsPerMerchant,
		inFlightWrites:      make(map[string]int),
		inFlightReads:       make(map[string]int),
	}
	s.registerRoutes()
	return s
}

// SetMaxConcurrentPerMerchant overrides both per-merchant read and write concurrency limits (primarily for tests/tuning).
func (s *Server) SetMaxConcurrentPerMerchant(n int) {
	if n > 0 {
		s.inFlightMu.Lock()
		s.maxConcurrentWrites = n
		s.maxConcurrentReads = n
		s.inFlightMu.Unlock()
	}
}

// SetMaxConcurrentLimits overrides per-merchant write and read concurrency limits independently.
func (s *Server) SetMaxConcurrentLimits(writes, reads int) {
	s.inFlightMu.Lock()
	if writes > 0 {
		s.maxConcurrentWrites = writes
	}
	if reads > 0 {
		s.maxConcurrentReads = reads
	}
	s.inFlightMu.Unlock()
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

func isWriteMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead
}

func (s *Server) acquireMerchantSlot(merchantID string, isWrite bool) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if isWrite {
		if s.inFlightWrites[merchantID] >= s.maxConcurrentWrites {
			return false
		}
		s.inFlightWrites[merchantID]++
		return true
	}
	if s.inFlightReads[merchantID] >= s.maxConcurrentReads {
		return false
	}
	s.inFlightReads[merchantID]++
	return true
}

func (s *Server) releaseMerchantSlot(merchantID string, isWrite bool) {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	bucket := s.inFlightReads
	if isWrite {
		bucket = s.inFlightWrites
	}
	if cur := bucket[merchantID]; cur <= 1 {
		delete(bucket, merchantID)
	} else {
		bucket[merchantID] = cur - 1
	}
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
			s.logger.Warn("security.auth_failed",
				"reason", "missing_bearer_header",
				"method", r.Method,
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr,
			)
			writeError(w, http.StatusUnauthorized, "unauthorized", "valid bearer token required")
			return
		}
		claims, err := s.auth.VerifyToken(rawToken)
		if err != nil {
			s.logger.Warn("security.auth_failed",
				"reason", "invalid_or_expired_token",
				"method", r.Method,
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr,
			)
			writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or expired token")
			return
		}
		isWrite := isWriteMethod(r.Method)
		if !s.acquireMerchantSlot(claims.MerchantID, isWrite) {
			bucket := "read"
			if isWrite {
				bucket = "write"
			}
			s.logger.Warn("security.rate_limited",
				"merchant_id", claims.MerchantID,
				"bucket", bucket,
				"method", r.Method,
				"path", r.URL.Path,
				"remote_addr", r.RemoteAddr,
			)
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "too_many_requests", "too many concurrent requests for merchant")
			return
		}
		defer s.releaseMerchantSlot(claims.MerchantID, isWrite)

		ctx := auth.ContextWithMerchantID(r.Context(), claims.MerchantID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyzTimeout)
	defer cancel()

	if err := s.store.Ping(ctx); err != nil {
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

	ctx, cancel := context.WithTimeout(r.Context(), readQueryTimeout)
	defer cancel()

	accounts, err := s.store.ListAccounts(ctx, merchantID)
	if err != nil {
		s.handleDomainError(w, r, merchantID, err)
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

	// Single end-to-end budget covering body parsing and DB transaction.
	ctx, cancel := context.WithTimeout(r.Context(), paymentTimeout)
	defer cancel()

	idempotencyKey, err := ledger.ValidateIdempotencyKey(r.Header.Get(HeaderIdempotencyKey))
	if err != nil {
		s.handleDomainError(w, r, merchantID, err)
		return
	}

	if r.ContentLength > MaxRequestBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req ledger.CreatePaymentRequest
	if err := dec.Decode(&req); err != nil {
		writeDecodeError(w, err)
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return
	}

	res, err := s.store.CreatePayment(ctx, merchantID, idempotencyKey, req)
	if err != nil {
		s.handleDomainError(w, r, merchantID, err)
		return
	}

	if res.Replayed {
		w.Header().Set(HeaderIdempotentReplay, "true")
		writeJSON(w, http.StatusOK, res.Payment)
		return
	}

	s.logger.Info("payment.posted",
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

	ctx, cancel := context.WithTimeout(r.Context(), readQueryTimeout)
	defer cancel()

	payment, err := s.store.GetPayment(ctx, merchantID, paymentID)
	if err != nil {
		s.handleDomainError(w, r, merchantID, err)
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

	limit := ledger.DefaultAuditLimit
	offset := 0
	q := r.URL.Query()
	if rawLimit := q.Get("limit"); rawLimit != "" {
		v, err := strconv.Atoi(rawLimit)
		if err != nil || v <= 0 || v > ledger.MaxAuditLimit {
			writeError(w, http.StatusBadRequest, "invalid_pagination", "limit must be an integer between 1 and 200")
			return
		}
		limit = v
	}
	if rawOffset := q.Get("offset"); rawOffset != "" {
		v, err := strconv.Atoi(rawOffset)
		if err != nil || v < 0 {
			writeError(w, http.StatusBadRequest, "invalid_pagination", "offset must be a non-negative integer")
			return
		}
		offset = v
	}

	ctx, cancel := context.WithTimeout(r.Context(), readQueryTimeout)
	defer cancel()

	events, err := s.store.ListAuditEvents(ctx, merchantID, limit, offset)
	if err != nil {
		s.handleDomainError(w, r, merchantID, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"audit_events": events,
		"limit":        limit,
		"offset":       offset,
	})
}

func (s *Server) handleDomainError(w http.ResponseWriter, r *http.Request, merchantID string, err error) {
	switch {
	case errors.Is(err, ledger.ErrMissingIdempotencyKey):
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", err.Error())
	case errors.Is(err, ledger.ErrInvalidIdempotencyKey):
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", err.Error())
	case errors.Is(err, ledger.ErrInvalidReference):
		writeError(w, http.StatusBadRequest, "invalid_reference", err.Error())
	case errors.Is(err, ledger.ErrInvalidAmount),
		errors.Is(err, ledger.ErrInvalidCurrency),
		errors.Is(err, ledger.ErrCurrencyMismatch),
		errors.Is(err, ledger.ErrSameAccount):
		writeError(w, http.StatusBadRequest, "invalid_payment_request", err.Error())
	case errors.Is(err, ledger.ErrIdempotencyConflict):
		s.logger.Warn("security.idempotency_conflict",
			"merchant_id", merchantID,
			"method", r.Method,
			"path", r.URL.Path,
			"remote_addr", r.RemoteAddr,
		)
		writeError(w, http.StatusConflict, "idempotency_conflict", err.Error())
	case errors.Is(err, ledger.ErrInsufficientFunds):
		writeError(w, http.StatusUnprocessableEntity, "insufficient_funds", err.Error())
	case errors.Is(err, ledger.ErrNotFound):
		s.logger.Warn("security.access_not_found_or_denied",
			"merchant_id", merchantID,
			"method", r.Method,
			"path", r.URL.Path,
			"remote_addr", r.RemoteAddr,
		)
		writeError(w, http.StatusNotFound, "not_found", "resource not found")
	case isTemporaryContention(err):
		s.logger.Warn("service.temporary_contention",
			"merchant_id", merchantID,
			"method", r.Method,
			"path", r.URL.Path,
			"error", err,
		)
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "service_busy", "service temporarily busy; retry safely with the same Idempotency-Key")
	default:
		s.logger.Error("unexpected ledger error", "merchant_id", merchantID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

func isTemporaryContention(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// 55P03 = lock_not_available (lock_timeout), 57014 = query_canceled (statement_timeout), 53300 = too_many_connections
		switch pgErr.Code {
		case "55P03", "57014", "53300":
			return true
		}
	}
	return false
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_json", "malformed or unexpected JSON fields")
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
