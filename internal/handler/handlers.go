package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"url-shortener/internal/cache"
	"url-shortener/internal/config"
	"url-shortener/internal/idgen"
	"url-shortener/internal/worker"
)

var aliasRegex = regexp.MustCompile(`^[a-zA-Z0-9\-_]+$`)

var (
	ErrLinkNotFound = errors.New("link not found")
	ErrLinkExpired  = errors.New("link has expired")
	ErrKeyNotFound  = errors.New("api key not found")
)

type ShortenRequest struct {
	LongURL     string `json:"long_url"`
	CustomAlias string `json:"custom_alias,omitempty"`
	TTLSeconds  *int64 `json:"ttl_seconds,omitempty"`
}

type ShortenResponse struct {
	ShortCode string    `json:"short_code"`
	ShortURL  string    `json:"short_url"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

type StatsResponse struct {
	ShortCode    string         `json:"short_code"`
	ClickCount   int64          `json:"click_count"`
	TopReferrers []ReferrerStat `json:"top_referrers"`
	Timeline     []TimelineStat `json:"timeline"`
}

type ReferrerStat struct {
	Referrer string `json:"referrer"`
	Count    int64  `json:"count"`
}

type TimelineStat struct {
	Hour  time.Time `json:"hour"`
	Count int64     `json:"count"`
}

type Storer interface {
	GetLink(ctx context.Context, shortCode string) (string, *time.Time, error)
	InsertLink(ctx context.Context, shortCode, longURL string, customAlias bool, expiresAt *time.Time, apiKeyID *int64) error
	DeleteLink(ctx context.Context, shortCode string) (int64, error)
	GetStats(ctx context.Context, shortCode string) (int64, []ReferrerStat, []TimelineStat, error)
	GetAPIKey(ctx context.Context, keyHash string) (int64, int, int, error)
	CheckExists(ctx context.Context, shortCode string) (bool, error)
	CheckDuplicate(ctx context.Context, longURL string) (string, *time.Time, error)
	Ping(ctx context.Context) error
}

type Handler struct {
	cfg       *config.Config
	db        Storer
	cache     cache.Cacher
	idGen     *idgen.Generator
	analytics *worker.AnalyticsPool
}

func NewHandler(cfg *config.Config, db Storer, c cache.Cacher, idGen *idgen.Generator, ap *worker.AnalyticsPool) *Handler {
	return &Handler{
		cfg:       cfg,
		db:        db,
		cache:     c,
		idGen:     idGen,
		analytics: ap,
	}
}

func (h *Handler) Shorten(w http.ResponseWriter, r *http.Request) {
	var req ShortenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.respondError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	// 1. URL Validation
	if req.LongURL == "" {
		h.respondError(w, http.StatusBadRequest, "long_url is required")
		return
	}
	if len(req.LongURL) > 2048 {
		h.respondError(w, http.StatusBadRequest, "long_url exceeds maximum length of 2048 characters")
		return
	}
	parsedURL, err := url.ParseRequestURI(req.LongURL)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		h.respondError(w, http.StatusBadRequest, "Invalid long_url format")
		return
	}
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		h.respondError(w, http.StatusBadRequest, "Only http and https protocols are allowed")
		return
	}

	// Blacklist domain check
	host := strings.ToLower(parsedURL.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.Contains(host, "url-shortener") {
		h.respondError(w, http.StatusBadRequest, "Shortening links to local services or the shortener itself is not allowed")
		return
	}

	// 2. Custom Alias Validation
	var customAlias = false
	var shortCode string
	if req.CustomAlias != "" {
		customAlias = true
		shortCode = req.CustomAlias
		if len(shortCode) < 3 || len(shortCode) > 30 {
			h.respondError(w, http.StatusBadRequest, "Custom alias must be between 3 and 30 characters")
			return
		}
		if !aliasRegex.MatchString(shortCode) {
			h.respondError(w, http.StatusBadRequest, "Custom alias contains invalid characters (only alphanumeric, dash, and underscore are allowed)")
			return
		}
		reserved := map[string]bool{"api": true, "health": true, "metrics": true, "stats": true}
		if reserved[strings.ToLower(shortCode)] {
			h.respondError(w, http.StatusConflict, "This custom alias is a reserved word and cannot be used")
			return
		}
	}

	// 3. Expiry support
	var expiresAt *time.Time
	var ttl = time.Duration(h.cfg.DefaultTTLSeconds) * time.Second

	if req.TTLSeconds != nil {
		seconds := *req.TTLSeconds
		if seconds <= 0 {
			h.respondError(w, http.StatusBadRequest, "ttl_seconds must be positive")
			return
		}
		if seconds > h.cfg.MaxTTLSeconds {
			h.respondError(w, http.StatusBadRequest, fmt.Sprintf("ttl_seconds exceeds maximum allowed (%d seconds)", h.cfg.MaxTTLSeconds))
			return
		}
		ttl = time.Duration(seconds) * time.Second
	}
	expTime := time.Now().Add(ttl)
	expiresAt = &expTime

	var apiKeyID *int64
	if val := r.Context().Value(apiKeyIDKey); val != nil {
		id := val.(int64)
		apiKeyID = &id
	}

	ctx := r.Context()

	// 4. Duplicate detection
	if h.cfg.DuplicateDetectionEnabled && !customAlias {
		existingCode, existingExpires, err := h.db.CheckDuplicate(ctx, req.LongURL)
		if err == nil {
			shortURL := fmt.Sprintf("http://%s/%s", r.Host, existingCode)
			h.respondJSON(w, http.StatusOK, ShortenResponse{
				ShortCode: existingCode,
				ShortURL:  shortURL,
				ExpiresAt: existingExpires,
			})
			return
		}
	}

	// 5. Generate Short Code if not custom alias
	if !customAlias {
		id := h.idGen.NextID()
		shortCode = idgen.Encode(id)
	} else {
		exists, err := h.db.CheckExists(ctx, shortCode)
		if err != nil {
			slog.Error("Database query error checking alias existence", "error", err)
			h.respondError(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		if exists {
			h.respondError(w, http.StatusConflict, "Custom alias is already taken")
			return
		}
	}

	// 6. Save to DB
	err = h.db.InsertLink(ctx, shortCode, req.LongURL, customAlias, expiresAt, apiKeyID)
	if err != nil {
		if strings.Contains(err.Error(), "unique_violation") || strings.Contains(err.Error(), "23505") {
			h.respondError(w, http.StatusConflict, "Custom alias is already taken")
			return
		}
		slog.Error("Database error inserting short link", "error", err)
		h.respondError(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}

	// 7. Cache population
	cacheKey := fmt.Sprintf("url:%s", shortCode)
	cacheTTL := ttl
	if expiresAt != nil {
		cacheTTL = time.Until(*expiresAt)
	}
	if err := h.cache.Set(ctx, cacheKey, req.LongURL, cacheTTL); err != nil {
		slog.Warn("Failed to cache shortened URL", "short_code", shortCode, "error", err)
	}

	shortURL := fmt.Sprintf("http://%s/%s", r.Host, shortCode)
	h.respondJSON(w, http.StatusCreated, ShortenResponse{
		ShortCode: shortCode,
		ShortURL:  shortURL,
		ExpiresAt: expiresAt,
	})
}

func (h *Handler) Redirect(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if code == "" {
		h.respondError(w, http.StatusBadRequest, "Short code required")
		return
	}

	ctx := r.Context()
	var longURL string
	var err error

	// 1. Cache-first lookup
	cacheKey := fmt.Sprintf("url:%s", code)
	longURL, err = h.cache.Get(ctx, cacheKey)
	if err == nil {
		h.dispatchAnalytics(r, code)
		http.Redirect(w, r, longURL, http.StatusFound)
		return
	} else if !errors.Is(err, cache.ErrCacheMiss) {
		slog.Warn("Cache read error, falling back to DB", "error", err)
	}

	// 2. Database lookup
	longURL, expiresAt, err := h.db.GetLink(ctx, code)
	if errors.Is(err, ErrLinkNotFound) {
		h.respondError(w, http.StatusNotFound, "Short link not found")
		return
	} else if err != nil {
		slog.Error("Database query error retrieving link", "error", err)
		h.respondError(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}

	// 3. Expiration checks
	if expiresAt != nil && time.Now().After(*expiresAt) {
		h.respondError(w, http.StatusGone, "Short link has expired")
		return
	}

	// 4. Repopulate Cache
	cacheTTL := time.Hour
	if expiresAt != nil {
		cacheTTL = time.Until(*expiresAt)
	}
	if err := h.cache.Set(ctx, cacheKey, longURL, cacheTTL); err != nil {
		slog.Warn("Failed to cache URL after DB hit", "short_code", code, "error", err)
	}

	// 5. Async Analytics Ingestion
	h.dispatchAnalytics(r, code)

	// 6. Redirect HTTP 302
	http.Redirect(w, r, longURL, http.StatusFound)
}

func (h *Handler) GetStats(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if code == "" {
		h.respondError(w, http.StatusBadRequest, "Short code required")
		return
	}

	ctx := r.Context()

	// Verify short code exists
	exists, err := h.db.CheckExists(ctx, code)
	if err != nil {
		slog.Error("Database error checking code existence for stats", "error", err)
		h.respondError(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if !exists {
		h.respondError(w, http.StatusNotFound, "Short link not found")
		return
	}

	// Fetch Stats from DB
	clickCount, referrers, timeline, err := h.db.GetStats(ctx, code)
	if err != nil {
		slog.Error("Database error getting link stats", "error", err)
		h.respondError(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}

	h.respondJSON(w, http.StatusOK, StatsResponse{
		ShortCode:    code,
		ClickCount:   clickCount,
		TopReferrers: referrers,
		Timeline:     timeline,
	})
}

func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if code == "" {
		h.respondError(w, http.StatusBadRequest, "Short code required")
		return
	}

	ctx := r.Context()

	rowsAffected, err := h.db.DeleteLink(ctx, code)
	if err != nil {
		slog.Error("Database error deleting link", "error", err)
		h.respondError(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}

	if rowsAffected == 0 {
		h.respondError(w, http.StatusNotFound, "Short link not found")
		return
	}

	cacheKey := fmt.Sprintf("url:%s", code)
	if err := h.cache.Delete(ctx, cacheKey); err != nil {
		slog.Warn("Failed to invalidate cache after delete", "short_code", code, "error", err)
	}

	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	dbErr := h.db.Ping(ctx)
	_, cacheErr := h.cache.Get(ctx, "health_check_ping")
	isCacheHealthy := cacheErr == nil || errors.Is(cacheErr, cache.ErrCacheMiss)

	status := http.StatusOK
	resp := map[string]string{
		"status":   "healthy",
		"database": "up",
		"cache":    "up",
	}

	if dbErr != nil {
		status = http.StatusServiceUnavailable
		resp["status"] = "unhealthy"
		resp["database"] = "down"
	}
	if !isCacheHealthy {
		status = http.StatusServiceUnavailable
		resp["status"] = "unhealthy"
		resp["cache"] = "down"
	}

	h.respondJSON(w, status, resp)
}

func (h *Handler) dispatchAnalytics(r *http.Request, code string) {
	referrer := r.Header.Get("Referer")
	userAgent := r.Header.Get("User-Agent")
	clientIP := h.getClientIP(r)

	hasher := sha256.New()
	hasher.Write([]byte(clientIP))
	ipHash := hex.EncodeToString(hasher.Sum(nil))

	h.analytics.QueueClick(worker.Click{
		ShortCode: code,
		ClickedAt: time.Now(),
		Referrer:  referrer,
		UserAgent: userAgent,
		IPHash:    ipHash,
	})
}

func (h *Handler) getClientIP(r *http.Request) string {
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

func (h *Handler) respondJSON(w http.ResponseWriter, code int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("Failed to write JSON response", "error", err)
	}
}

func (h *Handler) respondError(w http.ResponseWriter, code int, message string) {
	h.respondJSON(w, code, map[string]string{"error": message})
}
