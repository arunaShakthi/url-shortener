package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"url-shortener/internal/config"
	"url-shortener/internal/ratelimit"
)

type contextKey string

const (
	requestIDKey contextKey = "request_id"
	apiKeyIDKey  contextKey = "api_key_id"
	apiLimitKey  contextKey = "api_limit"
	apiBurstKey  contextKey = "api_burst"
)

// Prometheus Metrics definitions
var (
	httpRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "Total number of HTTP requests processed",
		},
		[]string{"path", "method", "status"},
	)
	httpRequestDuration = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Latency of HTTP requests in seconds",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"path", "method"},
	)
)

func NewRouter(cfg *config.Config, db Storer, rl ratelimit.RateLimiter, h *Handler) http.Handler {
	mux := http.NewServeMux()

	// Register routes using Go 1.22+ wildcard patterns
	mux.HandleFunc("POST /api/v1/shorten", h.Shorten)
	mux.HandleFunc("GET /{code}", h.Redirect)
	mux.HandleFunc("GET /api/v1/stats/{code}", h.GetStats)
	mux.HandleFunc("DELETE /api/v1/links/{code}", h.Delete)
	mux.HandleFunc("GET /api/v1/health", h.Health)
	mux.Handle("GET /api/v1/metrics", promhttp.Handler())

	// Apply Middlewares in correct order (request outer to inner)
	var handler http.Handler = mux
	handler = RateLimiterMiddleware(cfg, rl)(handler)
	handler = AuthMiddleware(db)(handler)
	handler = LoggingMiddleware()(handler)
	handler = RequestIDMiddleware()(handler)

	return handler
}

var requestCounter uint64

// RequestIDMiddleware injects a request-id into the context of each request
func RequestIDMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqID := r.Header.Get("X-Request-ID")
			if reqID == "" {
				reqID = fmt.Sprintf("req-%d", atomic.AddUint64(&requestCounter, 1))
			}
			ctx := context.WithValue(r.Context(), requestIDKey, reqID)
			w.Header().Set("X-Request-ID", reqID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// custom response writer to capture HTTP status codes
type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// LoggingMiddleware logs request telemetry using structured slog
func LoggingMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			reqID := ""
			if val := r.Context().Value(requestIDKey); val != nil {
				reqID = val.(string)
			}

			rw := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			next.ServeHTTP(rw, r)

			duration := time.Since(start)

			pathPattern := r.Pattern
			if pathPattern == "" {
				pathPattern = r.URL.Path
			}
			httpRequestsTotal.WithLabelValues(pathPattern, r.Method, fmt.Sprintf("%d", rw.statusCode)).Inc()
			httpRequestDuration.WithLabelValues(pathPattern, r.Method).Observe(duration.Seconds())

			slog.Info("HTTP Request",
				"request_id", reqID,
				"method", r.Method,
				"path", r.URL.Path,
				"status", rw.statusCode,
				"duration_ms", duration.Milliseconds(),
				"remote_addr", r.RemoteAddr,
				"user_agent", r.UserAgent(),
			)
		})
	}
}

// AuthMiddleware performs basic programmatic API key check
func AuthMiddleware(dbClient Storer) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			apiKey := r.Header.Get("X-API-Key")
			if apiKey == "" {
				next.ServeHTTP(w, r)
				return
			}

			hasher := sha256.New()
			hasher.Write([]byte(apiKey))
			keyHash := hex.EncodeToString(hasher.Sum(nil))

			id, rateLimit, rateBurst, err := dbClient.GetAPIKey(r.Context(), keyHash)
			if errors.Is(err, ErrKeyNotFound) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"Invalid API Key"}`))
				return
			} else if err != nil {
				slog.Error("Database auth error", "error", err)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"Internal Server Error"}`))
				return
			}

			ctx := context.WithValue(r.Context(), apiKeyIDKey, id)
			ctx = context.WithValue(ctx, apiLimitKey, rateLimit)
			ctx = context.WithValue(ctx, apiBurstKey, rateBurst)

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RateLimiterMiddleware limits requests based on client IP or API Key
func RateLimiterMiddleware(cfg *config.Config, rl ratelimit.RateLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var limit int
			var burst int
			var identifier string

			if apiKeyID := r.Context().Value(apiKeyIDKey); apiKeyID != nil {
				identifier = fmt.Sprintf("apikey:%d", apiKeyID.(int64))
				if lVal := r.Context().Value(apiLimitKey); lVal != nil {
					limit = lVal.(int)
					burst = r.Context().Value(apiBurstKey).(int)
				} else {
					limit = cfg.RateLimitAPIKeyLimit
					burst = cfg.RateLimitAPIKeyBurst
				}
			} else {
				clientIP := getClientIP(r)
				identifier = fmt.Sprintf("ip:%s", clientIP)
				limit = cfg.RateLimitIPLimit
				burst = cfg.RateLimitIPBurst
			}

			if r.URL.Path == "/api/v1/health" || r.URL.Path == "/api/v1/metrics" {
				next.ServeHTTP(w, r)
				return
			}

			allowed, wait, err := rl.Allow(r.Context(), identifier, limit, burst)
			if err != nil {
				slog.Error("Rate limiter error", "error", err, "identifier", identifier)
				next.ServeHTTP(w, r)
				return
			}

			if !allowed {
				retryAfterSecs := int(math.Ceil(wait.Seconds()))
				if retryAfterSecs < 1 {
					retryAfterSecs = 1
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSecs))
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(fmt.Sprintf(`{"error":"Too Many Requests. Try again in %d seconds."}`, retryAfterSecs)))
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func getClientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[0])
	}
	if rip := r.Header.Get("X-Real-IP"); rip != "" {
		return rip
	}
	parts := strings.Split(r.RemoteAddr, ":")
	return parts[0]
}
